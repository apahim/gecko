package firestore

import (
	"time"

	"cloud.google.com/go/firestore"
	"github.com/prometheus/client_golang/prometheus"
)

// Controller label values. These are the only two values the controller label
// takes: cmd supplies one of them once at startup via Client.WithMetrics and
// nothing derives the label at call time.
const (
	ControllerHC       = "hc"
	ControllerNodePool = "nodepool"
)

// desire_kind label values.
const (
	kindApply  = "apply"
	kindRead   = "read"
	kindDelete = "delete"
)

// result label values.
const (
	resultSuccess = "success"
	resultError   = "error"
)

var (
	writeKinds   = []string{kindApply, kindRead, kindDelete}
	writeResults = []string{resultSuccess, resultError}
)

// Metrics holds the desire-write instruments exported on the controller
// registry. Attach it to a Client with Client.WithMetrics.
type Metrics struct {
	writes   *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewMetrics creates the desire-write instruments and registers them on reg.
// It must be called at most once per registry.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gecko_desire_writes_total",
			Help: "Desire documents written to the Firestore specs database, by controller, desire kind and result.",
		}, []string{"controller", "desire_kind", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gecko_desire_write_duration_seconds",
			Help:    "Desire dispatch write duration against the Firestore specs database, by controller.",
			Buckets: prometheus.DefBuckets,
		}, []string{"controller"}),
	}
	reg.MustRegister(m.writes, m.duration)
	return m
}

// recorder is a Metrics bound to one controller. All methods are safe on a nil
// receiver so an uninstrumented Client behaves exactly as before.
type recorder struct {
	writes   map[string]map[string]prometheus.Counter // kind -> result -> counter
	duration prometheus.Observer
}

// forController binds m to a controller label and pre-creates its six writes
// series and its duration series at zero. It returns nil for a nil m.
func (m *Metrics) forController(controller string) *recorder {
	if m == nil {
		return nil
	}
	r := &recorder{
		writes:   make(map[string]map[string]prometheus.Counter, len(writeKinds)),
		duration: m.duration.WithLabelValues(controller),
	}
	for _, kind := range writeKinds {
		r.writes[kind] = make(map[string]prometheus.Counter, len(writeResults))
		for _, result := range writeResults {
			r.writes[kind][result] = m.writes.WithLabelValues(controller, kind, result)
		}
	}
	return r
}

// countWrites adds n desire documents to the (kind, result) series.
func (r *recorder) countWrites(kind, result string, n int) {
	if r == nil || n == 0 {
		return
	}
	r.writes[kind][result].Add(float64(n))
}

// observeSince records one write-duration observation measured from start.
func (r *recorder) observeSince(start time.Time) {
	if r == nil {
		return
	}
	r.duration.Observe(time.Since(start).Seconds())
}

// resultOf maps an error to the result label value.
func resultOf(err error) string {
	if err != nil {
		return resultError
	}
	return resultSuccess
}

// pendingWrite is one enqueued BulkWriter document write awaiting its result.
type pendingWrite struct {
	kind string
	wait func() error
}

// tally waits on every write in order, counts each under its kind as success or
// error, and returns the first error only after all writes are counted, so a
// failure never under-counts the jobs behind it.
func tally(rec *recorder, writes []pendingWrite) error {
	var first error
	for _, w := range writes {
		err := w.wait()
		rec.countWrites(w.kind, resultOf(err), 1)
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

// settle is the single write-phase exit for Apply and Observe. With nothing
// enqueued it returns nil without flushing, counting or observing. Otherwise it
// flushes once, tallies every write, records exactly one duration observation,
// and returns the first write error. flush is called even when rec is nil,
// because flushing is write behavior rather than metrics behavior.
func settle(rec *recorder, flush func(), writes []pendingWrite, start time.Time) error {
	if len(writes) == 0 {
		return nil
	}
	flush()
	err := tally(rec, writes)
	rec.observeSince(start)
	return err
}

// jobWait adapts a BulkWriter job to a pendingWrite wait function that returns
// only the job's write error.
func jobWait(job *firestore.BulkWriterJob) func() error {
	return func() error {
		_, err := job.Results()
		return err
	}
}
