package firestore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/util/logger"
)

func newTestMetrics(t *testing.T) (*prometheus.Registry, *Metrics, *recorder) {
	t.Helper()
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	return reg, m, m.forController(ControllerHC)
}

// writesValue reads one gecko_desire_writes_total child.
func writesValue(m *Metrics, controller, kind, result string) float64 {
	return testutil.ToFloat64(m.writes.WithLabelValues(controller, kind, result))
}

// durationSamples returns the total histogram sample count for controller.
func durationSamples(t *testing.T, reg *prometheus.Registry, controller string) uint64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var count uint64
	for _, mf := range families {
		if mf.GetName() != "gecko_desire_write_duration_seconds" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			for _, l := range metric.GetLabel() {
				if l.GetName() == "controller" && l.GetValue() == controller {
					count += metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return count
}

// allWrites returns every (kind, result) value for one controller.
func allWrites(m *Metrics, controller string) map[string]float64 {
	out := map[string]float64{}
	for _, kind := range writeKinds {
		for _, result := range writeResults {
			out[kind+"/"+result] = writesValue(m, controller, kind, result)
		}
	}
	return out
}

func TestDesireMetricsRecorderCountsPerKindAndResult(t *testing.T) {
	_, m, rec := newTestMetrics(t)

	rec.countWrites(kindApply, resultSuccess, 3)
	rec.countWrites(kindRead, resultError, 0) // n == 0 changes nothing

	got := allWrites(m, ControllerHC)
	for key, v := range got {
		if key == "apply/success" {
			assert.InDelta(t, 3, v, 0, key)
			continue
		}
		assert.InDelta(t, 0, v, 0, key)
	}
}

func TestDesireMetricsPreCreatesBoundControllerSeries(t *testing.T) {
	reg, m, _ := newTestMetrics(t)

	assert.Equal(t, 6, testutil.CollectAndCount(m.writes))
	assert.Equal(t, 1, testutil.CollectAndCount(m.duration))
	assert.Equal(t, uint64(0), durationSamples(t, reg, ControllerHC))

	families, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		for _, metric := range mf.GetMetric() {
			for _, l := range metric.GetLabel() {
				if l.GetName() == "controller" {
					assert.Equal(t, ControllerHC, l.GetValue())
				}
			}
		}
	}
}

func TestDesireMetricsNilSafe(t *testing.T) {
	var nilMetrics *Metrics
	rec := nilMetrics.forController(ControllerHC)
	assert.Nil(t, rec)
	assert.NotPanics(t, func() {
		rec.countWrites(kindApply, resultSuccess, 2)
		rec.observeSince(time.Now())
	})

	log, err := logger.NewLogger(logger.DefaultConfig())
	require.NoError(t, err)
	c := New(log).WithMetrics(nil, ControllerHC)
	require.NotNil(t, c)
	assert.Nil(t, c.rec)

	first := errors.New("first")
	writes := []pendingWrite{
		{kind: kindApply, wait: func() error { return nil }},
		{kind: kindRead, wait: func() error { return first }},
	}
	require.ErrorIs(t, tally(nil, writes), first)

	flushes := 0
	err = settle(nil, func() { flushes++ }, writes, time.Now())
	require.ErrorIs(t, err, first)
	assert.Equal(t, 1, flushes)
}

func TestTallyCountsEveryWriteAndReturnsFirstError(t *testing.T) {
	_, m, rec := newTestMetrics(t)
	err1, err2 := errors.New("err1"), errors.New("err2")

	err := tally(rec, []pendingWrite{
		{kind: kindApply, wait: func() error { return nil }},
		{kind: kindRead, wait: func() error { return err1 }},
		{kind: kindApply, wait: func() error { return err2 }},
		{kind: kindRead, wait: func() error { return nil }},
	})

	require.ErrorIs(t, err, err1)
	assert.InDelta(t, 1, writesValue(m, ControllerHC, kindApply, resultSuccess), 0)
	assert.InDelta(t, 1, writesValue(m, ControllerHC, kindApply, resultError), 0)
	assert.InDelta(t, 1, writesValue(m, ControllerHC, kindRead, resultSuccess), 0)
	assert.InDelta(t, 1, writesValue(m, ControllerHC, kindRead, resultError), 0)
}

func TestTallyNoWrites(t *testing.T) {
	_, m, rec := newTestMetrics(t)

	require.NoError(t, tally(rec, nil))

	for key, v := range allWrites(m, ControllerHC) {
		assert.InDelta(t, 0, v, 0, key)
	}
}

func TestDesireMetricsSettleNothingEnqueued(t *testing.T) {
	reg, m, rec := newTestMetrics(t)
	flushes := 0

	err := settle(rec, func() { flushes++ }, nil, time.Now())

	require.NoError(t, err)
	assert.Equal(t, 0, flushes, "nothing enqueued must not flush")
	for key, v := range allWrites(m, ControllerHC) {
		assert.InDelta(t, 0, v, 0, key)
	}
	assert.Equal(t, uint64(0), durationSamples(t, reg, ControllerHC))
}

func TestDesireMetricsSettleFlushesThenTalliesAndObservesOnce(t *testing.T) {
	reg, m, rec := newTestMetrics(t)
	err1 := errors.New("err1")
	flushes := 0
	waitAfterFlush := func(result error) func() error {
		return func() error {
			if flushes == 0 {
				t.Error("wait called before flush")
			}
			return result
		}
	}

	err := settle(rec, func() { flushes++ }, []pendingWrite{
		{kind: kindApply, wait: waitAfterFlush(nil)},
		{kind: kindRead, wait: waitAfterFlush(err1)},
	}, time.Now())

	require.ErrorIs(t, err, err1)
	assert.Equal(t, 1, flushes)
	for key, v := range allWrites(m, ControllerHC) {
		switch key {
		case "apply/success", "read/error":
			assert.InDelta(t, 1, v, 0, key)
		default:
			assert.InDelta(t, 0, v, 0, key)
		}
	}
	assert.Equal(t, uint64(1), durationSamples(t, reg, ControllerHC))
}

func TestDesireMetricsZeroWriteObserve(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	log, err := logger.NewLogger(logger.DefaultConfig())
	require.NoError(t, err)
	// No dial options: any attempt to dial would fail or hang, so a nil error
	// proves Observe returned before clients().
	c := New(log).WithMetrics(m, ControllerNodePool)

	require.NoError(t, c.Observe(context.Background(), "p", "g", nil))

	for key, v := range allWrites(m, ControllerNodePool) {
		assert.InDelta(t, 0, v, 0, key)
	}
	assert.Equal(t, uint64(0), durationSamples(t, reg, ControllerNodePool))
	assert.Empty(t, c.cache, "zero-ref Observe must not dial")
}

func TestDesireMetricsLabelSet(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	m.forController(ControllerHC)
	m.forController(ControllerNodePool)

	assert.Equal(t, 12, testutil.CollectAndCount(m.writes))

	allowed := map[string]map[string]bool{
		"controller":  {ControllerHC: true, ControllerNodePool: true},
		"desire_kind": {kindApply: true, kindRead: true, kindDelete: true},
		"result":      {resultSuccess: true, resultError: true},
	}
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		for _, metric := range mf.GetMetric() {
			for _, l := range metric.GetLabel() {
				values, ok := allowed[l.GetName()]
				require.True(t, ok, "unexpected label name %q", l.GetName())
				assert.True(t, values[l.GetValue()], "label %s has unexpected value %q", l.GetName(), l.GetValue())
			}
		}
	}
}

func TestMetricsExposed(t *testing.T) {
	reg, _, _ := newTestMetrics(t)
	server := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	defer server.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	text := string(body)
	assert.Contains(t, text, `gecko_desire_writes_total{controller="hc",desire_kind="apply",result="success"} 0`)
	assert.Contains(t, text, `gecko_desire_write_duration_seconds_count{controller="hc"} 0`)
}
