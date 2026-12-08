package fleetmetrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// nodePoolConditions lists the gecko-owned NodePool conditions with the status
// each is expected to hold. The reasons are hand-listed gecko-set reasons
// written with a non-expected status; any other reason lands in other by design
// so the series set stays bounded. The condition types are string literals, not
// privatev1 constants, so the label contract stays local and is pinned by tests.
// Writers:
//   - nodepool/nodepool_controller.go setWaitingNPConditions, the ResourcesNotFound
//     and ManifestBuildFailed writes, and the Applied passthrough from
//     client/transport/firestore/status.go
//   - nodepool/gar_gate.go
//   - nodepoolvrresolution/nodepoolvrresolution_controller.go and util/catalog/catalog.go
//   - nodepoolupgrade/controller.go fail()
//
// Mirrored NodePool health conditions and the upgrade progress conditions are
// deliberately absent.
var nodePoolConditions = []conditionSpec{
	{
		condType: "NodePoolResourcesApplied",
		expected: metav1.ConditionTrue,
		reasons: []string{
			"PlacementNotReady", "VersionResolutionNotReady", "VersionMismatch",
			"GARReaderGrantPending", "GARReaderGrantCheckFailed", "DispatchPending",
			"ResourcesNotFound", "ManifestBuildFailed", "NoApplyDesires", "Pending", "ApplyFailed",
		},
	},
	{
		condType: "NodePoolVersionResolved",
		expected: metav1.ConditionTrue,
		reasons:  []string{"ReleaseVersionNotSet", "VersionNotFoundInCatalog", "VersionNotInChannelGroup"},
	},
	{
		condType: "NodePoolUpgradeDegraded",
		expected: metav1.ConditionFalse,
		reasons:  []string{"VersionResolutionFailed", "PreparationFailed", "TargetSuperseded", "TargetRejected"},
	},
}

var nodePoolKind = kindSpec{
	kind:       "NodePool",
	totalName:  "gecko_nodepools",
	totalHelp:  "Number of NodePool resources in the controller's informer cache by state: active, or deleting once deletionTimestamp is set.",
	condName:   "gecko_nodepools_conditions",
	condHelp:   "Number of NodePool resources whose gecko-owned condition is present but not in its expected status (Unknown included), by condition type and allowlisted reason; any other reason is reported as other.",
	conditions: nodePoolConditions,
	list:       listNodePools,
}

// NewNodePoolCollector builds the NodePool fleet collector and registers it on
// reg. Call it once per process with the manager's cache; tests pass a fresh
// registry.
func NewNodePoolCollector(reg prometheus.Registerer, reader client.Reader, log logger.Logger) *Collector {
	return newCollector(reg, reader, log, nodePoolKind)
}

// listNodePools lists NodePools in all namespaces, matching kubectl get
// nodepools -A. It passes no options so the default deep copy applies and the
// shared cache is never exposed to mutation.
func listNodePools(ctx context.Context, r client.Reader) ([]object, error) {
	var l privatev1.NodePoolList
	if err := r.List(ctx, &l); err != nil {
		return nil, err
	}
	out := make([]object, 0, len(l.Items))
	for i := range l.Items {
		out = append(out, object{
			deleting:   l.Items[i].DeletionTimestamp != nil,
			conditions: l.Items[i].Status.Conditions,
		})
	}
	return out, nil
}
