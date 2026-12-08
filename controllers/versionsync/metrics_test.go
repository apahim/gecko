package versionsync

import (
	"context"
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
}
