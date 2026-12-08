package hc_test

// Slug-allocation integration tests for the hc-controller: the
// HostedCluster manifests must not be created before spec.slug is
// allocated, and the DNS names must be built from the persisted slug.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/client/transport"
	"github.com/openshift-online/gecko/controllers/client/transport/mock"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcile_SlugNotComputedWaits(t *testing.T) {
	cluster := buildReadyCluster("cluster-noslug", "4.15.0")
	cluster.Spec.Slug = ""

	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)

	res, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Positive(t, res.RequeueAfter, "waiting on the slug must requeue")
	require.Empty(t, tr.ApplyCalls, "the HostedCluster must not be created before the slug is allocated")

	captured, ok := store.statusWriter.captured.(*privatev1.Cluster)
	require.True(t, ok, "the waiting condition is written through the status")
	cond := meta.FindStatusCondition(captured.Status.Conditions, "ResourcesApplied")
	require.NotNil(t, cond)
	require.Equal(t, "SlugNotComputed", cond.Reason)
	require.Equal(t, "Waiting for DNS slug allocation", cond.Message)
}

func TestReconcile_AppliesWithAllocatedSlug(t *testing.T) {
	clusterID := "cluster-slug"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Slug = "a1b2c3d4"

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	hcManifest := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	dns := hcManifest["spec"].(map[string]any)["dns"].(map[string]any)
	require.Equal(t, "in."+cluster.Spec.SafeName+"-a1b2c3d4.example.com", dns["baseDomain"])
}

func TestReconcile_BackfilledUserSlugKeepsLegacyDNS(t *testing.T) {
	clusterID := "cluster-legacy-slug"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Slug = "user"

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	hcManifest := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	dns := hcManifest["spec"].(map[string]any)["dns"].(map[string]any)
	require.Equal(t, "in."+cluster.Spec.SafeName+"-user.example.com", dns["baseDomain"],
		"a backfilled cluster keeps the DNS names it was created with")
}
