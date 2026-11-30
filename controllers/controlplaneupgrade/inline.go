package controlplaneupgrade

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/openshift-online/gecko/controllers/util/catalog"
	channelutil "github.com/openshift-online/gecko/controllers/util/channel"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilversion "k8s.io/apimachinery/pkg/util/version"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// preparationFailureReason marks a configuration failure that stays terminal
	// for the Cluster generation until the release settings are corrected.
	preparationFailureReason = "PreparationFailed"
	// waitingForVersionCatalogReason marks an approved target that is blocked
	// only by transient catalog lag. The approval and selected target survive.
	waitingForVersionCatalogReason = "WaitingForVersionCatalog"
	// Allow one full fifteen-minute catalog synchronization cycle.
	catalogWaitTimeout = 20 * time.Minute
)

func releaseGroup(c *privatev1.Cluster) string {
	if c.Spec.Release.ChannelGroup == "" {
		return channelutil.DefaultChannelGroup
	}
	return c.Spec.Release.ChannelGroup
}

// normalizeMinor pins the newest eligible concrete target before approval. Once
// written to spec it cannot drift merely because a newer catalog entry appears.
func (r *Reconciler) normalizeMinor(ctx context.Context, c *privatev1.Cluster) (reconcile.Result, error) {
	var releases privatev1.VersionList
	if err := r.apiClient.List(ctx, &releases); err != nil {
		return reconcile.Result{}, fmt.Errorf("list release catalog: %w", err)
	}
	var selected string
	var newest *utilversion.Version
	for _, release := range releases.Items {
		if !privatev1.ReleaseMatches(c.Spec.Release.Version, release.Name) || !slices.Contains(release.Spec.ChannelGroups, releaseGroup(c)) {
			continue
		}
		if hc := c.Status.HostedClusterResult; hc != nil && hc.Version != "" {
			if release.Name != hc.Version && !isAdvertised(release.Name, hc.AvailableUpdates) {
				continue
			}
			if err := privatev1.ValidateClusterUpgradeTarget(c, release.Name); release.Name != hc.Version && err != nil {
				continue
			}
		}
		v, err := utilversion.ParseSemantic(release.Name)
		if err == nil && (newest == nil || newest.LessThan(v)) {
			selected, newest = release.Name, v
		}
	}
	if selected == "" {
		return r.block(ctx, c, "TargetNotAvailable", "No eligible release in the requested minor and channel", false)
	}
	c.Spec.Release.Version = selected
	if err := r.apiClient.Update(ctx, c); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{RequeueAfter: requeueConflict}, nil
		}
		return reconcile.Result{}, fmt.Errorf("normalize desired release: %w", err)
	}
	return reconcile.Result{RequeueAfter: requeueConflict}, nil
}

// finishAutomaticPreparation copies only the durably approved automatic target
// into spec. A second status write binds installation approval to the normalized
// generation. A crash or conflict between either write keeps installers gated.
func (r *Reconciler) finishAutomaticPreparation(ctx context.Context, c *privatev1.Cluster) (reconcile.Result, error) {
	result := c.Status.ControlPlaneUpgrade
	if c.Spec.Release.Version != result.TargetVersion {
		c.Spec.Release.Version = result.TargetVersion
		if err := r.apiClient.Update(ctx, c); err != nil {
			if apierrors.IsConflict(err) {
				return reconcile.Result{RequeueAfter: requeueConflict}, nil
			}
			return reconcile.Result{}, fmt.Errorf("normalize approved automatic release: %w", err)
		}
	}
	return r.writeStatus(ctx, c, result, requeueObserving,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionTrue, "UpgradeAccepted", "The automatic release is approved for rollout"),
		newCondition(conditionAvailable, metav1.ConditionFalse, "UpgradeInProgress", "The automatic release is approved for rollout"),
		newCondition(conditionProgressing, metav1.ConditionTrue, "UpgradeAccepted", "Waiting for the HostedCluster to apply the approved release"),
		newCondition(conditionDegraded, metav1.ConditionFalse, "AsExpected", ""))
}

