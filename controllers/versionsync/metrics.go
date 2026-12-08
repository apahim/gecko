package versionsync

import "github.com/prometheus/client_golang/prometheus"

// Metrics exposes version catalog synchronization health on the
// controller-runtime registry served by the manager.
type Metrics struct {
	lastSuccess prometheus.Gauge
}

// NewMetrics builds the version-sync metrics and registers them on reg. Call it
// once per process; tests pass a fresh prometheus.NewRegistry().
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gecko_version_sync_last_success_timestamp_seconds",
			Help: "Unix time of the last version catalog sync that fetched and applied successfully.",
		}),
	}
	reg.MustRegister(m.lastSuccess)
	return m
}

// recordSuccess stamps the freshness gauge with the current time. A nil
// receiver is a no-op so a Controller without WithMetrics behaves as before.
func (m *Metrics) recordSuccess() {
	if m == nil {
		return
	}
	m.lastSuccess.SetToCurrentTime()
}
