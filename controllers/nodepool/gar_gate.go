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

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	garGrantPending            = "GARReaderGrantPending"
	garGrantCheckFailed        = "GARReaderGrantCheckFailed"
	dispatchHistoryUnavailable = "DispatchHistoryUnavailable"
)

// WithGARReader configures the direct regional KCC reader and grant identity.
func (r *Reconciler) WithGARReader(reader client.Reader, config garaccess.Config) *Reconciler {
	r.garReader, r.garConfig = reader, config
	return r
}

// checkGAR returns no observation when a NodePool does not need a grant check.
func (r *Reconciler) checkGAR(ctx context.Context, np *privatev1.NodePool, cluster *privatev1.Cluster, log logger.Logger) (*garaccess.Readiness, error) {
	if r.garReader == nil || np.Status.Version != "" {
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
		log.Debugf(ctx, "nodepool %s: %s", np.Name, dispatchHistoryUnavailable)
		return &garaccess.Readiness{Status: metav1.ConditionUnknown, Reason: dispatchHistoryUnavailable}, nil
	}
	if history.ApplyDesiresCount > 0 {
		return nil, nil
	}

	grant := garaccess.CheckGrant(ctx, r.garReader, r.garConfig, cluster)
	log.Debugf(ctx, "nodepool %s: %s (%s)", np.Name, grant.Reason, grant.Key)
	return &grant, nil
}

func isWaitingOnGAR(np *privatev1.NodePool) bool {
	condition := meta.FindStatusCondition(np.Status.Conditions, "NodePoolAvailable")
	return condition != nil && (condition.Reason == garGrantPending || condition.Reason == garGrantCheckFailed)
}
