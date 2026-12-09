package versionsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/versionresolution"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func successController(t *testing.T, m *Metrics) *Controller {
	t.Helper()
	return ciTestController(t, ciStore(t, ciChannel("good", "4.22.2", "4.22")), map[string][]ciTag{"4-good": {accepted("4.22.2")}}).WithMetrics(m)
}

func TestSyncMetricsSuccessAdvancesGauge(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	controller := successController(t, m)
	assert.Zero(t, testutil.ToFloat64(m.lastSuccess))

	before := float64(time.Now().UnixNano()) / 1e9
	controller.sync(context.Background(), newTestLogger(t))
	first := testutil.ToFloat64(m.lastSuccess)
	after := float64(time.Now().UnixNano()) / 1e9
	assert.GreaterOrEqual(t, first, before)
	assert.LessOrEqual(t, first, after)

	controller.sync(context.Background(), newTestLogger(t))
	assert.GreaterOrEqual(t, testutil.ToFloat64(m.lastSuccess), first)
}

func TestMetricsNilSafe(t *testing.T) {
	var m *Metrics
	assert.NotPanics(t, m.recordSuccess)

	controller := successController(t, nil)
	assert.NotPanics(t, func() { controller.sync(context.Background(), newTestLogger(t)) })
}

func TestMetricsExposed(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	successController(t, m).sync(context.Background(), newTestLogger(t))

	server := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	defer server.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Regexp(t, regexp.MustCompile(`(?m)^gecko_version_sync_last_success_timestamp_seconds [0-9.]*[1-9][0-9.e+]*$`), string(body))
	assert.Contains(t, string(body), `gecko_version_sync_errors_total{operation="fetch",reason="upstream_unavailable"} 0`)
}

var reachablePairs = [][2]string{
	{opListChannels, reasonAPIError},
	{opListChannels, reasonNoChannels},
	{opListChannels, reasonUnknown},
	{opFetch, reasonUpstreamUnavailable},
	{opFetch, reasonInvalidData},
	{opFetch, reasonUnknown},
	{opApply, reasonAPIError},
	{opApply, reasonUnknown},
}

// failingChannelList fails Channel lists and delegates every other call.
type failingChannelList struct{ client.Client }

func (c failingChannelList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*privatev1.ChannelList); ok {
		return errors.New("platform api unavailable")
	}
	return c.Client.List(ctx, list, opts...)
}

func counterTotal(t *testing.T, m *Metrics) float64 {
	t.Helper()
	total := 0.0
	for _, pair := range reachablePairs {
		total += testutil.ToFloat64(m.errors.WithLabelValues(pair[0], pair[1]))
	}
	return total
}

func cincinnatiController(t *testing.T, handler http.HandlerFunc, store client.Client, m *Metrics) *Controller {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return NewController(versionresolution.NewCincinnatiClient(server.URL, "amd64"), newTestLogger(t), store).WithMetrics(m)
}

