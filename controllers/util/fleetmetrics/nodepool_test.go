package fleetmetrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/util/setup"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newNodePool(namespace, name string, conds ...metav1.Condition) *privatev1.NodePool {
	n := &privatev1.NodePool{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	n.Status.Conditions = conds
	return n
}

// newDeletingNodePool returns a NodePool whose deletion is pending on a
// finalizer. The fake client refuses a deletionTimestamp without a finalizer.
func newDeletingNodePool(namespace, name string, conds ...metav1.Condition) *privatev1.NodePool {
	n := newNodePool(namespace, name, conds...)
	deletedAt := metav1.Unix(1_700_000_000, 0)
	n.DeletionTimestamp = &deletedAt
	n.Finalizers = []string{"test"}
	return n
}

func newNodePoolReader(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(setup.NewScheme()).WithObjects(objs...).Build()
}

const nodePoolsHelp = "# HELP gecko_nodepools Number of NodePool resources in the controller's informer cache by state: active, or deleting once deletionTimestamp is set.\n" +
	"# TYPE gecko_nodepools gauge\n"

func TestNodePoolCollectorTotals(t *testing.T) {
	tests := []struct {
		name string
		objs []client.Object
		want string
	}{
		{
			name: "empty fleet emits both states at zero",
			want: `gecko_nodepools{state="active"} 0
gecko_nodepools{state="deleting"} 0
`,
		},
		{
			name: "active across namespaces plus one deleting",
			objs: []client.Object{
				newNodePool("proj-a", "one"),
				newNodePool("proj-b", "two"),
				newDeletingNodePool("proj-b", "three"),
			},
			want: `gecko_nodepools{state="active"} 2
gecko_nodepools{state="deleting"} 1
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewNodePoolCollector(prometheus.NewRegistry(), newNodePoolReader(t, tt.objs...), newTestLogger(t))
			require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(nodePoolsHelp+tt.want), "gecko_nodepools"))
		})
	}
}

func TestNodePoolCollectorExposed(t *testing.T) {
	reg := prometheus.NewRegistry()
	NewNodePoolCollector(reg, newNodePoolReader(t,
		newNodePool("proj-a", "one", cond("NodePoolUpgradeDegraded", metav1.ConditionTrue, "TargetRejected"))), newTestLogger(t))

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
	assert.Contains(t, string(body), `gecko_nodepools{state="active"} 1`)
	assert.Contains(t, string(body), `gecko_nodepools_conditions{condition="NodePoolUpgradeDegraded",reason="TargetRejected"} 1`)
}

func TestNodePoolCollectorListError(t *testing.T) {
	log, buf := newCapturingLogger(t)
	c := NewNodePoolCollector(prometheus.NewRegistry(), failingListReader(errors.New("cache unavailable")), log)

	assert.Equal(t, 0, testutil.CollectAndCount(c), "a failed list must emit no series, not zeros")
	assert.Contains(t, buf.String(), "fleetmetrics: list NodePool for metrics")
	assert.Contains(t, buf.String(), "cache unavailable")
}

const (
	nodePoolsConditions = "gecko_nodepools_conditions"
	nodePoolsTotals     = "gecko_nodepools"
)

const nodePoolConditionsHelp = "# HELP gecko_nodepools_conditions Number of NodePool resources whose gecko-owned condition is present but not in its expected status (Unknown included), by condition type and allowlisted reason; any other reason is reported as other.\n" +
	"# TYPE gecko_nodepools_conditions gauge\n"

// nodePoolPairs pins the gecko_nodepools_conditions label set: every
// condition's allowlisted reasons in declared order, then other. Changing the
// allowlist is a contract change for GCP-1581 consumers and must change this
// list too.
var nodePoolPairs = [][2]string{
	{"NodePoolResourcesApplied", "PlacementNotReady"},
	{"NodePoolResourcesApplied", "VersionResolutionNotReady"},
	{"NodePoolResourcesApplied", "VersionMismatch"},
	{"NodePoolResourcesApplied", "GARReaderGrantPending"},
	{"NodePoolResourcesApplied", "GARReaderGrantCheckFailed"},
	{"NodePoolResourcesApplied", "DispatchPending"},
	{"NodePoolResourcesApplied", "ResourcesNotFound"},
	{"NodePoolResourcesApplied", "ManifestBuildFailed"},
	{"NodePoolResourcesApplied", "NoApplyDesires"},
	{"NodePoolResourcesApplied", "Pending"},
	{"NodePoolResourcesApplied", "ApplyFailed"},
	{"NodePoolResourcesApplied", "other"},
	{"NodePoolVersionResolved", "ReleaseVersionNotSet"},
	{"NodePoolVersionResolved", "VersionNotFoundInCatalog"},
	{"NodePoolVersionResolved", "VersionNotInChannelGroup"},
	{"NodePoolVersionResolved", "other"},
	{"NodePoolUpgradeDegraded", "VersionResolutionFailed"},
	{"NodePoolUpgradeDegraded", "PreparationFailed"},
	{"NodePoolUpgradeDegraded", "TargetSuperseded"},
	{"NodePoolUpgradeDegraded", "TargetRejected"},
	{"NodePoolUpgradeDegraded", "other"},
}

func TestNodePoolConditionCounts(t *testing.T) {
	const (
		ra  = "NodePoolResourcesApplied"
		vr  = "NodePoolVersionResolved"
		upd = "NodePoolUpgradeDegraded"
	)
	tests := []struct {
		name string
		objs []client.Object
		want map[[2]string]float64
	}{
		{
			name: "ResourcesApplied False ApplyFailed",
			objs: []client.Object{newNodePool("p", "a", cond(ra, metav1.ConditionFalse, "ApplyFailed"))},
			want: map[[2]string]float64{{ra, "ApplyFailed"}: 1},
		},
		{
			name: "ResourcesApplied Unknown GARReaderGrantPending counts",
			objs: []client.Object{newNodePool("p", "a", cond(ra, metav1.ConditionUnknown, "GARReaderGrantPending"))},
			want: map[[2]string]float64{{ra, "GARReaderGrantPending"}: 1},
		},
		{
			name: "ResourcesApplied Unknown DispatchPending counts",
			objs: []client.Object{newNodePool("p", "a", cond(ra, metav1.ConditionUnknown, "DispatchPending"))},
			want: map[[2]string]float64{{ra, "DispatchPending"}: 1},
		},
		{
			name: "VersionResolved False VersionNotFoundInCatalog",
			objs: []client.Object{newNodePool("p", "a", cond(vr, metav1.ConditionFalse, "VersionNotFoundInCatalog"))},
			want: map[[2]string]float64{{vr, "VersionNotFoundInCatalog"}: 1},
		},
		{
			name: "VersionResolved Unknown ReleaseVersionNotSet counts",
			objs: []client.Object{newNodePool("p", "a", cond(vr, metav1.ConditionUnknown, "ReleaseVersionNotSet"))},
			want: map[[2]string]float64{{vr, "ReleaseVersionNotSet"}: 1},
		},
		{
			name: "UpgradeDegraded True TargetRejected",
			objs: []client.Object{newNodePool("p", "a", cond(upd, metav1.ConditionTrue, "TargetRejected"))},
			want: map[[2]string]float64{{upd, "TargetRejected"}: 1},
		},
		{
			name: "UpgradeDegraded True unrecognized reason buckets to other",
			objs: []client.Object{newNodePool("p", "a", cond(upd, metav1.ConditionTrue, "SomeFutureReason"))},
			want: map[[2]string]float64{{upd, "other"}: 1},
		},
		{
			name: "UpgradeDegraded False is the expected status",
			objs: []client.Object{newNodePool("p", "a", cond(upd, metav1.ConditionFalse, "AsExpected"))},
		},
		{
			name: "ResourcesApplied True is the expected status",
			objs: []client.Object{newNodePool("p", "a", cond(ra, metav1.ConditionTrue, "AllResourcesApplied"))},
		},
		{
			name: "no conditions is not counted but the nodepool is still in the totals",
			objs: []client.Object{newNodePool("p", "a")},
		},
		{
			name: "mirrored and non-D-04 conditions are never counted",
			objs: []client.Object{newNodePool("p", "a",
				cond("NodePoolAvailable", metav1.ConditionFalse, "ApplyFailed"),
				cond("NodePoolProgressing", metav1.ConditionTrue, "Pending"),
				cond("NodePoolHealthy", metav1.ConditionFalse, "ApplyFailed"),
				cond("NodePoolUpgradeProgressing", metav1.ConditionTrue, "TargetRejected"))},
		},
		{
			name: "Cluster condition type names on a nodepool are never counted",
			objs: []client.Object{newNodePool("p", "a",
				cond("ResourcesApplied", metav1.ConditionFalse, "ApplyFailed"),
				cond("VersionResolved", metav1.ConditionFalse, "VersionNotFoundInCatalog"))},
		},
		{
			name: "empty reason buckets to other",
			objs: []client.Object{newNodePool("p", "a", cond(vr, metav1.ConditionFalse, ""))},
			want: map[[2]string]float64{{vr, "other"}: 1},
		},
		{
			name: "one nodepool mismatched on all three types",
			objs: []client.Object{newNodePool("p", "a",
				cond(ra, metav1.ConditionFalse, "Pending"),
				cond(vr, metav1.ConditionUnknown, "ReleaseVersionNotSet"),
				cond(upd, metav1.ConditionTrue, "PreparationFailed"))},
			want: map[[2]string]float64{
				{ra, "Pending"}:              1,
				{vr, "ReleaseVersionNotSet"}: 1,
				{upd, "PreparationFailed"}:   1,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := prometheus.NewPedanticRegistry()
			NewNodePoolCollector(reg, newNodePoolReader(t, tt.objs...), newTestLogger(t))

			got := gatherPairs(t, reg, nodePoolsConditions)
			require.Len(t, got, len(nodePoolPairs))
			var wantSum float64
			for _, p := range nodePoolPairs {
				assert.Equal(t, tt.want[p], got[p], "pair %v", p)
				wantSum += tt.want[p]
			}
			assert.Equal(t, wantSum, sum(got))

			states := gatherStates(t, reg, nodePoolsTotals)
			assert.Equal(t, float64(len(tt.objs)), states[stateActive])
			assert.Zero(t, states[stateDeleting])
		})
	}
}

func TestNodePoolCollectorLabelSet(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	c := NewNodePoolCollector(reg, newNodePoolReader(t), newTestLogger(t))

	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)

	series := map[string]int{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			series[f.GetName()]++
			assert.Zero(t, m.GetGauge().GetValue(), "%s must be 0 on an empty fleet", f.GetName())
			var names []string
			for _, l := range m.GetLabel() {
				names = append(names, l.GetName())
			}
			switch f.GetName() {
			case nodePoolsTotals:
				assert.Equal(t, []string{"state"}, names)
			case nodePoolsConditions:
				assert.Equal(t, []string{"condition", "reason"}, names)
			}
		}
	}
	assert.Equal(t, map[string]int{nodePoolsTotals: 2, nodePoolsConditions: 21}, series)

	got := make([][2]string, 0, len(nodePoolPairs))
	for p := range gatherPairs(t, reg, nodePoolsConditions) {
		got = append(got, p)
	}
	assert.ElementsMatch(t, nodePoolPairs, got)
	assert.Equal(t, 23, testutil.CollectAndCount(c))

	// Guards the label contract against an API rename: the literal in the
	// collector must keep matching the constant the upgrade controller writes.
	var upgradeDegraded string
	for _, spec := range nodePoolConditions {
		if spec.condType == privatev1.NodePoolUpgradeDegraded {
			upgradeDegraded = spec.condType
		}
	}
	assert.Equal(t, privatev1.NodePoolUpgradeDegraded, upgradeDegraded)
}

func TestNodePoolCollectorNoIdentifiersInLabels(t *testing.T) {
	const (
		name      = "acme-prod-pool"
		namespace = "customer-project-1234"
		uid       = "0b0e8a52-5e0c-4a43-9d54-uid-secret"
		message   = "secret-message-text"
	)
	pool := newNodePool(namespace, name, metav1.Condition{
		Type: "NodePoolUpgradeDegraded", Status: metav1.ConditionTrue, Reason: name, Message: message,
	})
	pool.UID = uid

	reg := prometheus.NewPedanticRegistry()
	NewNodePoolCollector(reg, newNodePoolReader(t, pool), newTestLogger(t))

	server := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorHandling: promhttp.HTTPErrorOnError}))
	defer server.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	for _, leaked := range []string{name, namespace, uid, message} {
		assert.NotContains(t, string(body), leaked)
	}
	assert.Equal(t, 1.0, gatherPairs(t, reg, nodePoolsConditions)[[2]string{"NodePoolUpgradeDegraded", "other"}])
}

// expectedNodePoolExposition renders the full expected output of a NodePool
// collector: the totals and every pinned condition pair, zero unless named.
func expectedNodePoolExposition(active, deleting int, nonZero map[[2]string]float64) string {
	var b strings.Builder
	b.WriteString(nodePoolsHelp)
	fmt.Fprintf(&b, "gecko_nodepools{state=\"active\"} %d\n", active)
	fmt.Fprintf(&b, "gecko_nodepools{state=\"deleting\"} %d\n", deleting)
	b.WriteString(nodePoolConditionsHelp)
	for _, p := range nodePoolPairs {
		fmt.Fprintf(&b, "gecko_nodepools_conditions{condition=%q,reason=%q} %g\n", p[0], p[1], nonZero[p])
	}
	return b.String()
}

func TestNodePoolCollectorIdempotent(t *testing.T) {
	reader := newNodePoolReader(t,
		newNodePool("p", "a", cond("NodePoolResourcesApplied", metav1.ConditionFalse, "ApplyFailed")),
		newNodePool("p", "b",
			cond("NodePoolVersionResolved", metav1.ConditionFalse, "VersionNotFoundInCatalog"),
			cond("NodePoolUpgradeDegraded", metav1.ConditionTrue, "TargetRejected")),
		newDeletingNodePool("q", "c", cond("NodePoolResourcesApplied", metav1.ConditionUnknown, "DispatchPending")),
	)
	expected := expectedNodePoolExposition(2, 1, map[[2]string]float64{
		{"NodePoolResourcesApplied", "ApplyFailed"}:             1,
		{"NodePoolResourcesApplied", "DispatchPending"}:         1,
		{"NodePoolVersionResolved", "VersionNotFoundInCatalog"}: 1,
		{"NodePoolUpgradeDegraded", "TargetRejected"}:           1,
	})

	first := NewNodePoolCollector(prometheus.NewRegistry(), reader, newTestLogger(t))
	for i := range 3 {
		require.NoError(t, testutil.CollectAndCompare(first, strings.NewReader(expected)), "collect %d on the same collector", i+1)
	}
	second := NewNodePoolCollector(prometheus.NewRegistry(), reader, newTestLogger(t))
	require.NoError(t, testutil.CollectAndCompare(second, strings.NewReader(expected)), "fresh collector over the same reader")
}

func TestNodePoolCollectorTracksCreateDelete(t *testing.T) {
	ctx := context.Background()
	reader := newNodePoolReader(t)
	reg := prometheus.NewPedanticRegistry()
	c := NewNodePoolCollector(reg, reader, newTestLogger(t))
	pair := [2]string{"NodePoolUpgradeDegraded", "TargetSuperseded"}

	assertSeries := func(step string) {
		t.Helper()
		assert.Equal(t, 23, testutil.CollectAndCount(c), "series set must stay fixed: %s", step)
	}
	assertSeries("baseline")
	baseStates, basePairs := gatherStates(t, reg, nodePoolsTotals), gatherPairs(t, reg, nodePoolsConditions)

	pool := newNodePool("proj-a", "tracked", cond("NodePoolUpgradeDegraded", metav1.ConditionTrue, "TargetSuperseded"))
	pool.Finalizers = []string{"test"}
	require.NoError(t, reader.Create(ctx, pool))
	states, pairs := gatherStates(t, reg, nodePoolsTotals), gatherPairs(t, reg, nodePoolsConditions)
	assert.Equal(t, baseStates[stateActive]+1, states[stateActive])
	assert.Equal(t, basePairs[pair]+1, pairs[pair])
	assertSeries("after create")

	require.NoError(t, reader.Delete(ctx, pool))
	states, pairs = gatherStates(t, reg, nodePoolsTotals), gatherPairs(t, reg, nodePoolsConditions)
	assert.Equal(t, baseStates[stateActive], states[stateActive])
	assert.Equal(t, baseStates[stateDeleting]+1, states[stateDeleting])
	assert.Equal(t, basePairs[pair]+1, pairs[pair], "a deleting nodepool still counts until it leaves")
	assertSeries("after delete with finalizer held")

	var held privatev1.NodePool
	require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(pool), &held))
	held.Finalizers = nil
	require.NoError(t, reader.Update(ctx, &held))
	assert.Equal(t, baseStates, gatherStates(t, reg, nodePoolsTotals))
	assert.Equal(t, basePairs, gatherPairs(t, reg, nodePoolsConditions))
	assertSeries("after finalizer removed")
}
