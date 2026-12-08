package fleetmetrics

import (
	"context"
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

func newCluster(namespace, name string) *privatev1.Cluster {
	return &privatev1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

// newDeletingCluster returns a Cluster whose deletion is pending on a finalizer.
// The fake client refuses a deletionTimestamp without a finalizer.
func newDeletingCluster(namespace, name string) *privatev1.Cluster {
	c := newCluster(namespace, name)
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
