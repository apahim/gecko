// Package fleetmetrics exports fleet-level gauges computed from a controller's
// informer cache.
//
// The collectors are stateless list-per-scrape gauges, modeled on HyperShift's
// hostedClustersMetricsCollector: every scrape lists the kind from the cache and
// emits const metrics, and nothing is carried between scrapes, so informer
// resyncs and pod restarts cannot double-count.
//
// Every replica emits. setup.NewManager runs with LeaderElection false and every
// chart sets replicaCount 1, so there is no leader gate. If a controller ever
// runs more than one replica, consumers must aggregate with max() rather than
// sum(), because each replica reports the whole fleet.
package fleetmetrics

import (
	"context"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// State label values for the totals gauge.
const (
	stateActive   = "active"
	stateDeleting = "deleting"
)

// reasonOther is the label value for any condition reason that is not on the
// allowlist, an empty reason included.
const reasonOther = "other"

// listTimeout bounds the cache List in Collect. controller-runtime starts the
// metrics server before the caches, so an unbounded List could hang a scrape
// while the informer is still syncing.
const listTimeout = 5 * time.Second

// object is the part of a listed resource the collector counts.
type object struct {
	deleting   bool
	conditions []metav1.Condition
}

// conditionSpec is one gecko-owned condition type, the status it is expected to
// hold, and the reasons that may appear as label values.
type conditionSpec struct {
	condType string
	expected metav1.ConditionStatus
	reasons  []string
}

// bucket maps a condition reason to its label value: the reason itself when it
// is allowlisted, reasonOther otherwise. It is the only path from object data
// into a label value.
func (s conditionSpec) bucket(reason string) string {
	if slices.Contains(s.reasons, reason) {
		return reason
	}
	return reasonOther
}

// listFunc lists one kind from r and reduces it to counted objects.
type listFunc func(ctx context.Context, r client.Reader) ([]object, error)

// kindSpec describes one kind's gauges.
type kindSpec struct {
	// kind is used in log text only and never becomes a label value.
	kind       string
	totalName  string
	totalHelp  string
	condName   string
	condHelp   string
	conditions []conditionSpec
	list       listFunc
}

// Collector is a stateless prometheus.Collector over one resource kind. Its
// fields are written only in newCollector, so concurrent Collect calls share no
// mutable state.
type Collector struct {
	reader    client.Reader
	log       logger.Logger
	kind      string
	totalDesc *prometheus.Desc
	condDesc  *prometheus.Desc
	specs     []conditionSpec
	list      listFunc
}

// newCollector builds a Collector for k and registers it on reg exactly once.
func newCollector(reg prometheus.Registerer, reader client.Reader, log logger.Logger, k kindSpec) *Collector {
	c := &Collector{
		reader:    reader,
		log:       log,
		kind:      k.kind,
		totalDesc: prometheus.NewDesc(k.totalName, k.totalHelp, []string{"state"}, nil),
		condDesc:  prometheus.NewDesc(k.condName, k.condHelp, []string{"condition", "reason"}, nil),
		specs:     k.conditions,
		list:      k.list,
	}
	reg.MustRegister(c)
	return c
}

// Describe sends the static descriptors. It must never list or call Collect, so
// registering before mgr.Start does not touch the cache and the collector stays
// a checked collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.totalDesc
	ch <- c.condDesc
}

// Collect lists the kind from the cache and emits the gauges. When the list
// fails it logs and emits nothing: a zero total would look like an empty fleet,
// and an invalid metric would fail the whole /metrics response.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()

	objects, err := c.list(ctx, c.reader)
	if err != nil {
		c.log.Errorf(ctx, "fleetmetrics: list %s for metrics: %v", c.kind, err)
		return
	}

	// Counts live in locals only, so parallel scrapes never share them and
	// nothing carries over to the next scrape.
	totals := map[string]int{stateActive: 0, stateDeleting: 0}
	counts := c.zeroCounts()
	for _, o := range objects {
		if o.deleting {
			totals[stateDeleting]++
		} else {
			totals[stateActive]++
		}
		for i, spec := range c.specs {
			// Looking up each fixed spec counts an object at most once per
			// type and ignores mirrored HostedCluster conditions by construction.
			cond := meta.FindStatusCondition(o.conditions, spec.condType)
			if cond == nil || cond.Status == spec.expected {
				continue
			}
			counts[i][spec.bucket(cond.Reason)]++
		}
	}

	ch <- prometheus.MustNewConstMetric(c.totalDesc, prometheus.GaugeValue, float64(totals[stateActive]), stateActive)
	ch <- prometheus.MustNewConstMetric(c.totalDesc, prometheus.GaugeValue, float64(totals[stateDeleting]), stateDeleting)
	for i, spec := range c.specs {
		for _, reason := range append(slices.Clone(spec.reasons), reasonOther) {
			ch <- prometheus.MustNewConstMetric(c.condDesc, prometheus.GaugeValue, float64(counts[i][reason]), spec.condType, reason)
		}
	}
}

// zeroCounts returns one count map per spec with every allowlisted reason and
// reasonOther at 0, so a healthy or empty fleet still reports explicit zeros.
func (c *Collector) zeroCounts() []map[string]int {
	counts := make([]map[string]int, len(c.specs))
	for i, spec := range c.specs {
		counts[i] = map[string]int{reasonOther: 0}
		for _, reason := range spec.reasons {
			counts[i][reason] = 0
		}
	}
	return counts
}
