package fleetmetrics

import (
	"context"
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

func newCluster(namespace, name string, conds ...metav1.Condition) *privatev1.Cluster {
	c := &privatev1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	c.Status.Conditions = conds
	return c
}

// newDeletingCluster returns a Cluster whose deletion is pending on a finalizer.
// The fake client refuses a deletionTimestamp without a finalizer.
func newDeletingCluster(namespace, name string, conds ...metav1.Condition) *privatev1.Cluster {
	c := newCluster(namespace, name, conds...)
	deletedAt := metav1.Unix(1_700_000_000, 0)
	c.DeletionTimestamp = &deletedAt
	c.Finalizers = []string{"test"}
	return c
}

func newClusterReader(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(setup.NewScheme()).WithObjects(objs...).Build()
}

const clustersHelp = "# HELP gecko_clusters Number of Cluster resources in the controller's informer cache by state: active, or deleting once deletionTimestamp is set.\n" +
	"# TYPE gecko_clusters gauge\n"

func TestClusterCollectorTotals(t *testing.T) {
	tests := []struct {
		name string
		objs []client.Object
		want string
	}{
		{
			name: "empty fleet emits both states at zero",
			want: `gecko_clusters{state="active"} 0
gecko_clusters{state="deleting"} 0
`,
		},
		{
			name: "active across namespaces plus one deleting",
			objs: []client.Object{
				newCluster("proj-a", "one"),
				newCluster("proj-a", "two"),
				newCluster("proj-b", "three"),
				newDeletingCluster("proj-b", "four"),
			},
			want: `gecko_clusters{state="active"} 3
gecko_clusters{state="deleting"} 1
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewClusterCollector(prometheus.NewRegistry(), newClusterReader(t, tt.objs...), newTestLogger(t))
			require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(clustersHelp+tt.want), "gecko_clusters"))
		})
	}
}

func TestClusterCollectorExposed(t *testing.T) {
	reg := prometheus.NewRegistry()
	NewClusterCollector(reg, newClusterReader(t, newCluster("proj-a", "one"), newCluster("proj-a", "two")), newTestLogger(t))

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
	assert.Contains(t, string(body), `gecko_clusters{state="active"} 2`)
	assert.Contains(t, string(body), `gecko_clusters{state="deleting"} 0`)
}

const clusterConditionsHelp = "# HELP gecko_clusters_conditions Number of Cluster resources whose gecko-owned condition is present but not in its expected status (Unknown included), by condition type and allowlisted reason; any other reason is reported as other.\n" +
	"# TYPE gecko_clusters_conditions gauge\n"

// clusterPairs pins the gecko_clusters_conditions label set: every condition's
// allowlisted reasons in declared order, then other. Changing the allowlist is a
// contract change for GCP-1581 consumers and must change this list too.
var clusterPairs = [][2]string{
	{"ResourcesApplied", "PlacementNotReady"},
	{"ResourcesApplied", "VersionResolutionNotReady"},
	{"ResourcesApplied", "VersionMismatch"},
	{"ResourcesApplied", "ResourcesNotFound"},
	{"ResourcesApplied", "ManifestBuildFailed"},
	{"ResourcesApplied", "NoApplyDesires"},
	{"ResourcesApplied", "Pending"},
	{"ResourcesApplied", "ApplyFailed"},
	{"ResourcesApplied", "other"},
	{"VersionResolved", "ReleaseVersionNotSet"},
	{"VersionResolved", "VersionNotFoundInCatalog"},
	{"VersionResolved", "VersionNotInChannelGroup"},
	{"VersionResolved", "other"},
	{"ControlPlaneUpgradeDegraded", "TargetSelectionFailed"},
	{"ControlPlaneUpgradeDegraded", "InvalidMaintenanceWindow"},
	{"ControlPlaneUpgradeDegraded", "TargetNotAvailable"},
	{"ControlPlaneUpgradeDegraded", "VersionNotInChannelGroup"},
	{"ControlPlaneUpgradeDegraded", "PreparationFailed"},
	{"ControlPlaneUpgradeDegraded", "ReleaseNotAccepted"},
	{"ControlPlaneUpgradeDegraded", "HostedClusterDegraded"},
	{"ControlPlaneUpgradeDegraded", "WaitingForHostedClusterFeedback"},
	{"ControlPlaneUpgradeDegraded", "other"},
}

func cond(condType string, status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: condType, Status: status, Reason: reason}
}

// gatherPairs returns the series of the named conditions family from reg keyed
// by (condition, reason). It reads the gathered families through their getters.
func gatherPairs(t *testing.T, reg *prometheus.Registry, name string) map[[2]string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	out := map[[2]string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out[[2]string{labels["condition"], labels["reason"]}] = m.GetGauge().GetValue()
		}
	}
	return out
}

// gatherStates returns the series of the named totals family from reg keyed by
// state.
func gatherStates(t *testing.T, reg *prometheus.Registry, name string) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				out[l.GetValue()] = m.GetGauge().GetValue()
			}
		}
	}
	return out
}

func sum(pairs map[[2]string]float64) float64 {
	var total float64
	for _, v := range pairs {
		total += v
	}
	return total
}

func TestClusterConditionCounts(t *testing.T) {
	const (
		ra   = "ResourcesApplied"
		vr   = "VersionResolved"
		cpud = "ControlPlaneUpgradeDegraded"
	)
	tests := []struct {
		name string
		objs []client.Object
		want map[[2]string]float64
	}{
		{
			name: "ResourcesApplied False ApplyFailed",
			objs: []client.Object{newCluster("p", "a", cond(ra, metav1.ConditionFalse, "ApplyFailed"))},
			want: map[[2]string]float64{{ra, "ApplyFailed"}: 1},
		},
		{
			name: "VersionResolved False VersionNotFoundInCatalog",
			objs: []client.Object{newCluster("p", "a", cond(vr, metav1.ConditionFalse, "VersionNotFoundInCatalog"))},
			want: map[[2]string]float64{{vr, "VersionNotFoundInCatalog"}: 1},
		},
		{
			name: "Unknown counts",
			objs: []client.Object{newCluster("p", "a", cond(ra, metav1.ConditionUnknown, "PlacementNotReady"))},
			want: map[[2]string]float64{{ra, "PlacementNotReady"}: 1},
		},
		{
			name: "ResourcesApplied True is the expected status",
			objs: []client.Object{newCluster("p", "a", cond(ra, metav1.ConditionTrue, "AllResourcesApplied"))},
		},
		{
			name: "ControlPlaneUpgradeDegraded False is the expected status",
			objs: []client.Object{newCluster("p", "a", cond(cpud, metav1.ConditionFalse, "AsExpected"))},
		},
		{
			name: "ControlPlaneUpgradeDegraded True HostedClusterDegraded",
			objs: []client.Object{newCluster("p", "a", cond(cpud, metav1.ConditionTrue, "HostedClusterDegraded"))},
			want: map[[2]string]float64{{cpud, "HostedClusterDegraded"}: 1},
		},
		{
			name: "ControlPlaneUpgradeDegraded Unknown WaitingForHostedClusterFeedback",
			objs: []client.Object{newCluster("p", "a", cond(cpud, metav1.ConditionUnknown, "WaitingForHostedClusterFeedback"))},
			want: map[[2]string]float64{{cpud, "WaitingForHostedClusterFeedback"}: 1},
		},
		{
			name: "unrecognized reason buckets to other",
			objs: []client.Object{newCluster("p", "a", cond(cpud, metav1.ConditionTrue, "SomeFutureReason"))},
			want: map[[2]string]float64{{cpud, "other"}: 1},
		},
		{
			name: "empty reason buckets to other",
			objs: []client.Object{newCluster("p", "a", cond(ra, metav1.ConditionFalse, ""))},
			want: map[[2]string]float64{{ra, "other"}: 1},
		},
		{
			name: "case variant of an allowlisted reason buckets to other",
			objs: []client.Object{newCluster("p", "a", cond(ra, metav1.ConditionFalse, "applyfailed"))},
			want: map[[2]string]float64{{ra, "other"}: 1},
		},
		{
			name: "no conditions is not counted but the cluster is still in the totals",
			objs: []client.Object{newCluster("p", "a")},
		},
		{
			name: "mirrored health conditions are never counted",
			objs: []client.Object{newCluster("p", "a",
				cond("HostedClusterAvailable", metav1.ConditionFalse, "ApplyFailed"),
				cond("HostedClusterDegraded", metav1.ConditionTrue, "HostedClusterDegraded"))},
		},
		{
			name: "one cluster mismatched on all three types",
			objs: []client.Object{newCluster("p", "a",
				cond(ra, metav1.ConditionFalse, "Pending"),
				cond(vr, metav1.ConditionUnknown, "ReleaseVersionNotSet"),
				cond(cpud, metav1.ConditionTrue, "TargetNotAvailable"))},
			want: map[[2]string]float64{
				{ra, "Pending"}:              1,
				{vr, "ReleaseVersionNotSet"}: 1,
				{cpud, "TargetNotAvailable"}: 1,
			},
		},
		{
			name: "duplicate entries of one type count once",
			objs: []client.Object{newCluster("p", "a",
				cond(ra, metav1.ConditionFalse, "ApplyFailed"),
				cond(ra, metav1.ConditionFalse, "Pending"))},
			want: map[[2]string]float64{{ra, "ApplyFailed"}: 1},
		},
		{
			name: "same reason under different condition types is counted separately",
			objs: []client.Object{
				newCluster("p", "a", cond(vr, metav1.ConditionFalse, "VersionNotInChannelGroup")),
				newCluster("p", "b", cond(vr, metav1.ConditionFalse, "VersionNotInChannelGroup")),
				newCluster("q", "c", cond(cpud, metav1.ConditionTrue, "VersionNotInChannelGroup")),
			},
			want: map[[2]string]float64{
				{vr, "VersionNotInChannelGroup"}:   2,
				{cpud, "VersionNotInChannelGroup"}: 1,
			},
		},
		{
			name: "deleting cluster still counts",
			objs: []client.Object{newDeletingCluster("p", "a", cond(ra, metav1.ConditionFalse, "ApplyFailed"))},
			want: map[[2]string]float64{{ra, "ApplyFailed"}: 1},
		},
		{
			name: "any non-expected status counts",
			objs: []client.Object{newCluster("p", "a", cond(ra, "Degraded", "ApplyFailed"))},
			want: map[[2]string]float64{{ra, "ApplyFailed"}: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := prometheus.NewPedanticRegistry()
			NewClusterCollector(reg, newClusterReader(t, tt.objs...), newTestLogger(t))

			got := gatherPairs(t, reg, "gecko_clusters_conditions")
			require.Len(t, got, len(clusterPairs))
			var wantSum float64
			for _, p := range clusterPairs {
				assert.Equal(t, tt.want[p], got[p], "pair %v", p)
				wantSum += tt.want[p]
			}
			assert.Equal(t, wantSum, sum(got))

			states := gatherStates(t, reg, "gecko_clusters")
			var deleting float64
			for _, o := range tt.objs {
				if o.GetDeletionTimestamp() != nil {
					deleting++
				}
			}
			assert.Equal(t, float64(len(tt.objs))-deleting, states[stateActive])
			assert.Equal(t, deleting, states[stateDeleting])
		})
	}
}

func TestClusterCollectorLabelSet(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	c := NewClusterCollector(reg, newClusterReader(t), newTestLogger(t))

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
			case "gecko_clusters":
				assert.Equal(t, []string{"state"}, names)
			case "gecko_clusters_conditions":
				assert.Equal(t, []string{"condition", "reason"}, names)
			}
		}
	}
	assert.Equal(t, map[string]int{"gecko_clusters": 2, "gecko_clusters_conditions": 22}, series)

	got := make([][2]string, 0, len(clusterPairs))
	for p := range gatherPairs(t, reg, "gecko_clusters_conditions") {
		got = append(got, p)
	}
	assert.ElementsMatch(t, clusterPairs, got)
	assert.Equal(t, 24, testutil.CollectAndCount(c))
}

func TestClusterCollectorNoIdentifiersInLabels(t *testing.T) {
	const (
		name      = "acme-prod-cluster"
		namespace = "customer-project-1234"
		uid       = "0b0e8a52-5e0c-4a43-9d54-uid-secret"
		message   = "secret-message-text"
	)
	cluster := newCluster(namespace, name, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionFalse, Reason: name, Message: message,
	})
	cluster.UID = uid

	reg := prometheus.NewPedanticRegistry()
	NewClusterCollector(reg, newClusterReader(t, cluster), newTestLogger(t))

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
	assert.Equal(t, 1.0, gatherPairs(t, reg, "gecko_clusters_conditions")[[2]string{"ResourcesApplied", "other"}])
}

// expectedClusterExposition renders the full expected output of a Cluster
// collector: the totals and every pinned condition pair, zero unless named.
func expectedClusterExposition(active, deleting int, nonZero map[[2]string]float64) string {
	var b strings.Builder
	b.WriteString(clustersHelp)
	fmt.Fprintf(&b, "gecko_clusters{state=\"active\"} %d\n", active)
	fmt.Fprintf(&b, "gecko_clusters{state=\"deleting\"} %d\n", deleting)
	b.WriteString(clusterConditionsHelp)
	for _, p := range clusterPairs {
		fmt.Fprintf(&b, "gecko_clusters_conditions{condition=%q,reason=%q} %g\n", p[0], p[1], nonZero[p])
	}
	return b.String()
}

func TestClusterCollectorTracksCreateDelete(t *testing.T) {
	ctx := context.Background()
	reader := newClusterReader(t)
	reg := prometheus.NewPedanticRegistry()
	c := NewClusterCollector(reg, reader, newTestLogger(t))

	assertSeries := func(step string) {
		t.Helper()
		assert.Equal(t, 24, testutil.CollectAndCount(c), "series set must stay fixed: %s", step)
	}
	assertSeries("baseline")
	baseStates, basePairs := gatherStates(t, reg, "gecko_clusters"), gatherPairs(t, reg, "gecko_clusters_conditions")

	cluster := newCluster("proj-a", "tracked", cond("ResourcesApplied", metav1.ConditionFalse, "ApplyFailed"))
	cluster.Finalizers = []string{"test"}
	require.NoError(t, reader.Create(ctx, cluster))
	states, pairs := gatherStates(t, reg, "gecko_clusters"), gatherPairs(t, reg, "gecko_clusters_conditions")
	assert.Equal(t, baseStates[stateActive]+1, states[stateActive])
	assert.Equal(t, basePairs[[2]string{"ResourcesApplied", "ApplyFailed"}]+1, pairs[[2]string{"ResourcesApplied", "ApplyFailed"}])
	assertSeries("after create")

	require.NoError(t, reader.Delete(ctx, cluster))
	states, pairs = gatherStates(t, reg, "gecko_clusters"), gatherPairs(t, reg, "gecko_clusters_conditions")
	assert.Equal(t, baseStates[stateActive], states[stateActive])
	assert.Equal(t, baseStates[stateDeleting]+1, states[stateDeleting])
	assert.Equal(t, basePairs[[2]string{"ResourcesApplied", "ApplyFailed"}]+1, pairs[[2]string{"ResourcesApplied", "ApplyFailed"}], "a deleting cluster still counts until it leaves")
	assertSeries("after delete with finalizer held")

	var held privatev1.Cluster
	require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(cluster), &held))
	held.Finalizers = nil
	require.NoError(t, reader.Update(ctx, &held))
	assert.Equal(t, baseStates, gatherStates(t, reg, "gecko_clusters"))
	assert.Equal(t, basePairs, gatherPairs(t, reg, "gecko_clusters_conditions"))
	assertSeries("after finalizer removed")
}
