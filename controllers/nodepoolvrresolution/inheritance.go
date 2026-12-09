package nodepoolvrresolution

import (
	"context"
	"fmt"
	"time"

	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilversion "k8s.io/apimachinery/pkg/util/version"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Save provenance atomically with the pin, using the private metadata prefix so
// public clients cannot overwrite it. Bind retries to this version and channel.
const inheritedReleaseAnnotation = "private.orlop.gcp.managed.openshift.io/inherited-nodepool-release"

// inheritVersion pins the parent control-plane release before image resolution.
// Once persisted, the target does not follow later control-plane upgrades.
func (r *Reconciler) inheritVersion(ctx context.Context, np *privatev1.NodePool, cluster *privatev1.Cluster) (reconcile.Result, error) {
	if np.Status.Version != "" {
		return r.waitForRelease(ctx, np, metav1.ConditionFalse, "ExactVersionRequired", "NodePool upgrades require an exact release version")
	}
	controlPlane := cluster.Spec.Release.Version
	if observed := cluster.Status.HostedClusterResult; observed != nil && observed.Version != "" {
		controlPlane = observed.Version
	}
	if _, err := utilversion.ParseSemantic(controlPlane); err != nil {
		return r.waitForRelease(ctx, np, metav1.ConditionUnknown, "WaitingForControlPlaneVersion", "Waiting for the parent control plane to resolve an exact release")
	}
	np.Spec.Release.Version = controlPlane
	if np.Annotations == nil {
		np.Annotations = map[string]string{}
	}
	np.Annotations[inheritedReleaseAnnotation] = controlPlane + "/" + np.Spec.Release.ChannelGroup
	if err := r.client.Update(ctx, np); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{RequeueAfter: time.Second}, nil
		}
		return reconcile.Result{}, fmt.Errorf("pin nodepool release: %w", err)
	}
	return reconcile.Result{RequeueAfter: time.Second}, nil
}

func inheritedInitialRelease(np *privatev1.NodePool) bool {
	return np.Status.Version == "" &&
		np.Annotations[inheritedReleaseAnnotation] == np.Spec.Release.Version+"/"+np.Spec.Release.ChannelGroup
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