func (r *Reconciler) approveUpgrade(ctx context.Context, c *privatev1.Cluster, target, source string) (reconcile.Result, error) {
	if err := privatev1.ValidateClusterUpgradeTarget(c, target); err != nil {
		return r.block(ctx, c, "TargetNotAvailable", err.Error(), true)
	}
	if _, err := catalog.Resolve(ctx, r.apiClient, target, releaseGroup(c)); err != nil {
		var unavailable *catalog.UnavailableError
		if !errors.As(err, &unavailable) {
			return reconcile.Result{}, err
		}
		if unavailable.Reason == "VersionNotFoundInCatalog" {
			return r.block(ctx, c, waitingForVersionCatalogReason, "The advertised target is waiting for catalog synchronization", false)
		}
		return r.block(ctx, c, unavailable.Reason, unavailable.Message, true)
	}
	// The IAM dispatch predicate gates every approval entrypoint — customer,
	// automatic and critical override — with one shared check. Missing
	// coverage surfaces as WIFConfigUpdateRequired, never NoUpgradeAvailable
	// or a silent alternative selection; the final installer Apply boundary
	// re-checks it independently.
	if r.iamEnforcement {
		evaluation, err := catalog.EvaluateDispatch(ctx, r.dispatchReader(), c, target, releaseGroup(c))
		if err != nil {
			return reconcile.Result{}, err
		}
		if permitted, reason, message := evaluation.NewWorkPermitted(); !permitted {
			return r.block(ctx, c, reason, message, false)
		}
	}
	current, _ := utilversion.ParseSemantic(c.Status.HostedClusterResult.Version)
	selected, _ := utilversion.ParseSemantic(target)
	isYStream := current.Major() != selected.Major() || current.Minor() != selected.Minor()
	if ok, reason, message := healthOK(c.Status.Conditions, c.Status.HostedClusterResult.ObservedConditions, isYStream); !ok {
		return r.block(ctx, c, reason, message, false)
	}
	if source == privatev1.TargetSourceAutomatic {
		if override, _, _ := overrideCondition(c, target, c.Status.HostedClusterResult.Version); !override {
			if permitted, reason, message, _ := maintenancePermitted(c, r.now()); !permitted {
				return r.block(ctx, c, reason, message, false)
			}
		}
	}
	if r.admission != nil {
		allowed, err := r.admission(ctx, c, target)
		if err != nil {
			return reconcile.Result{}, err
		}
		if !allowed {
			return r.block(ctx, c, "WaitingForUpgradeCapacity", "The desired upgrade is waiting for rollout capacity", false)
		}
	}
	result := recordActiveTarget(c.Status.ControlPlaneUpgrade, target)
	if result.TargetSource != source || result.CompletedTime != nil {
		now := metav1.NewTime(r.now())
		result.RequestedTime = &now
		result.CompletedTime = nil
	}
	result.TargetSource = source
	availableMessage := "The desired release is approved for rollout"
	reason, availableReason, availableStatus, retry := "UpgradeAccepted", "UpgradeInProgress", metav1.ConditionFalse, requeueObserving
	if source == privatev1.TargetSourceAutomatic {
		reason, availableReason, availableStatus, retry = privatev1.ControlPlaneUpgradePreparingReason, "UpdateSelected", metav1.ConditionTrue, requeueConflict
		if override, overrideReason, overrideMessage := overrideCondition(c, target, c.Status.HostedClusterResult.Version); override {
			availableReason, availableMessage = overrideReason, overrideMessage
		}
	}
	// Persist approval and its exact source/target in one optimistic status write.
	return r.writeStatus(ctx, c, result, retry,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionTrue, reason, "The desired release is approved for rollout"),
		newCondition(conditionAvailable, availableStatus, availableReason, availableMessage),
		newCondition(conditionProgressing, metav1.ConditionTrue, reason, "Waiting for the HostedCluster to apply the approved release"),
		newCondition(conditionDegraded, metav1.ConditionFalse, "AsExpected", ""))
}

