package hc

import (
	"context"
	"fmt"

	"github.com/openshift-online/gecko/controllers/client/transport"
	"github.com/openshift-online/gecko/controllers/util/catalog"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (r *Reconciler) preparationFailure(ctx context.Context, c *privatev1.Cluster, cause error) error {
	if privatev1.ClusterReleaseApproved(c) && meta.IsStatusConditionTrue(c.Status.Conditions, privatev1.ControlPlaneUpgradeAccepted) && !privatev1.ClusterUpgradeSubmissionStarted(c) {
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type: "ResourcesApplied", Status: metav1.ConditionFalse, Reason: "ManifestBuildFailed",
			Message: "The desired resources could not be prepared before dispatch", ObservedGeneration: c.Generation,
		})
		if err := r.client.Status().Update(ctx, c); err != nil {
			return fmt.Errorf("record preparation failure: %w", err)
		}
	}
	return fmt.Errorf("build manifests: %w", cause)
}

// applyResources records the dispatch boundary before any external write. An
// uncertain dispatch keeps the approval lock across errors and restarts.
//
// The IAM dispatch protocol layers onto the same boundary: the durable
// receipt for the exact target is persisted in the same status write, and new
// work additionally requires the shared dispatch predicate. A committed
// receipt authorizes only its own exact target, so a restart or a revocation
// after commitment may redeliver the same target but never dispatch a
// different one. Failed boundary persistence means zero Apply.
func (r *Reconciler) applyResources(ctx context.Context, c *privatev1.Cluster, managementCluster, groupKey string, manifests [][]byte) (*transport.Status, bool, error) {
	upgrading := privatev1.ClusterReleaseApproved(c) && meta.IsStatusConditionTrue(c.Status.Conditions, privatev1.ControlPlaneUpgradeAccepted) &&
		c.Status.HostedClusterResult != nil && c.Spec.Release.Version != c.Status.HostedClusterResult.Version

	vr := c.Status.VersionResolution
	// The installer boundary evaluates the group the resolved payload was
	// resolved against, not the current spec group: a spec group change that
	// has not yet been re-resolved must not re-evaluate the same payload under
	// a group it was not resolved in.
	evaluation, err := catalog.EvaluateDispatch(ctx, r.dispatchReader(), c, vr.ReleaseVersion, catalog.ResolvedReleaseGroup(catalog.ReleaseGroup(c), vr))
	if err != nil {
		// Zero external Apply when the dispatch predicate cannot be evaluated.
		return nil, false, fmt.Errorf("evaluate IAM dispatch: %w", err)
	}
	if evaluation.Intent != nil {
		// The receipt binds the payload actually dispatched, not a fresh
		// catalog read that may have advanced past the resolved image.
		evaluation.Intent.ReleaseImage = vr.ReleaseImage
	}

	// New work is an initial installation or an upgrade. Continued
	// reconciliation of the observed release is not gated, so a verification
	// revocation never recalls a committed rollout. A target that differs
	// from the observed release is new work even without a current approval:
	// a legacy rollout started before receipts existed must not dispatch an
	// uncovered target just because the HostedCluster already desires it.
	// An already committed exact target — matched against the catalog intent
	// when the catalog still serves the Version, or against the resolved
	// payload only when catalog aging has removed it — may be redelivered
	// after a restart, a revocation or upstream aging; it never authorizes a
	// different target, and a recreated Version pinning a different template
	// never inherits an old receipt's authority.
	observed := ""
	if c.Status.HostedClusterResult != nil {
		observed = c.Status.HostedClusterResult.Version
	}
	committed := evaluation.Intent.Committed(c.Status.IAMDispatch, string(c.UID), string(c.UID)) ||
		(evaluation.Intent == nil && catalog.CommittedPayload(c.Status.IAMDispatch, string(c.UID), string(c.UID), vr.ReleaseVersion, vr.ReleaseImage, catalog.ResolvedReleaseGroup(catalog.ReleaseGroup(c), vr)))
	newWork := !committed && (upgrading || observed == "" || (vr.ReleaseVersion != "" && vr.ReleaseVersion != observed))
	blocked, iamConditionChanged := r.iamGate(c, evaluation, newWork, committed)
	if blocked {
		// Refresh the requirements projection in the same write: a blocked
		// target must not leave the previous generation's projection recorded
		// as Complete while the stale return skips Reconcile's refresh.
		requirementsSynced := privatev1.SyncClusterIAMRequirements(c)
		if iamConditionChanged || requirementsSynced {
			if err := r.client.Status().Update(ctx, c); err != nil && !apierrors.IsConflict(err) {
				return nil, false, fmt.Errorf("record IAM dispatch gate: %w", err)
			}
		}
		// Fail-closed and level-triggered: the next reconcile retries.
		return &transport.Status{Stale: true}, false, nil
	}
	// With enforcement disabled the gate condition is informational: it is
	// persisted by Reconcile's regular post-Apply status write, never a
	// dedicated stale round-trip, so staged activation can observe what
	// would block while disabled-mode dispatch is preserved.
	iamGateRecorded := iamConditionChanged && !r.iamEnforcement
	if iamGateRecorded {
		iamConditionChanged = false
	}

	submitted := meta.FindStatusCondition(c.Status.Conditions, privatev1.ControlPlaneUpgradeSubmitted)
	accepted := meta.FindStatusCondition(c.Status.Conditions, privatev1.ControlPlaneUpgradeAccepted)
	needSubmission := upgrading && (submitted == nil || submitted.Status == metav1.ConditionFalse || submitted.ObservedGeneration < accepted.ObservedGeneration)
	persisted, err := r.persistDispatchBoundary(ctx, c, evaluation, needSubmission, iamConditionChanged)
	if err != nil {
		return nil, false, err
	}
	if persisted {
		return &transport.Status{Stale: true}, false, nil
	}

	status, err := r.transport.Apply(ctx, managementCluster, groupKey, manifests)
	if err != nil {
		return nil, false, r.dispatchFailure(ctx, c, upgrading, err)
	}
	if err := r.acknowledgeDispatch(ctx, c, upgrading, submitted, evaluation); err != nil {
		if apierrors.IsConflict(err) {
			return &transport.Status{Stale: true}, false, nil
		}
		return nil, false, fmt.Errorf("record dispatch acknowledgement: %w", err)
	}
	return status, iamGateRecorded, nil
}