func TestSyncMetricsFailures(t *testing.T) {
	stable := func() client.Object { c := testChannel("stable", "4.22"); return &c }
	tests := []struct {
		name      string
		build     func(t *testing.T, m *Metrics) *Controller
		operation string
		reason    string
	}{
		{"list channels API error", func(t *testing.T, m *Metrics) *Controller {
			return ciTestController(t, failingChannelList{ciStore(t)}, nil).WithMetrics(m)
		}, opListChannels, reasonAPIError},
		{"zero channels", func(t *testing.T, m *Metrics) *Controller {
			return ciTestController(t, ciStore(t), nil).WithMetrics(m)
		}, opListChannels, reasonNoChannels},
		{"cincinnati HTTP 500", func(t *testing.T, m *Metrics) *Controller {
			server := newCincinnatiServer(t, func(string) ([]versionresolution.ReleaseInfo, int) { return nil, http.StatusInternalServerError })
			t.Cleanup(server.Close)
			return newController(t, server, ciStore(t, stable())).WithMetrics(m)
		}, opFetch, reasonUpstreamUnavailable},
		{"cincinnati undecodable body", func(t *testing.T, m *Metrics) *Controller {
			return cincinnatiController(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, "{not json")
			}, ciStore(t, stable()), m)
		}, opFetch, reasonUpstreamUnavailable},
		{"release-controller index HTTP 500", func(t *testing.T, m *Metrics) *Controller {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/releasestreams/all" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			source, err := NewReleaseControllerClient(server.URL)
			require.NoError(t, err)
			return NewCIController(source, newTestLogger(t), ciStore(t, ciChannel("stable", "4.22.1", "4.22"))).WithMetrics(m)
		}, opFetch, reasonUpstreamUnavailable},
		{"invalid minimumSupportedVersion", func(t *testing.T, m *Metrics) *Controller {
			server := newCincinnatiServer(t, func(string) ([]versionresolution.ReleaseInfo, int) { return nil, http.StatusOK })
			t.Cleanup(server.Close)
			c := testChannel("stable", "4")
			return newController(t, server, ciStore(t, &c)).WithMetrics(m)
		}, opFetch, reasonInvalidData},
		{"conflicting release payloads", func(t *testing.T, m *Metrics) *Controller {
			server := newCincinnatiServer(t, func(channel string) ([]versionresolution.ReleaseInfo, int) {
				switch channel {
				case "stable-4.22":
					return []versionresolution.ReleaseInfo{{Version: "4.22.11", Payload: "quay.io/release:first"}}, http.StatusOK
				case "fast-4.22":
					return []versionresolution.ReleaseInfo{{Version: "4.22.11", Payload: "quay.io/release:second"}}, http.StatusOK
				}
				return nil, http.StatusOK
			})
			t.Cleanup(server.Close)
			fast, stableChannel := testChannel("fast", "4.22"), testChannel("stable", "4.22")
			return newController(t, server, ciStore(t, &fast, &stableChannel)).WithMetrics(m)
		}, opFetch, reasonInvalidData},
		{"apply create failure after successful fetch", func(t *testing.T, m *Metrics) *Controller {
			return ciTestController(t, failingVersionCreate{ciStore(t, ciChannel("test", "4.22.2", "4.22"))}, map[string][]ciTag{"4-test": {accepted("4.22.2")}}).WithMetrics(m)
		}, opApply, reasonAPIError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMetrics(prometheus.NewRegistry())
			tc.build(t, m).sync(context.Background(), newTestLogger(t))

			assert.InDelta(t, 1, testutil.ToFloat64(m.errors.WithLabelValues(tc.operation, tc.reason)), 0)
			assert.InDelta(t, 1, counterTotal(t, m), 0)
			assert.Equal(t, 8, testutil.CollectAndCount(m.errors))
			assert.Zero(t, testutil.ToFloat64(m.lastSuccess), "gauge must not advance on failure")
		})
	}
}

func TestSyncMetricsRepeatedFailureCountsEachAttempt(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	store := ciStore(t)
	controller := ciTestController(t, store, map[string][]ciTag{"4-good": {accepted("4.22.2")}}).WithMetrics(m)
	controller.sync(context.Background(), newTestLogger(t))
	controller.sync(context.Background(), newTestLogger(t))
	assert.InDelta(t, 2, testutil.ToFloat64(m.errors.WithLabelValues(opListChannels, reasonNoChannels)), 0)
	assert.Zero(t, testutil.ToFloat64(m.lastSuccess))

	require.NoError(t, store.Create(context.Background(), ciChannel("good", "4.22.2", "4.22")))
	controller.sync(context.Background(), newTestLogger(t))
	assert.InDelta(t, 2, testutil.ToFloat64(m.errors.WithLabelValues(opListChannels, reasonNoChannels)), 0)
	assert.InDelta(t, 2, counterTotal(t, m), 0)
	assert.Positive(t, testutil.ToFloat64(m.lastSuccess))
}

