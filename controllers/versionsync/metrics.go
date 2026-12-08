package versionsync

import (
	"context"
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// Operation label values: where in a sync the failure happened.
const (
	opListChannels = "list_channels"
	opFetch        = "fetch"
	opApply        = "apply"
)

// Reason label values. The set is fixed so the label cardinality stays bounded
// and no error text, URL, Channel name, or version string reaches a label.
const (
	reasonNoChannels          = "no_channels"
	reasonUpstreamUnavailable = "upstream_unavailable"
	reasonInvalidData         = "invalid_data"
	reasonAPIError            = "api_error"
	reasonUnknown             = "unknown"
)

// errNoChannels reports that the platform API holds no Channel resources.
var errNoChannels = errors.New("no Channel resources found")

// Metrics exposes version catalog synchronization health on the
// controller-runtime registry served by the manager.
type Metrics struct {
	lastSuccess prometheus.Gauge
	errors      *prometheus.CounterVec
}

// NewMetrics builds the version-sync metrics and registers them on reg. Call it
// once per process; tests pass a fresh prometheus.NewRegistry().
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gecko_version_sync_last_success_timestamp_seconds",
			Help: "Unix time of the last version catalog sync that fetched and applied successfully.",
		}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gecko_version_sync_errors_total",
			Help: "Version catalog sync failures by operation and fixed reason.",
		}, []string{"operation", "reason"}),
	}
	reg.MustRegister(m.lastSuccess, m.errors)

	// Pre-create every reachable pair so the first failure is visible to
	// rate() and increase() instead of appearing from nothing.
	for _, pair := range [][2]string{
		{opListChannels, reasonAPIError},
		{opListChannels, reasonNoChannels},
		{opListChannels, reasonUnknown},
		{opFetch, reasonUpstreamUnavailable},
		{opFetch, reasonInvalidData},
		{opFetch, reasonUnknown},
		{opApply, reasonAPIError},
		{opApply, reasonUnknown},
	} {
		m.errors.WithLabelValues(pair[0], pair[1])
	}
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

// recordError counts one failed sync attempt. A nil receiver is a no-op.
func (m *Metrics) recordError(operation, reason string) {
	if m == nil {
		return
	}
	m.errors.WithLabelValues(operation, reason).Inc()
}

// reasonError tags an error with a fixed metric reason. Error() delegates so
// existing messages stay byte-identical.
type reasonError struct {
	reason string
	err    error
}

func (e *reasonError) Error() string { return e.err.Error() }
func (e *reasonError) Unwrap() error { return e.err }

// markReason tags err with reason, returning nil for a nil err.
func markReason(reason string, err error) error {
	if err == nil {
		return nil
	}
	return &reasonError{reason: reason, err: err}
}

// reasonOf returns the reason tagged on err, or reasonUnknown.
func reasonOf(err error) string {
	var tagged *reasonError
	if errors.As(err, &tagged) {
		return tagged.reason
	}
	return reasonUnknown
}

// recordFailure counts a failed sync attempt once. A canceled context means
// the manager is shutting down, which is not an upstream outage, so it is
// not counted.
func (c *Controller) recordFailure(ctx context.Context, operation string, err error) {
	if ctx.Err() != nil {
		return
	}
	c.metrics.recordError(operation, reasonOf(err))
}
