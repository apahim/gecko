package fleetmetrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NewClusterCollector builds the Cluster fleet collector and registers it on reg.
func NewClusterCollector(reg prometheus.Registerer, reader client.Reader, log logger.Logger) *Collector {
	return newCollector(reg, reader, log)
}
