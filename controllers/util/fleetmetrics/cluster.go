package fleetmetrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var clusterKind = kindSpec{
	kind:      "Cluster",
	totalName: "gecko_clusters",
	totalHelp: "Number of Cluster resources in the controller's informer cache by state: active, or deleting once deletionTimestamp is set.",
	list:      listClusters,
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
		out = append(out, object{deleting: l.Items[i].DeletionTimestamp != nil})
	}
	return out, nil
}
