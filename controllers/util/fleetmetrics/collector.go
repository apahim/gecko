// Package fleetmetrics exports fleet-level gauges computed from a controller's
// informer cache.
package fleetmetrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const listTimeout = 5 * time.Second

// Collector is a stateless fleet collector.
type Collector struct{}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(chan<- *prometheus.Desc) {}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(chan<- prometheus.Metric) {}

func newCollector(reg prometheus.Registerer, _ client.Reader, _ logger.Logger) *Collector {
	c := &Collector{}
	reg.MustRegister(c)
	return c
}
