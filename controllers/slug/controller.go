package slug

import (
	"context"
	"fmt"

	"github.com/openshift-online/gecko/controllers/util/constants"
	"github.com/openshift-online/gecko/controllers/util/logger"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// legacyUserSlug is backfilled onto clusters whose DNS names were already
// published with the literal "user" slug before this controller existed.
// It is not valid hex, so it can never collide with a generated slug.
const legacyUserSlug = "user"

// Reconciler implements the slug controller: it allocates each Cluster a
// unique DNS slug exactly once and persists it in spec.slug plus the
// gcp.managed.openshift.io/dns-slug label.
type Reconciler struct {
	client client.Client // cached: Get/Update the Cluster
	reader client.Reader // uncached: verification lists against persisted state
	log    logger.Logger
}

// NewReconciler creates a slug Reconciler. The reader must bypass the
// informer cache (mgr.GetAPIReader()); the reservation protocol relies on
// verification reads seeing other allocators' freshly persisted labels.
func NewReconciler(log logger.Logger, c client.Client, r client.Reader) *Reconciler {
	return &Reconciler{
		client: c,
		reader: r,
		log:    log,
	}
}

// Reconcile allocates the DNS slug for the Cluster identified by the
// request. The allocation protocol is a single-pass
// reserve -> verify -> tie-break -> commit:
//
//  1. Reserve: write our candidate slug to the Cluster's label, making the
//     claim visible to every other allocator (per-object writes are
//     serialized; cross-object visibility is what the label provides).
//  2. Verify: list all Clusters carrying the same slug label through the
//     uncached reader, so the check reflects persisted state.
//  3. Tie-break: the lowest UID among clusters contending for the same
//     <safeName, slug> segment keeps it; the others extend their slug with
//     a discriminator character and re-verify.
//  4. Commit: persist spec.slug and the SlugComputed condition.
//
// Soundness: every allocator writes its label before it verifies, and
// verification reads persisted state, so two allocators can never both
// commit the same slug — that would require each one's verification to
// precede the other's label write, contradicting write-before-verify.
//
// The result is never recomputed: once spec.slug is set the reconcile is a
// no-op, and on crash recovery the persisted label is the reservation of
// record (the controller never recomputes past a written label).
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	clusterID := req.Name

	var cluster privatev1.Cluster
	if err := r.client.Get(ctx, req.NamespacedName, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			r.log.Infof(ctx, "slug: cluster %s not found, skipping", clusterID)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("slug: get cluster %s: %w", clusterID, err)
	}

	if !cluster.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}

	// Already allocated: never recompute. Only self-heal the label or
	// condition if they are missing.
	if cluster.Spec.Slug != "" {
		return r.selfHeal(ctx, &cluster)
	}

	// Clusters whose DNS was already published with the legacy "user" slug
	// keep it verbatim; renaming a live cluster's DNS is not allowed.
	if hasLegacyDNS(&cluster) {
		return r.commit(ctx, &cluster, legacyUserSlug, ReasonSlugBackfilled)
	}

	return r.allocate(ctx, &cluster)
}

// hasLegacyDNS reports whether the cluster already has a published API
// endpoint, i.e. its DNS names are live and built with the "user" slug.
func hasLegacyDNS(cluster *privatev1.Cluster) bool {
	res := cluster.Status.HostedClusterResult
	return res != nil && res.APIEndpoint != ""
}

// selfHeal restores a missing label or condition for a cluster whose slug
// is already committed. It never writes when nothing is missing.
func (r *Reconciler) selfHeal(ctx context.Context, cluster *privatev1.Cluster) (reconcile.Result, error) {
	if cluster.Labels[constants.LabelDNSSlug] == cluster.Spec.Slug && conditionTrue(cluster, cluster.Generation) {
		return reconcile.Result{}, nil
	}

	if cluster.Labels[constants.LabelDNSSlug] != cluster.Spec.Slug {
		setSlugLabel(cluster, cluster.Spec.Slug)
		if err := r.client.Update(ctx, cluster); err != nil {
			if apierrors.IsConflict(err) {
				return reconcile.Result{}, nil
			}
			return reconcile.Result{}, fmt.Errorf("slug: restore label on cluster %s: %w", cluster.Name, err)
		}
	}
	return r.setCondition(ctx, cluster, metav1.ConditionTrue, ReasonSlugAllocated, fmt.Sprintf("DNS slug: %s", cluster.Spec.Slug))
}