func (r *Reconciler) block(ctx context.Context, c *privatev1.Cluster, reason, message string, degraded bool) (reconcile.Result, error) {
	degradedStatus, availableStatus := metav1.ConditionFalse, metav1.ConditionTrue
	if degraded {
		degradedStatus = metav1.ConditionTrue
	}
	if degraded || reason == "TargetNotAvailable" || reason == waitingForVersionCatalogReason ||
		reason == privatev1.WIFConfigUpdateRequired || reason == privatev1.VersionIAMUnavailable {
		availableStatus = metav1.ConditionFalse
	}
	return r.writeStatus(ctx, c, c.Status.ControlPlaneUpgrade, requeuePending,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionFalse, reason, message),
		newCondition(conditionAvailable, availableStatus, reason, message),
		newCondition(conditionProgressing, metav1.ConditionFalse, reason, message),
		newCondition(conditionDegraded, degradedStatus, reason, message))
}

func feedbackTarget(completed, desired string) (bool, string) {
	if desired == "" || desired == completed {
		return false, ""
	}
	current, a := utilversion.ParseSemantic(completed)
	target, b := utilversion.ParseSemantic(desired)
	return a != nil || b != nil || current.LessThan(target), desired
}

func (r *Reconciler) observeUpgrade(ctx context.Context, c *privatev1.Cluster) (reconcile.Result, error) {
	result := c.Status.ControlPlaneUpgrade.DeepCopy()
	if result == nil || result.TargetVersion != c.Spec.Release.Version {
		return reconcile.Result{}, fmt.Errorf("approved release does not match persisted upgrade target")
	}
	hc := c.Status.HostedClusterResult
	submissionStarted := privatev1.ClusterUpgradeSubmissionStarted(c)
	if hc.Version != result.TargetVersion && !submissionStarted {
		// Terminal preparation failures take precedence over retryable policy and
		// catalog waits, even when several conditions fail at once.
		for _, typ := range []string{"ResourcesApplied", "VersionResolved"} {
			condition := meta.FindStatusCondition(c.Status.Conditions, typ)
			if condition == nil || condition.Status != metav1.ConditionFalse || condition.ObservedGeneration != c.Generation ||
				(typ == "ResourcesApplied" && condition.Reason != "ManifestBuildFailed") {
				continue
			}
			if result.TargetSource == privatev1.TargetSourceAutomatic {
				if typ == "VersionResolved" && catalog.ResolutionRejected(condition, c.Generation) {
					continue
				}
				return r.cancelAutomaticPreparation(ctx, c, preparationFailureReason, "The automatic release could not be prepared before dispatch")
			}
			return r.block(ctx, c, preparationFailureReason, "The release could not be prepared before dispatch; release settings can be corrected", true)
		}
		if result.TargetSource == privatev1.TargetSourceAutomatic {
			if ok, reason, message := r.automaticUpgradePermitted(c); !ok {
				return r.cancelAutomaticPreparation(ctx, c, reason, message)
			}
			resolution := meta.FindStatusCondition(c.Status.Conditions, "VersionResolved")
			// Release settings stay locked during approval, so an unrelated
			// generation change must not discard a pending catalog rejection.
			if resolution != nil && catalog.ResolutionRejected(resolution, resolution.ObservedGeneration) {
				return r.writeWaitingForVersionCatalog(ctx, c, result)
			}
		}
	}
	if !submissionStarted && hc.Version != result.TargetVersion {
		return r.writeStatus(ctx, c, result, requeueObserving,
			newCondition(conditionProgressing, metav1.ConditionTrue, "UpgradeAccepted", "Waiting for the approved release to be dispatched"))
	}
	progressing, degraded, retry := upgradeProgress(c, result)
	if upgradeReadyToComplete(c, result) {
		return r.finishUpgrade(ctx, c, result)
	}
	return r.writeStatus(ctx, c, result, retry, progressing, degraded)
}