// dispatchFailure preserves the uncertain submission boundary. Apply may have
// written some or all desires before failing, so retry the same approved target
// through controller-runtime's error backoff without an elapsed-time cutoff.
func (r *Reconciler) dispatchFailure(ctx context.Context, c *privatev1.Cluster, upgrading bool, cause error) error {
	submitted := meta.FindStatusCondition(c.Status.Conditions, privatev1.ControlPlaneUpgradeSubmitted)
	if !upgrading || submitted == nil || submitted.Status == metav1.ConditionTrue {
		return cause
	}
	if meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type: privatev1.ControlPlaneUpgradeSubmitted, Status: metav1.ConditionUnknown,
		Reason: "DispatchUnconfirmed", Message: "Delivery of the approved release could not be confirmed; retrying the same target", ObservedGeneration: c.Generation,
	}) {
		if err := r.client.Status().Update(ctx, c); err != nil {
			return fmt.Errorf("dispatch: %w; record dispatch uncertainty: %w", cause, err)
		}
	}
	return cause
}

// persistDispatchBoundary durably records the submission marker, the IAM
// receipt and the requirements projection before any external Apply. It
// returns whether a boundary write happened, meaning the caller must return
// stale and re-reconcile before dispatching.
func (r *Reconciler) persistDispatchBoundary(ctx context.Context, c *privatev1.Cluster, evaluation *catalog.DispatchEvaluation, needSubmission, iamConditionChanged bool) (bool, error) {
	needReceipt := evaluation.Intent != nil && !evaluation.Intent.Committed(c.Status.IAMDispatch, string(c.UID), string(c.UID))
	if !needSubmission && !needReceipt && !iamConditionChanged {
		return false, nil
	}
	if needSubmission {
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type: privatev1.ControlPlaneUpgradeSubmitted, Status: metav1.ConditionUnknown,
			Reason: "Dispatching", Message: "The approved release is being dispatched", ObservedGeneration: c.Generation,
		})
	}
	if needReceipt {
		commitPendingIAMDispatch(c, evaluation.Intent.Receipt(string(c.UID), string(c.UID)))
	}
	privatev1.SyncClusterIAMRequirements(c)
	if err := r.client.Status().Update(ctx, c); err != nil && !apierrors.IsConflict(err) {
		return false, fmt.Errorf("record dispatch boundary: %w", err)
	}
	return true, nil
}

