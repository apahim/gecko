package nodepoolvrresolution

import (
	"context"
	"fmt"
	"slices"
	"time"

	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilversion "k8s.io/apimachinery/pkg/util/version"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// normalizeInitialRelease inherits the control-plane version or resolves a
// release-line request before image resolution. Once persisted, the concrete
// target cannot drift just because the catalog or control plane advances.
func (r *Reconciler) normalizeInitialRelease(ctx context.Context, np *privatev1.NodePool, cluster *privatev1.Cluster) (reconcile.Result, error) {
	if np.Status.Version != "" {
		return r.waitForRelease(ctx, np, metav1.ConditionFalse, "ExactVersionRequired", "NodePool upgrades require an exact release version")
	}
	controlPlane := cluster.Spec.Release.Version
	if observed := cluster.Status.HostedClusterResult; observed != nil && observed.Version != "" {
		controlPlane = observed.Version
	}
	limit, err := utilversion.ParseSemantic(controlPlane)
	if err != nil {
		return r.waitForRelease(ctx, np, metav1.ConditionUnknown, "WaitingForControlPlaneVersion", "Waiting for the parent control plane to resolve an exact release")
	}
	if np.Spec.Release.Version == "" {
		return r.pinRelease(ctx, np, controlPlane)
	}
	var releases privatev1.VersionList
	if err := r.client.List(ctx, &releases); err != nil {
		return reconcile.Result{}, fmt.Errorf("list release catalog: %w", err)
	}
	var selected string
	var newest *utilversion.Version
	channelGroup := defaultChannelGroup
	if np.Spec.Release.ChannelGroup != "" {
		channelGroup = np.Spec.Release.ChannelGroup
	}
	for _, release := range releases.Items {
		if !privatev1.ReleaseMatches(np.Spec.Release.Version, release.Name) || !slices.Contains(release.Spec.ChannelGroups, channelGroup) {
			continue
		}
		version, err := utilversion.ParseSemantic(release.Name)
		if err == nil && !limit.LessThan(version) && (newest == nil || newest.LessThan(version)) {
			selected, newest = release.Name, version
		}
	}
	if selected == "" {
		return r.waitForRelease(ctx, np, metav1.ConditionFalse, "NoEligibleRelease", "No release in the requested minor and channel is at or below the control-plane version")
	}
	return r.pinRelease(ctx, np, selected)
}

func (r *Reconciler) pinRelease(ctx context.Context, np *privatev1.NodePool, version string) (reconcile.Result, error) {
	np.Spec.Release.Version = version
	if err := r.client.Update(ctx, np); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{RequeueAfter: time.Second}, nil
		}
		return reconcile.Result{}, fmt.Errorf("pin nodepool release: %w", err)
	}
	return reconcile.Result{RequeueAfter: time.Second}, nil
}

func (r *Reconciler) waitForRelease(ctx context.Context, np *privatev1.NodePool, status metav1.ConditionStatus, reason, message string) (reconcile.Result, error) {
	if meta.SetStatusCondition(&np.Status.Conditions, metav1.Condition{
		Type: "NodePoolVersionResolved", Status: status, Reason: reason, Message: message, ObservedGeneration: np.Generation,
	}) {
		if err := r.client.Status().Update(ctx, np); err != nil && !apierrors.IsConflict(err) {
			return reconcile.Result{}, fmt.Errorf("update nodepool status: %w", err)
		}
	}
	return reconcile.Result{RequeueAfter: 30 * time.Second}, nil
}
