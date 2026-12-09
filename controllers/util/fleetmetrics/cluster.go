package fleetmetrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// clusterConditions lists the gecko-owned Cluster conditions with the status
// each is expected to hold. The reasons are hand-listed gecko-set reasons
// written with a non-expected status; any other reason lands in other by design
// so the series set stays bounded. Writers:
//   - hc/hc_controller.go setWaitingConditions and the ResourcesNotFound write
//   - hc/upgrade.go ManifestBuildFailed
//   - client/transport/firestore/status.go Applied passthrough
//   - versionresolution/versionresolution_controller.go and util/catalog/catalog.go
//   - controlplaneupgrade/controlplaneupgrade_controller.go and inline.go
//
// Mirrored HostedCluster health conditions are deliberately absent.
var clusterConditions = []conditionSpec{
	{
		condType: "ResourcesApplied",
		expected: metav1.ConditionTrue,
		reasons: []string{
			"PlacementNotReady", "VersionResolutionNotReady", "VersionMismatch",
			"ResourcesNotFound", "ManifestBuildFailed", "NoApplyDesires", "Pending", "ApplyFailed",
		},
	},
	{
		condType: "VersionResolved",
		expected: metav1.ConditionTrue,
		reasons:  []string{"ReleaseVersionNotSet", "VersionNotFoundInCatalog", "VersionNotInChannelGroup"},
	},
	{
		condType: "ControlPlaneUpgradeDegraded",
		expected: metav1.ConditionFalse,
		reasons: []string{
			"TargetSelectionFailed", "InvalidMaintenanceWindow", "TargetNotAvailable", "VersionNotInChannelGroup",
			"PreparationFailed", "ReleaseNotAccepted", "HostedClusterDegraded",
			// WaitingForHostedClusterFeedback is an expected in-flight state
			// during every control-plane upgrade; it is named so alerts can
			// select on it instead of mixing it into other.
			"WaitingForHostedClusterFeedback",
		},
	},
}

var clusterKind = kindSpec{
	kind:       "Cluster",
	totalName:  "gecko_clusters",
	totalHelp:  "Number of Cluster resources in the controller's informer cache by state: active, or deleting once deletionTimestamp is set.",
	condName:   "gecko_clusters_conditions",
	condHelp:   "Number of Cluster resources whose gecko-owned condition is present but not in its expected status (Unknown included), by condition type and allowlisted reason; any other reason is reported as other.",
	conditions: clusterConditions,
	list:       listClusters,
}

// NewClusterCollector builds the Cluster fleet collector and registers it on
// reg. Call it once per process with the manager's cache; tests pass a fresh
// registry.
func NewClusterCollector(reg prometheus.Registerer, reader client.Reader, log logger.Logger) *Collector {
	return newCollector(reg, reader, log, clusterKind)
}

// listClusters lists Clusters in all namespaces, matching kubectl get clusters
// -A. It passes no options so the default deep copy applies and the shared cache
// is never exposed to mutation.
func listClusters(ctx context.Context, r client.Reader) ([]object, error) {
	var l privatev1.ClusterList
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
