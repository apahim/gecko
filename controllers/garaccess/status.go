package garaccess

import (
	"context"
	"errors"
	"fmt"

	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// GrantAvailableCondition is the condition that reports GAR Reader readiness.
	GrantAvailableCondition = "GarReaderGrantAvailable"
	// GrantFailureReason means Gecko could not determine grant readiness.
	GrantFailureReason = "grantFailure"
)

// Condition reports whether readiness was confirmed, without implying an image pull.
func (o Readiness) Condition(generation int64) metav1.Condition {
	condition := metav1.Condition{
		Type:               GrantAvailableCondition,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
	}
	switch o.Status {
	case metav1.ConditionTrue:
		condition.Status = metav1.ConditionTrue
		condition.Reason = "grantVerified"
		condition.Message = "Config Connector reports the Artifact Registry Reader grant ready"
	case metav1.ConditionFalse:
		condition.Reason = "grantPending"
		condition.Message = "Waiting for access to platform images in Artifact Registry"
	default:
		condition.Reason = GrantFailureReason
		condition.Message = "Unable to verify Artifact Registry access"
	}
	return condition
}

func (r *Reconciler) reportReadiness(ctx context.Context, clusters []privatev1.Cluster, observation Readiness) error {
	var patchErr error
	for i := range clusters {
		cluster := &clusters[i]
		grant := observation
		if _, err := customerPrincipalSet(cluster); err != nil {
			grant = Readiness{Status: metav1.ConditionUnknown, Reason: "InvalidProjectIdentity"}
		}
		r.log.Debugf(ctx, "gar-access: grant readiness for Cluster %s/%s (%s): %s", cluster.Namespace, cluster.Name, r.config.Repository, grant.Reason)
		before := cluster.DeepCopy()
		removed := meta.RemoveStatusCondition(&cluster.Status.Conditions, "GARReaderGrantReady")
		if !meta.SetStatusCondition(&cluster.Status.Conditions, grant.Condition(cluster.Generation)) && !removed {
			continue
		}
		err := r.gecko.Status().Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		if err != nil && !apierrors.IsNotFound(err) {
			patchErr = errors.Join(patchErr, fmt.Errorf("record GAR Reader grant readiness on Cluster %s/%s: %w", cluster.Namespace, cluster.Name, err))
		}
	}
	return patchErr
}