// upgradeProgress projects matching HyperShift feedback. A missing rejection is
// not proof of recovery: retain the last failure until acceptance is affirmative.
func upgradeProgress(c *privatev1.Cluster, result *privatev1.ControlPlaneUpgradeResult) (progressing, degraded metav1.Condition, retry time.Duration) {
	progressing = newCondition(conditionProgressing, metav1.ConditionUnknown, "WaitingForHostedClusterFeedback", "Waiting for upgrade progress feedback")
	degraded = newCondition(conditionDegraded, metav1.ConditionUnknown, "WaitingForHostedClusterFeedback", "Waiting for upgrade health feedback")
	if c.Status.HostedClusterResult.DesiredVersion != result.TargetVersion {
		if result.FailureReason != "" {
			degraded = newCondition(conditionDegraded, metav1.ConditionTrue, result.FailureReason, result.FailureMessage)
		}
		if submitted := meta.FindStatusCondition(c.Status.Conditions, privatev1.ControlPlaneUpgradeSubmitted); submitted != nil && submitted.Status == metav1.ConditionUnknown && submitted.Reason == "DispatchUnconfirmed" {
			progressing = newCondition(conditionProgressing, metav1.ConditionUnknown, "DispatchUnconfirmed", "Delivery of the approved release could not be confirmed; retrying the same target")
		}
		return progressing, degraded, requeueObserving
	}
	observed := c.Status.HostedClusterResult.ObservedConditions
	if reason, message, failed := upgradeFailureReason(observed); failed {
		result.FailureReason, result.FailureMessage = reason, message
		return newCondition(conditionProgressing, metav1.ConditionFalse, reason, message),
			newCondition(conditionDegraded, metav1.ConditionTrue, reason, message), requeueStable
	}
	if result.FailureReason != "" && !meta.IsStatusConditionTrue(observed, "ClusterVersionReleaseAccepted") {
		return newCondition(conditionProgressing, metav1.ConditionUnknown, "WaitingForHostedClusterFeedback", "Waiting for confirmation that the approved release is accepted"),
			newCondition(conditionDegraded, metav1.ConditionTrue, result.FailureReason, result.FailureMessage), requeueObserving
	}
	result.FailureReason, result.FailureMessage = "", ""
	if meta.IsStatusConditionTrue(observed, "ClusterVersionProgressing") {
		progressing = newCondition(conditionProgressing, metav1.ConditionTrue, "HostedClusterProgressing", "Waiting for the target version and a healthy control plane")
	} else if meta.IsStatusConditionFalse(observed, "ClusterVersionProgressing") {
		progressing = newCondition(conditionProgressing, metav1.ConditionFalse, "HostedClusterNotProgressing", "The HostedCluster is not progressing; waiting for healthy completion of the target version")
	}
	// Health and progress are independent signals. Ingress or other unrelated
	// feedback cannot supply a missing upgrade condition.
	if meta.IsStatusConditionFalse(observed, "HostedClusterDegraded") {
		degraded = newCondition(conditionDegraded, metav1.ConditionFalse, "AsExpected", "")
	} else if meta.IsStatusConditionTrue(observed, "HostedClusterDegraded") {
		degraded = newCondition(conditionDegraded, metav1.ConditionTrue, "HostedClusterDegraded", "The HostedCluster reports degradation during the upgrade")
	}
	return progressing, degraded, requeueObserving
}

// upgradeReadyToComplete is shared by approved and adopted rollouts. Version
// equality cannot substitute for matching progress and affirmative health.
func upgradeReadyToComplete(c *privatev1.Cluster, result *privatev1.ControlPlaneUpgradeResult) bool {
	hc := c.Status.HostedClusterResult
	healthy, _, _ := healthOK(c.Status.Conditions, hc.ObservedConditions, false)
	return hc.Version == result.TargetVersion && hc.DesiredVersion == result.TargetVersion &&
		result.FailureReason == "" && healthy && meta.IsStatusConditionFalse(hc.ObservedConditions, "ClusterVersionProgressing")
}