func TestSyncMetricsCancelledContextNotCounted(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	controller := successController(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	controller.sync(ctx, newTestLogger(t))
	assert.Zero(t, counterTotal(t, m))
	assert.Zero(t, testutil.ToFloat64(m.lastSuccess))
}

func TestReasonOf(t *testing.T) {
	base := errors.New("boom")
	assert.Equal(t, reasonUnknown, reasonOf(base))
	assert.Equal(t, reasonInvalidData, reasonOf(markReason(reasonInvalidData, base)))
	assert.Equal(t, reasonAPIError, reasonOf(fmt.Errorf("outer: %w", markReason(reasonAPIError, base))))
	assert.Equal(t, base.Error(), markReason(reasonAPIError, base).Error())
	assert.ErrorIs(t, markReason(reasonAPIError, base), base)
	assert.NoError(t, markReason(reasonAPIError, nil))
}

func TestMetricsLabelSet(t *testing.T) {
	reg := prometheus.NewRegistry()
	NewMetrics(reg)
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)

	operations := map[string]bool{opListChannels: true, opFetch: true, opApply: true}
	reasons := map[string]bool{reasonNoChannels: true, reasonUpstreamUnavailable: true, reasonInvalidData: true, reasonAPIError: true, reasonUnknown: true}
	names := map[string]bool{}
	for _, family := range families {
		names[family.GetName()] = true
		if family.GetName() != "gecko_version_sync_errors_total" {
			continue
		}
		assert.Len(t, family.GetMetric(), 8)
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			require.Len(t, labels, 2)
			assert.True(t, operations[labels["operation"]], "operation %q", labels["operation"])
			assert.True(t, reasons[labels["reason"]], "reason %q", labels["reason"])
		}
	}
	assert.Equal(t, map[string]bool{"gecko_version_sync_last_success_timestamp_seconds": true, "gecko_version_sync_errors_total": true}, names)
}

// flakyTemplateList fails WIFConfigTemplate list calls while fail is set.
type flakyTemplateList struct {
	client.Client
	fail *bool
}

func (c flakyTemplateList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*privatev1.WIFConfigTemplateList); ok && *c.fail {
		return errors.New("template catalog unavailable")
	}
	return c.Client.List(ctx, list, opts...)
}

// A failed WIFConfigTemplate read leaves stale Versions in place, so the
// catalog sync is incomplete: it is counted as an apply/api_error failure and
// the success timestamp keeps its previous value.
func TestSyncMetricsTemplateReadFailureIsIncomplete(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	fail := false
	store := flakyTemplateList{Client: ciStore(t, ciChannel("good", "4.22.2", "4.22")), fail: &fail}
	controller := ciTestController(t, store, map[string][]ciTag{"4-good": {accepted("4.22.2")}}).WithMetrics(m)

	controller.sync(context.Background(), newTestLogger(t))
	first := testutil.ToFloat64(m.lastSuccess)
	require.Positive(t, first)

	fail = true
	time.Sleep(10 * time.Millisecond)
	controller.sync(context.Background(), newTestLogger(t))
	assert.Equal(t, first, testutil.ToFloat64(m.lastSuccess), "an incomplete sync must not look fresh")
	assert.InDelta(t, 1, testutil.ToFloat64(m.errors.WithLabelValues(opApply, reasonAPIError)), 0)

	fail = false
	time.Sleep(10 * time.Millisecond)
	controller.sync(context.Background(), newTestLogger(t))
	assert.Greater(t, testutil.ToFloat64(m.lastSuccess), first, "recovery advances the gauge again")
}

// cancelOnStatusUpdate cancels the sync context when a Channel status is
// written, which is the reportDefaults step that runs just before the success
// timestamp is recorded.
type cancelOnStatusUpdate struct {
	client.Client
	cancel context.CancelFunc
}

func (c cancelOnStatusUpdate) Status() client.SubResourceWriter {
	return cancelStatusWriter{SubResourceWriter: c.Client.Status(), cancel: c.cancel}
}

type cancelStatusWriter struct {
	client.SubResourceWriter
	cancel context.CancelFunc
}

func (w cancelStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	w.cancel()
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func TestSyncMetricsCancelDuringReportDefaultsNotSuccess(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := cancelOnStatusUpdate{Client: ciStore(t, ciChannel("good", "4.22.2", "4.22")), cancel: cancel}
	controller := ciTestController(t, store, map[string][]ciTag{"4-good": {accepted("4.22.2")}}).WithMetrics(m)

	controller.sync(ctx, newTestLogger(t))
	require.Error(t, ctx.Err(), "the test store cancels the context during reportDefaults")
	assert.Zero(t, testutil.ToFloat64(m.lastSuccess), "a sync cancelled before completion must not record success")
	assert.Zero(t, counterTotal(t, m))
}