// allocate runs the reserve -> verify -> tie-break -> commit protocol.
func (r *Reconciler) allocate(ctx context.Context, cluster *privatev1.Cluster) (reconcile.Result, error) {
	// Reserve: the persisted label is the reservation of record (crash
	// recovery); otherwise derive the candidate from the cluster UID.
	res := cluster.Labels[constants.LabelDNSSlug]
	if res == "" {
		res = hashSlug(cluster.UID)
	}

	for {
		// Make the reservation visible before verifying.
		if cluster.Labels[constants.LabelDNSSlug] != res {
			setSlugLabel(cluster, res)
			if err := r.client.Update(ctx, cluster); err != nil {
				if apierrors.IsConflict(err) {
					return reconcile.Result{}, nil
				}
				return reconcile.Result{}, fmt.Errorf("slug: reserve slug on cluster %s: %w", cluster.Name, err)
			}
		}

		contender, found, err := r.lowestContender(ctx, cluster, res)
		if err != nil {
			return reconcile.Result{}, err
		}

		if !found || contender.UID > cluster.UID {
			// No contender, or we hold the lowest UID: we keep the slug.
			return r.commit(ctx, cluster, res, ReasonSlugAllocated)
		}

		// We lose the tie-break: extend the discriminator and re-verify.
		next, ok := nextSlug(res)
		if !ok {
			r.log.Errorf(ctx, "slug: cluster %s: %v", cluster.Name, &slugAllocationError{base: res})
			if _, err := r.setCondition(ctx, cluster, metav1.ConditionFalse, ReasonSlugAllocationFailed,
				"No free DNS slug within the discriminator cap"); err != nil {
				return reconcile.Result{}, err
			}
			return reconcile.Result{}, &slugAllocationError{base: res}
		}
		r.log.Infof(ctx, "slug: cluster %s: slug %s collides with cluster %s, extending to %s",
			cluster.Name, res, contender.Name, next)
		res = next
	}
}

// lowestContender returns the lowest-UID live cluster (other than cluster)
// whose slug label equals slug and whose safeName equals cluster's. Clusters
// mid-deletion are included: they still own DNS records until teardown
// finishes, and the discriminator lets a new cluster route around them.
func (r *Reconciler) lowestContender(ctx context.Context, cluster *privatev1.Cluster, slug string) (*privatev1.Cluster, bool, error) {
	var list privatev1.ClusterList
	if err := r.reader.List(ctx, &list, client.MatchingLabels{constants.LabelDNSSlug: slug}); err != nil {
		return nil, false, fmt.Errorf("slug: list clusters for slug %s: %w", slug, err)
	}

	var lowest *privatev1.Cluster
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID == cluster.UID {
			continue
		}
		// The DNS collision predicate is the full <safeName>-<slug> segment:
		// same slug alone is not a collision when the safeNames differ.
		if other.Spec.SafeName != cluster.Spec.SafeName {
			continue
		}
		if lowest == nil || other.UID < lowest.UID {
			lowest = other
		}
	}
	return lowest, lowest != nil, nil
}

// commit persists the slug label, spec.slug, and the SlugComputed condition.
// The label write precedes the spec commit so the reservation stays visible
// even if the process dies in between (recovery continues from the label).
func (r *Reconciler) commit(ctx context.Context, cluster *privatev1.Cluster, slug, reason string) (reconcile.Result, error) {
	if cluster.Labels[constants.LabelDNSSlug] != slug {
		setSlugLabel(cluster, slug)
		if err := r.client.Update(ctx, cluster); err != nil {
			if apierrors.IsConflict(err) {
				return reconcile.Result{}, nil
			}
			return reconcile.Result{}, fmt.Errorf("slug: write slug label on cluster %s: %w", cluster.Name, err)
		}
	}

	if cluster.Spec.Slug != slug {
		cluster.Spec.Slug = slug
		if err := r.client.Update(ctx, cluster); err != nil {
			if apierrors.IsConflict(err) {
				return reconcile.Result{}, nil
			}
			return reconcile.Result{}, fmt.Errorf("slug: commit slug on cluster %s: %w", cluster.Name, err)
		}
	}

	r.log.Infof(ctx, "slug: cluster %s: committed DNS slug %s", cluster.Name, slug)
	return r.setCondition(ctx, cluster, metav1.ConditionTrue, reason, fmt.Sprintf("DNS slug: %s", slug))
}

// setCondition writes the SlugComputed condition through the status
// subresource. It is a no-op when the identical condition is already
// present, so repeated reconciles cannot hot-loop on status writes.
func (r *Reconciler) setCondition(ctx context.Context, cluster *privatev1.Cluster, status metav1.ConditionStatus, reason, message string) (reconcile.Result, error) {
	if cond := meta.FindStatusCondition(cluster.Status.Conditions, ConditionSlugComputed); cond != nil &&
		cond.Status == status && cond.Reason == reason && cond.ObservedGeneration == cluster.Generation {
		return reconcile.Result{}, nil
	}
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               ConditionSlugComputed,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: cluster.Generation,
	})
	if err := r.client.Status().Update(ctx, cluster); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("slug: update cluster %s status: %w", cluster.Name, err)
	}
	return reconcile.Result{}, nil
}

func setSlugLabel(cluster *privatev1.Cluster, slug string) {
	labels := cluster.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	labels[constants.LabelDNSSlug] = slug
	cluster.Labels = labels
}

// conditionTrue reports whether the SlugComputed condition is set to True
// for the observed generation.
func conditionTrue(cluster *privatev1.Cluster, generation int64) bool {
	cond := meta.FindStatusCondition(cluster.Status.Conditions, ConditionSlugComputed)
	return cond != nil && cond.ObservedGeneration == generation && cond.Status == metav1.ConditionTrue
}