func (r *Reconciler) finishUpgrade(ctx context.Context, c *privatev1.Cluster, result *privatev1.ControlPlaneUpgradeResult) (reconcile.Result, error) {
	result = recordCompletion(result, c.Status.HostedClusterResult.Version)
	completed := metav1.NewTime(r.now())
	result.CompletedTime = &completed
	return r.writeStatus(ctx, c, result, requeuePending,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionFalse, "UpgradeCompleted", "The control plane reached the target version and is healthy"),
		newCondition(conditionAvailable, metav1.ConditionFalse, "UpgradeCompleted", "The control plane reached the target version"),
		newCondition(conditionProgressing, metav1.ConditionFalse, "UpgradeCompleted", "The control plane reached the target version and is healthy"),
		newCondition(conditionDegraded, metav1.ConditionFalse, "AsExpected", ""))
}

// observeExisting adopts a rollout already present in HyperShift feedback. It
// follows valid forward target changes without authorizing Gecko dispatch.
// Missing, invalid, or older desired feedback retains the observation and lock.
func (r *Reconciler) observeExisting(ctx context.Context, c *privatev1.Cluster, target string) (reconcile.Result, error) {
	if privatev1.ClusterUpgradeObservingExisting(c) {
		previous, previousErr := utilversion.ParseSemantic(target)
		desired, desiredErr := utilversion.ParseSemantic(c.Status.HostedClusterResult.DesiredVersion)
		if previousErr == nil && desiredErr == nil && previous.LessThan(desired) {
			target = c.Status.HostedClusterResult.DesiredVersion
		}
	}
	result := c.Status.ControlPlaneUpgrade.DeepCopy()
	if result == nil || result.TargetVersion != target {
		result = recordActiveTarget(c.Status.ControlPlaneUpgrade, target)
	}
	progressing, degraded, retry := upgradeProgress(c, result)
	if upgradeReadyToComplete(c, result) {
		return r.finishUpgrade(ctx, c, result)
	}
	return r.writeStatus(ctx, c, result, retry,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionFalse, privatev1.ControlPlaneUpgradeObservingReason, "An existing control-plane rollout is active"),
		newCondition(conditionAvailable, metav1.ConditionFalse, "UpgradeInProgress", progressing.Message),
		progressing, degraded)
}

// eligibleUpdates intersects HyperShift upgrade edges with the selected channel
// in the mirrored catalog. A catalog listing alone never authorizes an edge.
func (r *Reconciler) eligibleUpdates(ctx context.Context, c *privatev1.Cluster) ([]string, error) {
	var eligible []string
	for _, candidate := range c.Status.HostedClusterResult.AvailableUpdates {
		if _, err := catalog.Resolve(ctx, r.apiClient, candidate, releaseGroup(c)); err != nil {
			var unavailable *catalog.UnavailableError
			if errors.As(err, &unavailable) {
				continue
			}
			return nil, err
		}
		eligible = append(eligible, candidate)
	}
	return eligible, nil
}

// cancelAutomaticPreparation keeps ownership until the unsubmitted automatic
// target is removed from spec. Otherwise an unrelated spec repair could make a
// later retry look like a new customer request and bypass maintenance.
func (r *Reconciler) cancelAutomaticPreparation(ctx context.Context, c *privatev1.Cluster, failureReason, failureMessage string) (reconcile.Result, error) {
	result := c.Status.ControlPlaneUpgrade.DeepCopy()
	result.FailureReason = failureReason
	result.FailureMessage = failureMessage
	degraded := metav1.ConditionFalse
	if failureReason == preparationFailureReason {
		degraded = metav1.ConditionTrue
	}
	return r.writeStatus(ctx, c, result, requeueConflict,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionTrue, privatev1.ControlPlaneUpgradeCancelingReason, "Restoring the observed release before unlocking automatic intent"),
		newCondition(conditionProgressing, metav1.ConditionFalse, failureReason, result.FailureMessage),
		newCondition(conditionDegraded, degraded, failureReason, result.FailureMessage))
}