// iamGate applies the shared IAM dispatch predicate to new work and records
// the dispatcher-owned gate condition. Maintenance of the observed release
// and an already committed exact target are not gated: callers fold
// commitment into newWork. The condition is recorded in both enforcement
// modes so staged activation can observe what would block; enforcement
// decides only whether a false condition blocks. Its reason never claims a
// coverage assertion that was not made: IAMPermissionsReady is used only
// when the Cluster asserts the pinned contract (a permitted new target
// implies it), IAMDispatchCommitted when a committed receipt authorizes an
// unasserted target, and IAMNotGated for ungated maintenance. It returns
// whether dispatch is blocked and whether the condition changed.
func (r *Reconciler) iamGate(c *privatev1.Cluster, evaluation *catalog.DispatchEvaluation, newWork, committed bool) (blocked, conditionChanged bool) {
	status, reason, message := metav1.ConditionTrue, privatev1.IAMPermissionsReady,
		"The target release IAM contract is asserted for this Cluster"
	switch {
	case newWork:
		if permitted, blockReason, blockMessage := evaluation.NewWorkPermitted(); !permitted {
			status, reason, message = metav1.ConditionFalse, blockReason, blockMessage
		}
	case evaluation.Covered:
		// The Cluster asserts the pinned contract, whether or not a receipt
		// already carries this exact target.
	case committed:
		reason, message = privatev1.IAMDispatchCommitted,
			"A committed dispatch receipt authorizes redelivery of this exact target"
	default:
		reason, message = privatev1.IAMNotGated,
			"Continued reconciliation of the observed release is not IAM-gated"
	}
	conditionChanged = setIAMPermissionsCondition(c, status, reason, message)
	if !r.iamEnforcement {
		return false, conditionChanged
	}
	return status == metav1.ConditionFalse, conditionChanged
}

// acknowledgeDispatch promotes the submission marker and the dispatch receipt
// once the transport has accepted the dispatch write. Dispatched records that
// the write was accepted, not that the transport has observed the application:
// read-back staleness delays only the observed conditions, never the receipt
// promotion. The committed pending intent is preserved: it remains the
// authority for same-target redelivery.
func (r *Reconciler) acknowledgeDispatch(ctx context.Context, c *privatev1.Cluster, upgrading bool, submitted *metav1.Condition, evaluation *catalog.DispatchEvaluation) error {
	needAck := (upgrading && submitted.Status != metav1.ConditionTrue) ||
		(evaluation.Intent != nil && !evaluation.Intent.MatchesReceipt(dispatchedReceipt(c.Status.IAMDispatch), string(c.UID), string(c.UID)))
	if !needAck {
		return nil
	}
	if upgrading && submitted.Status != metav1.ConditionTrue {
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type: privatev1.ControlPlaneUpgradeSubmitted, Status: metav1.ConditionTrue,
			Reason: "Dispatched", Message: "The approved release was dispatched", ObservedGeneration: c.Generation,
		})
	}
	if evaluation.Intent != nil && !evaluation.Intent.MatchesReceipt(dispatchedReceipt(c.Status.IAMDispatch), string(c.UID), string(c.UID)) {
		commitDispatchedIAMDispatch(c, evaluation.Intent.Receipt(string(c.UID), string(c.UID)))
	}
	privatev1.SyncClusterIAMRequirements(c)
	return r.client.Status().Update(ctx, c)
}

// setIAMPermissionsCondition records the dispatcher-owned installation-target
// IAM gate. It returns whether the condition changed.
func setIAMPermissionsCondition(c *privatev1.Cluster, status metav1.ConditionStatus, reason, message string) bool {
	return meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
		Type: privatev1.IAMPermissionsReady, Status: status, Reason: reason, Message: message, ObservedGeneration: c.Generation,
	})
}

// commitPendingIAMDispatch durably records the exact dispatch intent before
// any external write. A different unconfirmed pending target is replaced; the
// last dispatched target keeps its own separate authority.
func commitPendingIAMDispatch(c *privatev1.Cluster, receipt *privatev1.IAMDispatchReceipt) {
	if c.Status.IAMDispatch == nil {
		c.Status.IAMDispatch = &privatev1.IAMDispatchState{}
	}
	c.Status.IAMDispatch.Pending = receipt
}

// commitDispatchedIAMDispatch promotes the exact intent after an accepted
// dispatch write. The committed pending intent is preserved: it remains the
// authority for same-target redelivery across restarts and revocations.
func commitDispatchedIAMDispatch(c *privatev1.Cluster, receipt *privatev1.IAMDispatchReceipt) {
	if c.Status.IAMDispatch == nil {
		c.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: receipt, Dispatched: receipt}
		return
	}
	if c.Status.IAMDispatch.Pending == nil {
		c.Status.IAMDispatch.Pending = receipt
	}
	c.Status.IAMDispatch.Dispatched = receipt
}

func dispatchedReceipt(state *privatev1.IAMDispatchState) *privatev1.IAMDispatchReceipt {
	if state == nil {
		return nil
	}
	return state.Dispatched
}
