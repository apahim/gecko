package fleetmetrics

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/util/logger"
	"github.com/openshift-online/gecko/controllers/util/setup"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newTestLogger(t *testing.T) logger.Logger {
	t.Helper()
	log, err := logger.NewLogger(logger.Config{
		Level:     "error",
		Format:    logger.FormatText,
		Component: "test",
		Version:   "test",
	})
	require.NoError(t, err)
	return log
}

// newCapturingLogger returns a logger whose output is readable from the buffer.
func newCapturingLogger(t *testing.T) (logger.Logger, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	log, err := logger.NewLogger(logger.Config{
		Level:     "error",
		Format:    logger.FormatText,
		Writer:    buf,
		Component: "test",
		Version:   "test",
	})
	require.NoError(t, err)
	return log, buf
}

func failingListReader(err error) client.Reader {
	return interceptor.NewClient(fake.NewClientBuilder().WithScheme(setup.NewScheme()).Build(), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return err
		},
	})
}

func TestCollectorListError(t *testing.T) {
	log, buf := newCapturingLogger(t)
	reg := prometheus.NewRegistry()
	sentinel := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_sentinel_total", Help: "Sentinel proving the rest of /metrics keeps serving."})
	reg.MustRegister(sentinel)
	c := NewClusterCollector(reg, failingListReader(errors.New("cache unavailable")), log)

	assert.Equal(t, 0, testutil.CollectAndCount(c), "a failed list must emit no series, not zeros")
	assert.Contains(t, buf.String(), "fleetmetrics: list Cluster for metrics")
	assert.Contains(t, buf.String(), "cache unavailable")

	server := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorHandling: promhttp.HTTPErrorOnError}))
	defer server.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "test_sentinel_total")
	for _, line := range strings.Split(string(body), "\n") {
		assert.False(t, strings.HasPrefix(line, "gecko_clusters"), "unexpected series on list failure: %s", line)
	}
}

func TestCollectorListUsesDeadline(t *testing.T) {
	var (
		sawDeadline bool
		remaining   time.Duration
	)
	reader := interceptor.NewClient(fake.NewClientBuilder().WithScheme(setup.NewScheme()).Build(), interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			var deadline time.Time
			deadline, sawDeadline = ctx.Deadline()
			remaining = time.Until(deadline)
			return context.DeadlineExceeded
		},
	})
	c := NewClusterCollector(prometheus.NewRegistry(), reader, newTestLogger(t))

	assert.Equal(t, 0, testutil.CollectAndCount(c), "a list that times out must emit nothing")
	require.True(t, sawDeadline, "Collect must bound its List with a deadline")
	assert.Positive(t, remaining)
	assert.LessOrEqual(t, remaining, listTimeout)
}

func TestCollectorCacheNotStarted(t *testing.T) {
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(privatev1.GroupVersion.WithKind("Cluster"), meta.RESTScopeNamespace)
	cc, err := cache.New(&rest.Config{Host: "http://127.0.0.1:1"}, cache.Options{Scheme: setup.NewScheme(), Mapper: mapper})
	require.NoError(t, err)
	log, buf := newCapturingLogger(t)
	c := NewClusterCollector(prometheus.NewRegistry(), cc, log)

	assert.Equal(t, 0, testutil.CollectAndCount(c), "an unstarted cache must emit no series")
	assert.Contains(t, buf.String(), "fleetmetrics: list Cluster for metrics")
	assert.Contains(t, buf.String(), "cache is not started")
}

func TestCollectorDescribeDoesNotList(t *testing.T) {
	listCalls := 0
	counting := interceptor.NewClient(fake.NewClientBuilder().WithScheme(setup.NewScheme()).Build(), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			listCalls++
			return c.List(ctx, list, opts...)
		},
	})
	reg := prometheus.NewPedanticRegistry()
	NewClusterCollector(reg, counting, newTestLogger(t))
	assert.Zero(t, listCalls, "registration must not list")

	_, err := reg.Gather()
	require.NoError(t, err)
	assert.Equal(t, 1, listCalls, "one Gather must list exactly once")
}

func TestCollectorLint(t *testing.T) {
	c := NewClusterCollector(prometheus.NewRegistry(), newClusterReader(t,
		newCluster("p", "a", cond("ResourcesApplied", metav1.ConditionFalse, "ApplyFailed")),
		newDeletingCluster("p", "b")), newTestLogger(t))

	problems, err := testutil.CollectAndLint(c)
	require.NoError(t, err)
	assert.Empty(t, problems)
}

func TestCollectorIdempotent(t *testing.T) {
	reader := newClusterReader(t,
		newCluster("p", "a", cond("ResourcesApplied", metav1.ConditionFalse, "ApplyFailed")),
		newCluster("p", "b",
			cond("VersionResolved", metav1.ConditionFalse, "VersionNotFoundInCatalog"),
			cond("ControlPlaneUpgradeDegraded", metav1.ConditionTrue, "HostedClusterDegraded")),
		newCluster("q", "c"),
		newDeletingCluster("q", "d", cond("ResourcesApplied", metav1.ConditionUnknown, "PlacementNotReady")),
	)
	expected := expectedClusterExposition(3, 1, map[[2]string]float64{
		{"ResourcesApplied", "ApplyFailed"}:                      1,
		{"ResourcesApplied", "PlacementNotReady"}:                1,
		{"VersionResolved", "VersionNotFoundInCatalog"}:          1,
		{"ControlPlaneUpgradeDegraded", "HostedClusterDegraded"}: 1,
	})

	first := NewClusterCollector(prometheus.NewRegistry(), reader, newTestLogger(t))
	for i := range 3 {
		require.NoError(t, testutil.CollectAndCompare(first, strings.NewReader(expected)), "collect %d on the same collector", i+1)
	}
	second := NewClusterCollector(prometheus.NewRegistry(), reader, newTestLogger(t))
	require.NoError(t, testutil.CollectAndCompare(second, strings.NewReader(expected)), "fresh collector over the same reader")
}
