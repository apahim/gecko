package fleetmetrics

import (
	"context"
	"errors"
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