// writeWaitingForVersionCatalog keeps an approved automatic target for a bounded
// catalog wait. Its persisted transition time survives retries and restarts.
func (r *Reconciler) writeWaitingForVersionCatalog(ctx context.Context, c *privatev1.Cluster, result *privatev1.ControlPlaneUpgradeResult) (reconcile.Result, error) {
	message := "The approved target is waiting for catalog synchronization"
	progressing := newCondition(conditionProgressing, metav1.ConditionFalse, waitingForVersionCatalogReason, message)
	// SetStatusCondition preserves this time on retries; a new True-to-False wait resets it.
	progressing.LastTransitionTime = metav1.NewTime(r.now())
	retry := min(requeuePending, r.catalogWaitRemaining(c))
	return r.writeStatus(ctx, c, result, retry,
		newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionTrue, "UpgradeAccepted", "The automatic release is approved for rollout"),
		newCondition(conditionAvailable, metav1.ConditionFalse, waitingForVersionCatalogReason, message),
		progressing,
		newCondition(conditionDegraded, metav1.ConditionFalse, "AsExpected", ""))
}

// automaticUpgradePermitted rechecks policy in the coordinator while an
// automatic upgrade is unsubmitted. Installer dispatch is a separate boundary.
func (r *Reconciler) automaticUpgradePermitted(c *privatev1.Cluster) (bool, string, string) {
	result, hc := c.Status.ControlPlaneUpgrade, c.Status.HostedClusterResult
	current, err := utilversion.ParseSemantic(hc.Version)
	if err != nil {
		return false, "InvalidObservedVersion", "The observed control-plane version is invalid"
	}
	selected, err := utilversion.ParseSemantic(result.TargetVersion)
	if err != nil {
		return false, "InvalidTargetVersion", "The selected control-plane version is invalid"
	}
	isYStream := current.Major() != selected.Major() || current.Minor() != selected.Minor()
	if ok, reason, message := healthOK(c.Status.Conditions, hc.ObservedConditions, isYStream); !ok {
		return false, reason, message
	}
	if override, _, _ := overrideCondition(c, result.TargetVersion, hc.Version); !override {
		if permitted, reason, message, _ := maintenancePermitted(c, r.now()); !permitted {
			return false, reason, message
		}
	}
	if r.catalogWaitRemaining(c) <= 0 {
		return false, "VersionCatalogWaitExpired", "The selected release did not resolve from the Version catalog within 20 minutes"
	}
	return true, "", ""
}

func (r *Reconciler) catalogWaitRemaining(c *privatev1.Cluster) time.Duration {
	waiting := meta.FindStatusCondition(c.Status.Conditions, conditionProgressing)
	if waiting == nil || waiting.Status != metav1.ConditionFalse || waiting.Reason != waitingForVersionCatalogReason || waiting.LastTransitionTime.IsZero() {
		return catalogWaitTimeout
	}
	return waiting.LastTransitionTime.Add(catalogWaitTimeout).Sub(r.now())
}

func (r *Reconciler) finishAutomaticCancellation(ctx context.Context, c *privatev1.Cluster) (reconcile.Result, error) {
	hc := c.Status.HostedClusterResult
	if privatev1.ClusterUpgradeSubmissionStarted(c) || hc.Version == c.Status.ControlPlaneUpgrade.TargetVersion {
		// Dispatch evidence wins over a stale preparation failure. Restore the
		// original approved target rather than attempting any rollback.
		return r.writeStatus(ctx, c, c.Status.ControlPlaneUpgrade, requeueConflict,
			newCondition(privatev1.ControlPlaneUpgradeAccepted, metav1.ConditionTrue, privatev1.ControlPlaneUpgradePreparingReason, "Dispatch evidence requires continuing the approved automatic release"))
	}
	if c.Spec.Release.Version != hc.Version {
		c.Spec.Release.Version = hc.Version
		if err := r.apiClient.Update(ctx, c); err != nil {
			if apierrors.IsConflict(err) {
				return reconcile.Result{RequeueAfter: requeueConflict}, nil
			}
			return reconcile.Result{}, fmt.Errorf("restore unsubmitted automatic release: %w", err)
		}
	}
	reason := preparationFailureReason
	message := "The unsubmitted automatic upgrade failed; release settings can be corrected"
	if result := c.Status.ControlPlaneUpgrade; result != nil && result.FailureReason != "" {
		reason = result.FailureReason
		message = result.FailureMessage
	}
	return r.block(ctx, c, reason, message, reason == preparationFailureReason)
}
