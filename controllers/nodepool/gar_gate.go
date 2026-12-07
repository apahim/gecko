package nodepool

import (
	"context"
	"fmt"

	"github.com/openshift-online/gecko/controllers/client/transport"
	"github.com/openshift-online/gecko/controllers/garaccess"
	"github.com/openshift-online/gecko/controllers/util/logger"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	garGrantPending              = "GARReaderGrantPending"
	garGrantCheckFailed          = "GARReaderGrantCheckFailed"
	dispatchHistoryUnavailable   = "DispatchHistoryUnavailable"
	clusterGrantConditionMissing = "ClusterGrantConditionMissing"
	clusterGrantConditionStale   = "ClusterGrantConditionStale"
)

// checkGAR returns no observation when a NodePool does not need a grant check.
func (r *Reconciler) checkGAR(ctx context.Context, np *privatev1.NodePool, cluster *privatev1.Cluster, log logger.Logger) (*garaccess.Readiness, error) {
	if np.Status.Version != "" {
		return nil, nil
	}
	if receipt := dispatchedReceipt(np.Status.IAMDispatch); receipt != nil &&
		receipt.ObjectUID == string(np.UID) && receipt.ClusterUID == string(cluster.UID) {
		return nil, nil
	}

	groupKey, err := transport.NodePoolGroupKey(np.Namespace, np.Spec.ClusterID, np.Name)
	if err != nil {
		return nil, fmt.Errorf("build group key: %w", err)
	}
	// A pending receipt isn't proof of dispatch, but a persisted ApplyDesire is.
	history, err := r.transport.GetDeleteStatus(ctx, cluster.Status.PlacementResult.ManagementClusterName, groupKey)
	if err != nil {
		log.Warnf(ctx, "nodepool %s: dispatch history unavailable: %v", np.Name, err)
		return &garaccess.Readiness{Status: metav1.ConditionUnknown, Reason: dispatchHistoryUnavailable}, nil //nolint:nilerr // Persist the waiting condition before retrying.
	}
	if history.ApplyDesiresCount > 0 {
		return nil, nil
	}

	// The parent condition is the last observation published by gar-access.
	condition := meta.FindStatusCondition(cluster.Status.Conditions, garaccess.GrantAvailableCondition)
	grant := garaccess.Readiness{Status: metav1.ConditionFalse}
	switch {
	case condition == nil:
		grant.Reason = clusterGrantConditionMissing
	case condition.ObservedGeneration <= 0 || condition.ObservedGeneration != cluster.Generation:
		grant.Reason = clusterGrantConditionStale
	default:
		grant.Status, grant.Reason = condition.Status, condition.Reason
		if condition.Status == metav1.ConditionFalse && condition.Reason == garaccess.GrantFailureReason {
			grant.Status = metav1.ConditionUnknown
		}
	}
	log.Debugf(ctx, "nodepool %s: Cluster %s GAR grant check: %s", np.Name, cluster.Name, grant.Reason)
	return &grant, nil
}

func isWaitingOnGAR(np *privatev1.NodePool) bool {
	condition := meta.FindStatusCondition(np.Status.Conditions, "NodePoolAvailable")
	return condition != nil && (condition.Reason == garGrantPending || condition.Reason == garGrantCheckFailed)
}
