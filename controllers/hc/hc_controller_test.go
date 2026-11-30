package hc_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/client/transport"
	"github.com/openshift-online/gecko/controllers/client/transport/mock"
	"github.com/openshift-online/gecko/controllers/hc"
	"github.com/openshift-online/gecko/controllers/util/constants"
	"github.com/openshift-online/gecko/controllers/util/logger"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func testLogger(t *testing.T) logger.Logger {
	t.Helper()
	log, err := logger.NewLogger(logger.Config{
		Level:     "error",
		Format:    "text",
		Output:    "stderr",
		Component: "test",
	})
	require.NoError(t, err)
	return log
}

// mockStatusWriter captures Status().Update calls and can return a configured error.
type mockStatusWriter struct {
	called    bool
	updates   int
	updateErr error
	captured  client.Object
}

func (m *mockStatusWriter) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	m.called = true
	m.updates++
	m.captured = obj
	return m.updateErr
}
func (m *mockStatusWriter) Create(_ context.Context, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
	return nil
}
func (m *mockStatusWriter) Patch(_ context.Context, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	return nil
}
func (m *mockStatusWriter) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	return nil
}

// mockStoreClient is a minimal client.Client backed by a fixed Cluster.
type mockStoreClient struct {
	cluster      *privatev1.Cluster
	nodePools    []privatev1.NodePool
	version      *privatev1.Version
	template     *privatev1.WIFConfigTemplate
	getErr       error
	listErr      error
	deleteErr    error
	deleteErrs   map[string]error
	statusWriter *mockStatusWriter
	listCalled   bool
	listOptions  client.ListOptions
	updateCalled bool
	updateErr    error
	updated      client.Object
	deleted      []client.Object
}

func (m *mockStoreClient) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if m.getErr != nil {
		return m.getErr
	}
	switch o := obj.(type) {
	case *privatev1.Cluster:
		if m.cluster == nil {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "cluster"}, "")
		}
		*o = *m.cluster
		return nil
	case *privatev1.Version:
		if m.version == nil {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "versions"}, "")
		}
		*o = *m.version
		return nil
	case *privatev1.WIFConfigTemplate:
		// The boundary observes the pinned template directly; the default
		// catalog serves the verified pin so tests only override this for
		// revocation and staleness observations.
		if m.template == nil {
			if m.version == nil || m.version.Spec.WIFConfigTemplateReference == nil {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "wifconfigtemplates"}, "")
			}
			*o = *hcObservedTemplate(true)
			return nil
		}
		*o = *m.template
		return nil
	default:
		return fmt.Errorf("unexpected type %T", obj)
	}
}

func (m *mockStoreClient) Status() client.SubResourceWriter { return m.statusWriter }

func (m *mockStoreClient) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if m.listErr != nil {
		return m.listErr
	}
	m.listCalled = true
	m.listOptions = client.ListOptions{}
	m.listOptions.ApplyOptions(opts)
	nodePoolList, ok := list.(*privatev1.NodePoolList)
	if !ok {
		return fmt.Errorf("unexpected list type %T", list)
	}
	nodePoolList.Items = append([]privatev1.NodePool(nil), m.nodePools...)
	return nil
}
func (m *mockStoreClient) Create(_ context.Context, _ client.Object, _ ...client.CreateOption) error {
	return nil
}
func (m *mockStoreClient) Delete(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
	m.deleted = append(m.deleted, obj)
	if m.deleteErrs != nil {
		if err, ok := m.deleteErrs[obj.GetName()]; ok {
			return err
		}
	}
	return m.deleteErr
}
func (m *mockStoreClient) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	m.updateCalled = true
	m.updated = obj
	return m.updateErr
}
func (m *mockStoreClient) Patch(_ context.Context, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
	return nil
}
func (m *mockStoreClient) DeleteAllOf(_ context.Context, _ client.Object, _ ...client.DeleteAllOfOption) error {
	return nil
}
func (m *mockStoreClient) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
	return nil
}
func (m *mockStoreClient) SubResource(_ string) client.SubResourceClient { return nil }
func (m *mockStoreClient) Scheme() *runtime.Scheme                       { return nil }
func (m *mockStoreClient) RESTMapper() meta.RESTMapper                   { return nil }
func (m *mockStoreClient) GroupVersionKindFor(_ runtime.Object) (schema.GroupVersionKind, error) {
	return schema.GroupVersionKind{}, nil
}
func (m *mockStoreClient) IsObjectNamespaced(_ runtime.Object) (bool, error) { return false, nil }

// errTransport is a transport.Client that returns configurable errors.
type errTransport struct {
	applyErr         error
	applyResult      *transport.Status
	deleteErr        error
	deleteStatus     *transport.DeleteStatus
	deleteStatusErr  error
	cleanupDeleteErr error
}

func (e *errTransport) Apply(_ context.Context, _, _ string, _ [][]byte) (*transport.Status, error) {
	return e.applyResult, e.applyErr
}
func (e *errTransport) Observe(_ context.Context, _, _ string, _ []transport.ResourceRef) error {
	return nil
}
func (e *errTransport) ReleaseObserved(_ context.Context, _, _ string) error {
	return nil
}
func (e *errTransport) GetStatus(_ context.Context, _, _ string) (*transport.Status, error) {
	return nil, nil
}
func (e *errTransport) Delete(_ context.Context, _, _ string) error { return e.deleteErr }
func (e *errTransport) GetDeleteStatus(_ context.Context, _, _ string) (*transport.DeleteStatus, error) {
	if e.deleteStatusErr != nil {
		return nil, e.deleteStatusErr
	}
	if e.deleteStatus != nil {
		return e.deleteStatus, nil
	}
	// Return ApplyDesiresCount=1 to trigger Delete() call.
	return &transport.DeleteStatus{AllSuccessful: false, TotalCount: 0, PendingCount: 0, ApplyDesiresCount: 1}, nil
}
func (e *errTransport) CleanupDeleteDesires(_ context.Context, _, _ string) error {
	return e.cleanupDeleteErr
}

// clusterReq returns a reconcile.Request for the given cluster name.
func clusterReq(name string) reconcile.Request {
	return reconcile.Request{
		NamespacedName: client.ObjectKey{Namespace: "hyperfleet", Name: name},
	}
}

// mustClusterGroupKey returns the group key for a cluster, panicking on error.
func mustClusterGroupKey(namespace, clusterName string) string {
	key, err := transport.ClusterGroupKey(namespace, clusterName)
	if err != nil {
		panic(err)
	}
	return key
}

// conflictErr returns a Kubernetes conflict error.
func conflictErr() error {
	return apierrors.NewConflict(schema.GroupResource{Resource: "clusters"}, "test", fmt.Errorf("conflict"))
}

// buildReadyCluster creates a Cluster with placement and VR results set.
func buildReadyCluster(clusterID, version string) *privatev1.Cluster {
	c := &privatev1.Cluster{}
	c.SetName(clusterID)
	c.SetNamespace("hyperfleet")
	c.SetUID(types.UID("550e8400-e29b-41d4-a716-446655440000"))
	c.SetGeneration(2)
	c.SetFinalizers([]string{constants.FinalizerCluster})
	c.Spec = privatev1.ClusterSpec{
		SafeName: privatev1.DefaultSafeName(clusterID, c.UID),
		InfraID:  "infra-xyz",
		Release:  privatev1.ClusterReleaseSpec{Version: version},
		Platform: privatev1.ClusterPlatformSpec{
			Type: "GCP",
			GCP: &privatev1.GCPClusterPlatform{
				ProjectID: "my-project",
				Region:    "us-central1",
				Network:   "my-vpc",
				Subnet:    "my-subnet",
			},
		},
	}
	c.Status = privatev1.ClusterStatus{
		PlacementResult: &privatev1.PlacementResult{
			ManagementClusterName: "mc-cluster-1",
			BaseDomain:            "example.com",
		},
		VersionResolution: &privatev1.VersionResolutionResult{
			ReleaseImage:      "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
			ReleaseVersion:    version,
			CincinnatiChannel: "stable-4.15",
		},
	}
	return c
}

func clusterResourceKey(cluster *privatev1.Cluster, resource, name string) string {
	return fmt.Sprintf("hypershift.openshift.io/v1beta1/%s/clusters-%s/%s", resource, cluster.UID, name)
}

func hostedClusterResourceKey(cluster *privatev1.Cluster) string {
	return clusterResourceKey(cluster, "hostedclusters", cluster.Spec.SafeName)
}

// buildReconciler wires up an hc.Reconciler backed by the given store and transport.
// getErr is injected into the cluster Get call; statusErr is returned by Status().Update;
// updateErr is returned by Update (used for finalizer add/remove).
func buildReconciler(
	t *testing.T,
	cluster *privatev1.Cluster,
	getErr error,
	tr transport.Client,
	statusErr error,
	opts ...func(*mockStoreClient),
) (*hc.Reconciler, *mockStoreClient) {
	t.Helper()
	storeClient := &mockStoreClient{
		cluster:      cluster,
		getErr:       getErr,
		statusWriter: &mockStatusWriter{updateErr: statusErr},
	}
	for _, o := range opts {
		o(storeClient)
	}
	return hc.New(tr, testLogger(t), storeClient, nil, "", ""), storeClient
}

// ---------------------------------------------------------------------------
// Test cases – early exits
// ---------------------------------------------------------------------------

// TestReconcile_ClusterNotFound verifies that a 404 on Get returns an empty Result with no error.
func TestReconcile_ClusterNotFound(t *testing.T) {
	tr := mock.New()
	r, _ := buildReconciler(t, nil, nil, tr, nil) // nil cluster → NotFound

	result, err := r.Reconcile(context.Background(), clusterReq("cluster-missing"))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_ClusterGetError verifies that a non-404 error from Get is propagated.
func TestReconcile_ClusterGetError(t *testing.T) {
	tr := mock.New()
	r, _ := buildReconciler(t, nil, fmt.Errorf("etcd timeout"), tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq("cluster-abc"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "get cluster")
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_DependenciesNotReady_NoPlacement verifies requeue when placement is missing.
func TestReconcile_DependenciesNotReady_NoPlacement(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})
	cluster.Status.VersionResolution = &privatev1.VersionResolutionResult{
		ReleaseImage:   "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
		ReleaseVersion: "4.15.0",
	}
	// PlacementResult is nil.

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter, "should requeue while placement is not ready")
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_PlacementNotReady_StatusUpdateConflict verifies that a conflict error on the
// waiting-conditions Status.Update is silently swallowed.
func TestReconcile_PlacementNotReady_StatusUpdateConflict(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})
	// No conditions → setWaitingConditions adds them → returns true → Status.Update called.

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, conflictErr())

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.True(t, storeClient.statusWriter.called, "expected Status.Update to be called")
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_PlacementNotReady_StatusUpdateError verifies that a non-conflict error on
// Status.Update is propagated.
func TestReconcile_PlacementNotReady_StatusUpdateError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, fmt.Errorf("server error"))

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "update cluster status")
}

// TestReconcile_VRNil_SetsWaitingConditions verifies that a nil VersionResolution sets
// waiting conditions and returns an empty result.
func TestReconcile_VRNil_SetsWaitingConditions(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})
	cluster.Status.PlacementResult = &privatev1.PlacementResult{
		ManagementClusterName: "mc-cluster-1",
		BaseDomain:            "example.com",
	}
	// VersionResolution is nil.

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter, "should requeue while VR is not ready")
	require.True(t, storeClient.statusWriter.called)
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_VRNil_StatusUpdateConflict verifies that a conflict on Status.Update when
// VR is nil is silently swallowed.
func TestReconcile_VRNil_StatusUpdateConflict(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})
	cluster.Status.PlacementResult = &privatev1.PlacementResult{ManagementClusterName: "mc-1"}

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, conflictErr())

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.True(t, storeClient.statusWriter.called)
}

// TestReconcile_VRNil_StatusUpdateError verifies that a non-conflict error on Status.Update
// when VR is nil is propagated.
func TestReconcile_VRNil_StatusUpdateError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})
	cluster.Status.PlacementResult = &privatev1.PlacementResult{ManagementClusterName: "mc-1"}

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, fmt.Errorf("write error"))

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "update cluster status")
}

// TestReconcile_DependenciesNotReady_VRVersionMismatch verifies requeue when VR version
// doesn't match the spec version.
func TestReconcile_DependenciesNotReady_VRVersionMismatch(t *testing.T) {
	clusterID := "cluster-abc"
	// Cluster wants 4.15.0 but VR resolved 4.14.9.
	cluster := buildReadyCluster(clusterID, "4.14.9")
	cluster.Spec.Release = privatev1.ClusterReleaseSpec{Version: "4.15.0"}

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter, "should requeue while VR version mismatches")
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_VRVersionMismatch_StatusUpdateConflict verifies conflict is swallowed
// on the version-mismatch waiting condition update.
func TestReconcile_VRVersionMismatch_StatusUpdateConflict(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.14.9")
	cluster.Spec.Release = privatev1.ClusterReleaseSpec{Version: "4.15.0"}

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, conflictErr())

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.True(t, storeClient.statusWriter.called)
}

// TestReconcile_VRVersionMismatch_StatusUpdateError verifies that a non-conflict error
// on Status.Update when versions mismatch is propagated.
func TestReconcile_VRVersionMismatch_StatusUpdateError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.14.9")
	cluster.Spec.Release = privatev1.ClusterReleaseSpec{Version: "4.15.0"}

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, fmt.Errorf("write error"))

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "update cluster status")
}

// ---------------------------------------------------------------------------
// Test cases – manifest build and transport
// ---------------------------------------------------------------------------

// TestReconcile_ManifestBuildError verifies that a manifest.Build failure is propagated.
// A nil GCP spec leaves required fields empty, triggering validation inside Build.
func TestReconcile_ManifestBuildError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Platform.GCP = nil // gcpProjectID="" → Build fails validation

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "build manifests")
	require.Empty(t, tr.ApplyCalls)
}

// TestReconcile_TransportApplyError verifies that a transport Apply failure is propagated.
func TestReconcile_TransportApplyError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := &errTransport{applyErr: fmt.Errorf("transport unavailable")}
	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "apply resources")
}

// TestReconcile_MWStatusNil_RequeuesPending verifies that when Apply returns nil status
// (resources not yet processed), both conditions are set to False and the reconciler
// requeues with the pending interval.
func TestReconcile_MWStatusNil_RequeuesPending(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")

	// Apply returns nil status to simulate the resources not yet having a status.
	tr := &errTransport{}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.True(t, storeClient.statusWriter.called)
}

// ---------------------------------------------------------------------------
// Test cases – happy path and condition-driven requeue
// ---------------------------------------------------------------------------

// TestReconcile_HappyPath verifies the full reconcile path when all dependencies are ready
// and the resources have been applied successfully.
func TestReconcile_HappyPath(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {"availableCondition": "True", "degradedCondition": "False"},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 5*time.Minute, result.RequeueAfter)
	require.Len(t, tr.ApplyCalls, 1)
	require.Equal(t, mcName, tr.ApplyCalls[0].TargetCluster)
	require.Equal(t, groupKey, tr.ApplyCalls[0].GroupKey)
	require.True(t, storeClient.statusWriter.called, "expected Status().Update to be called")
}

// TestReconcile_EndpointAccessPropagated verifies that the EndpointAccess value from the
// cluster spec is passed through to the HostedCluster manifest.
func TestReconcile_EndpointAccessPropagated(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Platform.GCP.EndpointAccess = "PublicAndPrivate"

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	// The HostedCluster manifest is the 4th manifest (index 3).
	var obj map[string]any
	require.NoError(t, json.Unmarshal(tr.ApplyCalls[0].Manifests[3], &obj))
	spec := obj["spec"].(map[string]any)
	platform := spec["platform"].(map[string]any)
	gcp := platform["gcp"].(map[string]any)
	require.Equal(t, "PublicAndPrivate", gcp["endpointAccess"], "EndpointAccess from cluster spec should be propagated to the HostedCluster manifest")
}

// TestReconcile_UsesClusterUIDForHostedClusterIdentity verifies that the
// management-cluster namespace, cluster-id label, and HostedCluster spec.clusterID
// use the Gecko cluster UID while the HostedCluster object name uses spec.safeName.
func TestReconcile_UsesClusterUIDForHostedClusterIdentity(t *testing.T) {
	clusterID := "my-cluster-with-a-very-long-name"
	clusterUID := "550e8400-e29b-41d4-a716-446655440000"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.SetUID(types.UID(clusterUID))
	cluster.Spec.SafeName = privatev1.DefaultSafeName(cluster.Name, cluster.UID)

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	var obj map[string]any
	require.NoError(t, json.Unmarshal(tr.ApplyCalls[0].Manifests[3], &obj))
	metadata := obj["metadata"].(map[string]any)
	require.Equal(t, cluster.Spec.SafeName, metadata["name"])
	require.Equal(t, "my-cluster-with-a", metadata["name"])
	require.Equal(t, "clusters-"+clusterUID, metadata["namespace"])
	require.LessOrEqual(t, len(metadata["namespace"].(string)+"-"+metadata["name"].(string)), 63)

	labels := metadata["labels"].(map[string]any)
	require.Equal(t, clusterUID, labels["gcp.managed.openshift.io/cluster-id"])

	spec := obj["spec"].(map[string]any)
	require.Equal(t, clusterUID, spec["clusterID"])
}

// TestReconcile_HCFeedback_SetsHostedClusterResult verifies that HostedCluster
// version feedback and upgrade conditions are written to Cluster status, and that
// the HyperShift/CVO conditions land verbatim in the private ObservedConditions
// field rather than the public Status.Conditions list.
func TestReconcile_HCFeedback_SetsHostedClusterResult(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	availableUpdates, err := json.Marshal([]string{"4.15.1", "4.16.0"})
	require.NoError(t, err)
	versionConditions, err := json.Marshal([]metav1.Condition{
		{Type: "ClusterVersionUpgradeable", Status: metav1.ConditionTrue, Reason: "AsExpected"},
		{Type: "Degraded", Status: metav1.ConditionFalse, Reason: "AsExpected"},
	})
	require.NoError(t, err)

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {
				"availableCondition":   "True",
				"controlPlaneEndpoint": "api.my-cluster-user.example.com",
				"version":              "4.15.0",
				"desiredVersion":       "4.15.1",
				"availableVersions":    string(availableUpdates),
				"versionConditions":    string(versionConditions),
			},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 5*time.Minute, result.RequeueAfter)

	require.True(t, storeClient.statusWriter.called)
	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)
	require.NotNil(t, captured.Status.HostedClusterResult)
	require.Equal(t, "api.my-cluster-user.example.com", captured.Status.HostedClusterResult.APIEndpoint)
	require.Equal(t, "4.15.0", captured.Status.HostedClusterResult.Version)
	require.Equal(t, "4.15.1", captured.Status.HostedClusterResult.DesiredVersion)
	require.Equal(t, []string{"4.15.1", "4.16.0"}, captured.Status.HostedClusterResult.AvailableUpdates)

	observed := captured.Status.HostedClusterResult.ObservedConditions
	require.Len(t, observed, 2, "only the reported conditions are mirrored, nothing is synthesized")
	require.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(observed, "ClusterVersionUpgradeable").Status)
	require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(observed, "HostedClusterDegraded").Status)
	// Not reported by this feedback, and must not be synthesized as a placeholder.
	require.Nil(t, meta.FindStatusCondition(observed, "ClusterVersionProgressing"))

	// The raw HyperShift/CVO conditions must never appear on the public condition list.
	require.Nil(t, meta.FindStatusCondition(captured.Status.Conditions, "ClusterVersionUpgradeable"))
	require.Nil(t, meta.FindStatusCondition(captured.Status.Conditions, "HostedClusterDegraded"))
}

// TestReconcile_HCFeedback_MissingConditionsAreAbsent verifies that a
// previously-observed condition type not present in the latest feedback is simply
// absent from ObservedConditions afterward — never removed-but-remembered, never
// left at its old value. A consumer that needs that type and finds it absent must
// treat that itself as Unknown.
func TestReconcile_HCFeedback_MissingConditionsAreAbsent(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		Version: "4.15.0",
		ObservedConditions: []metav1.Condition{
			{Type: "ClusterVersionUpgradeable", Status: metav1.ConditionTrue, Reason: "AsExpected", LastTransitionTime: metav1.Now()},
		},
	}

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {
				"availableCondition": "True",
				"version":            "4.15.0",
				"versionConditions":  "[]",
			},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.True(t, storeClient.statusWriter.called)
	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)

	require.Empty(t, captured.Status.HostedClusterResult.ObservedConditions)
}

// TestReconcile_HCFeedback_MissingEntirely_PreservesVersionClearsConditions
// verifies that when the HostedCluster resource disappears from feedback entirely
// (e.g. a transient transport gap), the last observed Version/APIEndpoint stay
// sticky, while ObservedConditions is cleared rather than carried forward — stale
// health signals must never be trusted just because feedback stopped arriving.
func TestReconcile_HCFeedback_MissingEntirely_PreservesVersionClearsConditions(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		APIEndpoint: "api.my-cluster-user.example.com",
		Version:     "4.15.0",
		ObservedConditions: []metav1.Condition{
			{Type: "ClusterVersionUpgradeable", Status: metav1.ConditionTrue, Reason: "AsExpected", LastTransitionTime: metav1.Now()},
		},
	}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.True(t, storeClient.statusWriter.called)
	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)

	require.Equal(t, "api.my-cluster-user.example.com", captured.Status.HostedClusterResult.APIEndpoint)
	require.Equal(t, "4.15.0", captured.Status.HostedClusterResult.Version)
	require.Empty(t, captured.Status.HostedClusterResult.ObservedConditions)
}

// TestReconcile_HCFeedback_PresentButEmpty_PreservesStickyFields is a regression
// test for a resource-status entry that exists but is empty because the
// HostedCluster's live content has not synced yet (KubeContent nil) — a different
// condition from a Read status document never arriving at all (which mwStatus.Stale
// already covers). Map-key presence alone must not be treated as fresh feedback.
func TestReconcile_HCFeedback_PresentButEmpty_PreservesStickyFields(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		APIEndpoint:      "api.my-cluster-user.example.com",
		Version:          "4.15.0",
		DesiredVersion:   "4.15.0",
		AvailableUpdates: []string{"4.15.1"},
	}

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {}, // present, but empty — KubeContent has not synced yet
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.True(t, storeClient.statusWriter.called)
	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)

	require.Equal(t, "api.my-cluster-user.example.com", captured.Status.HostedClusterResult.APIEndpoint,
		"must not clear APIEndpoint just because this resource-status entry is empty")
	require.Equal(t, "4.15.0", captured.Status.HostedClusterResult.Version,
		"must not clear Version just because this resource-status entry is empty")
	require.Equal(t, []string{"4.15.1"}, captured.Status.HostedClusterResult.AvailableUpdates)
}

// TestReconcile_CreatedByAnnotationPropagated verifies that the created-by annotation
// from the cluster's metadata is passed through to the manifest input.
func TestReconcile_CreatedByAnnotationPropagated(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.SetAnnotations(map[string]string{
		constants.AnnotationCreatedBy: "user@example.com",
	})

	tr := mock.New()
	hcKey := hostedClusterResourceKey(cluster)
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		ResourceStatuses: map[string]map[string]string{
			hcKey: {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	// The RBAC job is the last manifest; find the Job manifest by kind.
	var jobFound bool
	for _, m := range tr.ApplyCalls[0].Manifests {
		var obj map[string]any
		require.NoError(t, json.Unmarshal(m, &obj))
		if obj["kind"] == "Job" {
			jobFound = true
			// The job's script should contain the created-by email.
			spec := obj["spec"].(map[string]any)
			template := spec["template"].(map[string]any)
			podSpec := template["spec"].(map[string]any)
			containers := podSpec["containers"].([]any)
			container := containers[0].(map[string]any)
			command := container["command"].([]any)
			script := command[len(command)-1].(string)
			require.Contains(t, script, "user@example.com", "RBAC job script should contain the created-by email")
			break
		}
	}
	require.True(t, jobFound, "expected a Job manifest in the apply call")
}

// TestReconcile_MWNoAppliedCondition_RequeuesPending verifies that when the resources
// status has no "Applied" condition, the reconciler requeues with the pending interval.
// This also exercises the mwCondition default return path.
func TestReconcile_MWNoAppliedCondition_RequeuesPending(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{} // no conditions at all

	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
}

// TestReconcile_MWNotApplied_RequeuesPending verifies that when the Applied condition is
// explicitly False, the reconciler requeues with the pending interval.
func TestReconcile_MWNotApplied_RequeuesPending(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionFalse, Reason: "ApplyFailed", LastTransitionTime: metav1.Now()},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
}

// TestReconcile_ResourcesApplied_NotYetAvailable_RequeuesPending verifies that when
// resources are applied but HostedClusterAvailable is False, the reconciler keeps
// polling at the pending interval instead of switching to the stable 5m interval.
func TestReconcile_ResourcesApplied_NotYetAvailable_RequeuesPending(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", LastTransitionTime: metav1.Now()},
		},
		// No HC feedback → HostedClusterAvailable stays False
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter, "should requeue at pending interval while HostedClusterAvailable is False")
	require.True(t, storeClient.statusWriter.called)

	// Verify the conditions were set correctly
	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)
	ra := meta.FindStatusCondition(captured.Status.Conditions, "ResourcesApplied")
	require.NotNil(t, ra)
	require.Equal(t, metav1.ConditionTrue, ra.Status)
	hca := meta.FindStatusCondition(captured.Status.Conditions, "HostedClusterAvailable")
	require.NotNil(t, hca)
	require.Equal(t, metav1.ConditionFalse, hca.Status)
}

// TestReconcile_ApplyConditions_Idempotent verifies that when the cluster's conditions
// already match the current applied status, applyStatusConditions returns false and
// Status.Update is not called.
func TestReconcile_ApplyConditions_Idempotent(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	// Pre-populate conditions to exactly match what applyStatusConditions would set,
	// including ObservedGeneration (cluster.Generation = 2).
	cluster.Status.Conditions = []metav1.Condition{
		{Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully", Message: "", ObservedGeneration: 2},
		{Type: "HostedClusterAvailable", Status: metav1.ConditionFalse, Reason: "HostedClusterNotAvailable", Message: "", ObservedGeneration: 2},
		{Type: "ApiCertificateReady", Status: metav1.ConditionFalse, Reason: "CertificateNotReady", Message: "", ObservedGeneration: 2},
	}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"},
		},
		// No ResourceStatuses → no HC feedback → availableStatus stays "False"
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	// The first reconcile records the informational IAM gate condition even
	// with enforcement disabled. The mock status writer does not persist, so
	// graft the recorded conditions into the store to simulate the write.
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.True(t, storeClient.statusWriter.called, "the informational IAM gate condition is recorded even with enforcement disabled")
	storeClient.cluster.Status.Conditions = storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions
	storeClient.statusWriter.called = false
	storeClient.statusWriter.captured = nil

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter) // HostedClusterAvailable=False → requeuePending
	require.False(t, storeClient.statusWriter.called, "Status.Update should not be called when conditions are unchanged")
}

// TestReconcile_StatusUpdateConflict_ReturnsNoError verifies that a conflict error on
// Status.Update after applyStatusConditions is silently swallowed.
func TestReconcile_StatusUpdateConflict_ReturnsNoError(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	// No prior conditions → applyStatusConditions will add them → returns true → Update called.

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, conflictErr())

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter) // conflict → returns immediately
	require.True(t, storeClient.statusWriter.called)
}

// TestReconcile_WithServiceAccountsRef verifies that WIF service account emails are
// extracted from ServiceAccountsRef and passed through to the manifest build.
func TestReconcile_WithServiceAccountsRef(t *testing.T) {
	clusterID := "cluster-wif"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Platform.GCP.WorkloadIdentity = privatev1.WorkloadIdentitySpec{
		ProjectNumber: "123456789",
		PoolID:        "my-pool",
		ProviderID:    "my-provider",
		ServiceAccountsRef: &privatev1.ServiceAccountsRef{
			NodePoolEmail:        "nodepool@project.iam.gserviceaccount.com",
			ControlPlaneEmail:    "cp@project.iam.gserviceaccount.com",
			CloudControllerEmail: "cc@project.iam.gserviceaccount.com",
			StorageEmail:         "storage@project.iam.gserviceaccount.com",
			ImageRegistryEmail:   "registry@project.iam.gserviceaccount.com",
			NetworkEmail:         "network@project.iam.gserviceaccount.com",
		},
	}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter) // ResourcesApplied=True but HostedClusterAvailable=False → requeuePending
	require.Len(t, tr.ApplyCalls, 1)
	require.True(t, storeClient.statusWriter.called)
}

// TestReconcile_StatusUpdateError_ReturnsError verifies that a non-conflict error on
// Status.Update after applyStatusConditions is propagated.
func TestReconcile_StatusUpdateError_ReturnsError(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, fmt.Errorf("server error"))

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "update cluster status")
	require.True(t, storeClient.statusWriter.called)
}

// TestReconcile_StaleStatus_RequeuesPending verifies that when the transport
// reports stale status, the reconciler requeues with the pending interval even
// though resources are applied, and does not write stale conditions.
func TestReconcile_StaleStatus_RequeuesPending(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := buildReadyCluster(clusterID, "4.15.0")

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{
			{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"},
		},
		Stale: true,
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)

	// Verify that stale status was not written to the cluster conditions.
	require.Nil(t, storeClient.statusWriter.captured, "status should not be updated when status is stale")
}

// ---------------------------------------------------------------------------
// Test cases – finalizer management
// ---------------------------------------------------------------------------

// TestReconcile_AddsFinalizer verifies that a cluster without the finalizer gets it added
// and the reconciler returns immediately to re-reconcile.
func TestReconcile_AddsFinalizer(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.SetFinalizers(nil) // no finalizer yet

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.True(t, storeClient.updateCalled, "expected Update to be called to add finalizer")
	require.Empty(t, tr.ApplyCalls, "should not Apply before finalizer is persisted")

	updated := storeClient.updated.(*privatev1.Cluster)
	require.Contains(t, updated.Finalizers, constants.FinalizerCluster)
}

// TestReconcile_AddFinalizer_UpdateError verifies that an Update error when adding the
// finalizer is propagated.
func TestReconcile_AddFinalizer_UpdateError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.SetFinalizers(nil) // no finalizer yet

	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.updateErr = fmt.Errorf("etcd write error")
	})

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "add finalizer")
}

// ---------------------------------------------------------------------------
// Test cases – deletion
// ---------------------------------------------------------------------------

// TestReconcile_Deletion_HappyPath verifies the async deletion flow:
// 1. First reconcile: calls transport.Delete, requeues
// 2. Second reconcile: polls GetDeleteStatus (returns AllSuccessful=true), cleans up, removes finalizer
func TestReconcile_Deletion_HappyPath(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	// Simulate ApplyDesires exist (deletion not started).
	key := mcName + "/" + groupKey
	tr.DeleteStatusOverrides[key] = &transport.DeleteStatus{
		AllSuccessful:     false,
		TotalCount:        0,
		PendingCount:      0,
		ApplyDesiresCount: 5,
	}

	// First reconcile: initiate deletion.
	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter, "should requeue after initiating delete")
	require.Len(t, tr.DeleteCalls, 1)
	require.Equal(t, mcName, tr.DeleteCalls[0].TargetCluster)
	require.Equal(t, groupKey, tr.DeleteCalls[0].GroupKey)
	require.False(t, storeClient.updateCalled, "finalizer not removed yet")

	// Simulate kube-applier-gcp completing deletion.
	tr.DeleteStatusOverrides[key] = &transport.DeleteStatus{AllSuccessful: true, TotalCount: 5, PendingCount: 0, ApplyDesiresCount: 0}

	// Second reconcile: check status, cleanup, remove finalizer.
	storeClient.updateCalled = false // reset
	result, err = r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Len(t, tr.CleanupDeleteDesiresCalls, 1, "should cleanup DeleteDesires")
	require.Equal(t, mcName, tr.CleanupDeleteDesiresCalls[0].TargetCluster)
	require.Equal(t, groupKey, tr.CleanupDeleteDesiresCalls[0].GroupKey)

	require.True(t, storeClient.updateCalled, "expected Update to remove finalizer")
	updated := storeClient.updated.(*privatev1.Cluster)
	require.NotContains(t, updated.Finalizers, constants.FinalizerCluster)
}

func TestReconcile_Deletion_Pending(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful: false,
		TotalCount:    5,
		PendingCount:  2,
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Empty(t, tr.DeleteCalls)
	require.Empty(t, tr.CleanupDeleteDesiresCalls)
	require.False(t, storeClient.updateCalled)
}

// TestReconcile_Deletion_RecordsProgressOnDeleteInitiation verifies that the
// reconcile which initiates transport deletion records a DeletionProgressing
// condition with the DeletingResources reason.
func TestReconcile_Deletion_RecordsProgressOnDeleteInitiation(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful:     false,
		TotalCount:        0,
		PendingCount:      0,
		ApplyDesiresCount: 12,
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Len(t, tr.DeleteCalls, 1)

	require.True(t, storeClient.statusWriter.called, "deletion progress condition should be recorded")
	cond := meta.FindStatusCondition(
		storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DeletionProgressing")
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "DeletingResources", cond.Reason)
	require.Equal(t, "Deletion of 12 resources initiated", cond.Message)
}

// TestReconcile_Deletion_RecordsPendingProgress verifies that the deletion
// wait records pending resource references in the condition message.
func TestReconcile_Deletion_RecordsPendingProgress(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful:    false,
		TotalCount:       5,
		PendingCount:     2,
		PendingResources: []string{"g/v1/rs/ns/a", "g/v1/rs/ns/b"},
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)

	cond := meta.FindStatusCondition(
		storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DeletionProgressing")
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "DeletionInProgress", cond.Reason)
	require.Equal(t, "2 of 5 resources still being deleted: g/v1/rs/ns/a, g/v1/rs/ns/b", cond.Message)
}

// TestReconcile_Deletion_RecordsBlockedProgress verifies that explicit
// kube-applier-gcp failures switch the condition to DeletionBlocked.
func TestReconcile_Deletion_RecordsBlockedProgress(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful:    false,
		TotalCount:       2,
		PendingCount:     1,
		PendingResources: []string{"g/v1/rs/ns/stuck"},
		FailedCount:      1,
		Failures:         []transport.DeleteFailure{{Resource: "g/v1/rs/ns/stuck", Reason: "KubeAPIError", Message: "boom"}},
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)

	cond := meta.FindStatusCondition(
		storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DeletionProgressing")
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "DeletionBlocked", cond.Reason)
	require.Equal(t, "1 of 2 resources still being deleted: g/v1/rs/ns/stuck; "+
		"deletion failed for 1 resources: g/v1/rs/ns/stuck (KubeAPIError: boom)", cond.Message)
}

// TestReconcile_Deletion_RecordsPendingWithNodePoolWait verifies that the
// resource deletion wait composes the remaining child nodepools into the
// condition message.
func TestReconcile_Deletion_RecordsPendingWithNodePoolWait(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful:    false,
		TotalCount:       5,
		PendingCount:     2,
		PendingResources: []string{"g/v1/rs/ns/a", "g/v1/rs/ns/b"},
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.nodePools = []privatev1.NodePool{
			{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: cluster.Namespace}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
			{ObjectMeta: metav1.ObjectMeta{Name: "infra", Namespace: cluster.Namespace, DeletionTimestamp: &now}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
		}
	})

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)

	cond := meta.FindStatusCondition(
		storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DeletionProgressing")
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "DeletionInProgress", cond.Reason)
	require.Equal(t, "2 of 5 resources still being deleted: g/v1/rs/ns/a, g/v1/rs/ns/b; "+
		"waiting for 2 nodepools to be deleted", cond.Message)
}

// TestReconcile_Deletion_RecordsNodePoolWait verifies that the wait for child
// nodepools (after cluster resources are gone) records its own message.
func TestReconcile_Deletion_RecordsNodePoolWait(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey(cluster.Namespace, cluster.Name)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful: true,
		TotalCount:    5,
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.nodePools = []privatev1.NodePool{
			{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: cluster.Namespace, DeletionTimestamp: &now}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
		}
	})

	result, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)

	cond := meta.FindStatusCondition(
		storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DeletionProgressing")
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "DeletionInProgress", cond.Reason)
	require.Equal(t, "Waiting for 1 nodepools to be deleted", cond.Message)
}

// TestReconcile_Deletion_ProgressIsIdempotent verifies that a reconcile which
// observes unchanged deletion progress does not write the status again.
func TestReconcile_Deletion_ProgressIsIdempotent(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful:    false,
		TotalCount:       5,
		PendingCount:     2,
		PendingResources: []string{"g/v1/rs/ns/a", "g/v1/rs/ns/b"},
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 1, storeClient.statusWriter.updates)

	// Simulate the status write having been persisted.
	cluster.Status.Conditions = storeClient.statusWriter.captured.(*privatev1.Cluster).Status.Conditions
	storeClient.statusWriter.updates = 0

	_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Zero(t, storeClient.statusWriter.updates, "unchanged deletion progress must not rewrite the status")
}

func TestReconcile_Deletion_NodePoolsBlockFinalizerRemoval(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey(cluster.Namespace, cluster.Name)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful: true,
		TotalCount:    5,
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.nodePools = []privatev1.NodePool{
			{ObjectMeta: metav1.ObjectMeta{Name: "matching", Namespace: cluster.Namespace}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
			{ObjectMeta: metav1.ObjectMeta{Name: "already-deleting", Namespace: cluster.Namespace, DeletionTimestamp: &now}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
		}
	})

	result, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.True(t, storeClient.listCalled)
	require.Equal(t, cluster.Namespace, storeClient.listOptions.Namespace)
	require.Equal(t, hc.NodePoolClusterIDField+"="+cluster.Name, storeClient.listOptions.FieldSelector.String())
	require.Len(t, storeClient.deleted, 1)
	require.Equal(t, "matching", storeClient.deleted[0].GetName())
	require.Len(t, tr.CleanupDeleteDesiresCalls, 1, "cluster cleanup should progress with NodePool deletion")
	require.False(t, storeClient.updateCalled, "Cluster finalizer must remain while NodePools exist")
}

func TestReconcile_Deletion_NodePoolListError(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	r, storeClient := buildReconciler(t, cluster, nil, mock.New(), nil, func(m *mockStoreClient) {
		m.listErr = fmt.Errorf("api unavailable")
	})

	_, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.ErrorContains(t, err, "list nodepools")
	require.False(t, storeClient.updateCalled)
}

func TestReconcile_Deletion_NodePoolDeleteError(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.nodePools = []privatev1.NodePool{
			{ObjectMeta: metav1.ObjectMeta{Name: "failing", Namespace: cluster.Namespace}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
			{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: cluster.Namespace}, Spec: privatev1.NodePoolSpec{ClusterID: cluster.Name}},
		}
		m.deleteErrs = map[string]error{"failing": fmt.Errorf("api unavailable")}
	})

	_, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.ErrorContains(t, err, "delete nodepool")
	require.Len(t, storeClient.deleted, 2, "all NodePools should receive a deletion request")
	require.Equal(t, "workers", storeClient.deleted[1].GetName())
	require.Empty(t, tr.DeleteCalls, "Cluster cleanup must not start after a NodePool delete failure")
	require.False(t, storeClient.updateCalled)
}

func TestReconcile_Deletion_NodePoolAlreadyDeleted(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	groupKey := mustClusterGroupKey(cluster.Namespace, cluster.Name)
	tr.DeleteStatusOverrides["mc-cluster-1/"+groupKey] = &transport.DeleteStatus{
		AllSuccessful:     false,
		ApplyDesiresCount: 1,
	}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.nodePools = []privatev1.NodePool{{
			ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: cluster.Namespace},
			Spec:       privatev1.NodePoolSpec{ClusterID: cluster.Name},
		}}
		m.deleteErrs = map[string]error{
			"workers": apierrors.NewNotFound(schema.GroupResource{Resource: "nodepools"}, "workers"),
		}
	})

	result, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Len(t, storeClient.deleted, 1)
	require.Len(t, tr.DeleteCalls, 1, "Cluster cleanup should continue after a NodePool is already gone")
	require.False(t, storeClient.updateCalled)
}

func TestReconcile_Deletion_GetStatusError(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	r, storeClient := buildReconciler(t, cluster, nil, &errTransport{
		deleteStatusErr: fmt.Errorf("firestore unavailable"),
	}, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.Error(t, err)
	require.Contains(t, err.Error(), "get delete status")
	require.False(t, storeClient.updateCalled)
}

func TestReconcile_Deletion_CleanupError(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	r, storeClient := buildReconciler(t, cluster, nil, &errTransport{
		deleteStatus:     &transport.DeleteStatus{AllSuccessful: true, TotalCount: 5},
		cleanupDeleteErr: fmt.Errorf("firestore unavailable"),
	}, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(cluster.Name))
	require.Error(t, err)
	require.Contains(t, err.Error(), "cleanup delete desires")
	require.False(t, storeClient.updateCalled)
}

// TestReconcile_Deletion_NoPlacement verifies that when the cluster has no placement
// (no resources on any MC), transport.Delete is NOT called but the finalizer is still removed.
func TestReconcile_Deletion_NoPlacement(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := &privatev1.Cluster{}
	cluster.SetName(clusterID)
	cluster.SetNamespace("hyperfleet")
	cluster.SetFinalizers([]string{constants.FinalizerCluster})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)
	// No PlacementResult.

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)

	require.Empty(t, tr.DeleteCalls, "should not call Delete without placement")
	require.True(t, storeClient.updateCalled, "expected Update to remove finalizer")
	updated := storeClient.updated.(*privatev1.Cluster)
	require.NotContains(t, updated.Finalizers, constants.FinalizerCluster)
}

// TestReconcile_Deletion_TransportError verifies that a transport.Delete error is
// propagated and the finalizer is NOT removed (controller will retry).
func TestReconcile_Deletion_TransportError(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := &errTransport{deleteErr: fmt.Errorf("firestore unavailable")}
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "delete resources")
	require.False(t, storeClient.updateCalled, "finalizer should not be removed on error")
}

// TestReconcile_Deletion_NoFinalizer verifies that when the cluster has a DeletionTimestamp
// but no finalizer, the reconciler returns immediately (nothing to do).
func TestReconcile_Deletion_NoFinalizer(t *testing.T) {
	clusterID := "cluster-abc"
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.SetFinalizers(nil)
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.Empty(t, tr.DeleteCalls)
	require.False(t, storeClient.updateCalled)
}

// TestReconcile_Deletion_RemoveFinalizerError verifies that an error removing the
// finalizer after successful deletion/cleanup is propagated.
func TestReconcile_Deletion_RemoveFinalizerError(t *testing.T) {
	clusterID := "cluster-abc"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Status.Conditions = append(cluster.Status.Conditions, metav1.Condition{
		Type: "ResourcesApplied", Status: metav1.ConditionTrue, Reason: "Applied",
	})
	now := metav1.Now()
	cluster.SetDeletionTimestamp(&now)

	tr := mock.New()
	r, storeClient := buildReconciler(t, cluster, nil, tr, nil, func(m *mockStoreClient) {
		m.updateErr = fmt.Errorf("etcd write error")
	})

	// Simulate ApplyDesires exist (deletion not started).
	key := mcName + "/" + groupKey
	tr.DeleteStatusOverrides[key] = &transport.DeleteStatus{
		AllSuccessful:     false,
		TotalCount:        0,
		PendingCount:      0,
		ApplyDesiresCount: 3,
	}

	// First reconcile: initiate deletion, requeues.
	result, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Len(t, tr.DeleteCalls, 1)

	// Simulate completion.
	tr.DeleteStatusOverrides[key] = &transport.DeleteStatus{AllSuccessful: true, TotalCount: 3, PendingCount: 0, ApplyDesiresCount: 0}

	// Second reconcile: cleanup succeeds, but finalizer removal fails.
	_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
	require.Error(t, err)
	require.Contains(t, err.Error(), "remove finalizer")
	require.Len(t, tr.CleanupDeleteDesiresCalls, 1, "cleanup should have been called before finalizer removal failed")
	require.True(t, storeClient.updateCalled)
}

func TestReconcile_PendingUpgradeContinuesObservedRelease(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.22.19")
	cluster.Spec.Release.Version = "4.23.9"
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "4.22.19", DesiredVersion: "4.22.19"}
	tr := mock.New()
	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1, "pending intent must not stop existing release maintenance")
	for _, manifest := range tr.ApplyCalls[0].Manifests {
		require.NotContains(t, string(manifest), "4.23.9", "unapproved target must not reach any applied manifest")
	}
}

func TestReconcile_ApprovedUpgradePersistsDispatchBoundaryBeforeApply(t *testing.T) {
	for _, statusErr := range []error{nil, fmt.Errorf("status unavailable"), conflictErr()} {
		name := "successful write"
		if statusErr != nil {
			name = statusErr.Error()
		}
		t.Run(name, func(t *testing.T) {
			cluster := buildReadyCluster("cluster-abc", "4.23.9")
			cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "4.22.19", DesiredVersion: "4.22.19"}
			cluster.Status.ControlPlaneUpgrade = &privatev1.ControlPlaneUpgradeResult{TargetVersion: "4.23.9"}
			meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{Type: privatev1.ControlPlaneUpgradeAccepted, Status: metav1.ConditionTrue})
			tr := mock.New()
			r, store := buildReconciler(t, cluster, nil, tr, statusErr)
			_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
			if statusErr != nil && !apierrors.IsConflict(statusErr) {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, tr.ApplyCalls, "dispatch must wait for a successful, durable boundary write")
			require.Equal(t, metav1.ConditionUnknown, meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, privatev1.ControlPlaneUpgradeSubmitted).Status)
		})
	}
}

func TestReconcile_AutomaticPreparationDoesNotDispatchTarget(t *testing.T) {
	cluster := buildReadyCluster("cluster-abc", "4.23.8")
	cluster.Spec.Release.Version = "4.23.9"
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "4.23.8", DesiredVersion: "4.23.8"}
	cluster.Status.ControlPlaneUpgrade = &privatev1.ControlPlaneUpgradeResult{TargetVersion: "4.23.9", TargetSource: "automatic"}
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{Type: privatev1.ControlPlaneUpgradeAccepted, Status: metav1.ConditionTrue, Reason: privatev1.ControlPlaneUpgradePreparingReason, ObservedGeneration: cluster.Generation})
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1, "continue maintaining the observed release during preparation")
	for _, manifest := range tr.ApplyCalls[0].Manifests {
		require.NotContains(t, string(manifest), "4.23.9")
	}
	require.Nil(t, meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, privatev1.ControlPlaneUpgradeSubmitted), "maintaining the old release must not mark the new target as dispatched")
}

func findManifest(t *testing.T, manifests [][]byte, kind, name string) map[string]any {
	t.Helper()
	for _, m := range manifests {
		var obj map[string]any
		require.NoError(t, json.Unmarshal(m, &obj))
		if obj["kind"] != kind {
			continue
		}
		objMeta, _ := obj["metadata"].(map[string]any)
		if objMeta["name"] == name {
			return obj
		}
	}
	t.Fatalf("no %s manifest named %q", kind, name)
	return nil
}

func clusterWithIngressEmail(clusterID, email string) *privatev1.Cluster {
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef = &privatev1.ServiceAccountsRef{
		IngressEmail: &email,
	}
	return cluster
}

func TestReconcile_IngressCertificateStaged(t *testing.T) {
	clusterID := "cluster-ingress"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		ObservedConditions: []metav1.Condition{{
			Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess",
		}},
	}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)
	require.Len(t, tr.ApplyCalls[0].Manifests, 6, "the ingress Certificate is added once the ACME CNAME exists")

	hc := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	require.NotContains(t, hc["spec"].(map[string]any), "operatorConfiguration")
	findManifest(t, tr.ApplyCalls[0].Manifests, "Certificate", "ingress-default-cert")
}

func TestReconcile_DefaultIngressCertificateStagedAfterReady(t *testing.T) {
	clusterID := "cluster-ingress"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		ObservedConditions: []metav1.Condition{{
			Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess",
		}},
	}
	cluster.Status.Conditions = []metav1.Condition{{
		Type: "IngressCertificateReady", Status: metav1.ConditionTrue, Reason: "CertificateReady",
	}}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	hc := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	operatorConfig, ok := hc["spec"].(map[string]any)["operatorConfiguration"].(map[string]any)
	require.True(t, ok, "the HostedCluster must reference the ready ingress certificate")
	ingressOperator := operatorConfig["ingressOperator"].(map[string]any)
	require.Equal(t, "ingress-default-cert",
		ingressOperator["defaultCertificate"].(map[string]any)["name"])
}

// TestReconcile_DefaultIngressCertificateSurvivesEmptyCertRead verifies that
// the defaultCertificate reference, once rendered, is not withdrawn when the
// Certificate status read comes back present-but-empty before HyperShift has
// first reported IngressDefaultCertificateSynced. The applied marker is owned
// by Gecko, not derived from HyperShift feedback.
func TestReconcile_DefaultIngressCertificateSurvivesEmptyCertRead(t *testing.T) {
	clusterID := "cluster-ingress-empty-read"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := clusterWithIngressEmail(clusterID, "ingress-op@my-project.iam.gserviceaccount.com")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		ObservedConditions: []metav1.Condition{{
			Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess",
		}},
	}
	// The certificate was Ready at the end of the previous reconcile...
	cluster.Status.Conditions = []metav1.Condition{{
		Type: "IngressCertificateReady", Status: metav1.ConditionTrue, Reason: "CertificateReady",
	}}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
			// ...but this reconcile reads it back present-but-empty
			// (KubeContent has not synced).
			"cert-manager.io/v1/certificates/clusters-" + clusterID + "/ingress-default-cert": {},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	// Reconcile 1: renders the reference and records the local marker even
	// though the fresh certificate read is empty and HyperShift has not yet
	// reported IngressDefaultCertificateSynced.
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)
	hc := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	require.Contains(t, hc["spec"].(map[string]any), "operatorConfiguration",
		"the ready certificate must be referenced")

	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)
	require.Equal(t, metav1.ConditionFalse,
		meta.FindStatusCondition(captured.Status.Conditions, "IngressCertificateReady").Status,
		"the empty certificate read must be reflected")
	applied := meta.FindStatusCondition(captured.Status.Conditions, "IngressDefaultCertificateApplied")
	require.NotNil(t, applied, "rendering the reference must set the Gecko-owned marker")
	require.Equal(t, metav1.ConditionTrue, applied.Status)
	require.Nil(t, meta.FindStatusCondition(captured.Status.Conditions, "IngressDefaultCertificateReady"),
		"HyperShift has not reported the sync yet")

	// Reconcile 2: same empty read, still no HyperShift report — the reference
	// must survive.
	storeClient.cluster = captured.DeepCopy()
	_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 2)
	hc = findManifest(t, tr.ApplyCalls[1].Manifests, "HostedCluster", cluster.Spec.SafeName)
	require.Contains(t, hc["spec"].(map[string]any), "operatorConfiguration",
		"the reference must survive a transient empty certificate read before the first HyperShift report")
}

// TestReconcile_IngressConditionsResetWhenObservationMissing verifies that
// ingress conditions derived from HyperShift observations are marked Unknown
// when fresh feedback no longer contains the observation, and that a
// present-but-empty feedback read (no fresh data) leaves them untouched.
func TestReconcile_IngressConditionsResetWhenObservationMissing(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hcFeedback map[string]string
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "fresh feedback without the observation resets to Unknown",
			hcFeedback: map[string]string{"availableCondition": "True"},
			wantStatus: metav1.ConditionUnknown,
			wantReason: "ObservationNotReported",
		},
		{
			name:       "empty feedback read preserves the last value",
			hcFeedback: map[string]string{},
			wantStatus: metav1.ConditionTrue,
			wantReason: "AsExpected",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := "cluster-ingress-reset"
			mcName := "mc-cluster-1"
			groupKey := mustClusterGroupKey("hyperfleet", clusterID)

			cluster := clusterWithIngressEmail(clusterID, "ingress-reset@my-project.iam.gserviceaccount.com")
			// HyperShift previously reported both observations.
			cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
				ObservedConditions: []metav1.Condition{
					{Type: "IngressCredentialsFound", Status: metav1.ConditionTrue, Reason: "AsExpected"},
					{Type: "IngressDefaultCertificateSynced", Status: metav1.ConditionTrue, Reason: "AsExpected"},
				},
			}
			cluster.Status.Conditions = []metav1.Condition{
				{Type: "IngressCredentialsReady", Status: metav1.ConditionTrue, Reason: "AsExpected"},
				{Type: "IngressDefaultCertificateReady", Status: metav1.ConditionTrue, Reason: "AsExpected"},
			}

			tr := mock.New()
			tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
				Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
				ResourceStatuses: map[string]map[string]string{
					hostedClusterResourceKey(cluster): tc.hcFeedback,
				},
			}

			r, storeClient := buildReconciler(t, cluster, nil, tr, nil)
			_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
			require.NoError(t, err)
			require.True(t, storeClient.statusWriter.called)

			updated := storeClient.statusWriter.captured.(*privatev1.Cluster)
			for _, conditionType := range []string{"IngressCredentialsReady", "IngressDefaultCertificateReady"} {
				condition := meta.FindStatusCondition(updated.Status.Conditions, conditionType)
				require.NotNil(t, condition)
				require.Equal(t, tc.wantStatus, condition.Status, conditionType)
				require.Equal(t, tc.wantReason, condition.Reason, conditionType)
			}
		})
	}
}

func TestReconcile_IngressConditionsGateAvailability(t *testing.T) {
	for _, tc := range []struct {
		name          string
		conditionType string
		conditionName string
		reason        string
	}{
		{
			name:          "ingress credentials missing",
			conditionType: "IngressCredentialsFound",
			conditionName: "IngressCredentialsReady",
			reason:        "IngressServiceAccountNotFound",
		},
		{
			name:          "default certificate missing",
			conditionType: "IngressDefaultCertificateSynced",
			conditionName: "IngressDefaultCertificateReady",
			reason:        "SecretNotFound",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := "cluster-ingress"
			mcName := "mc-cluster-1"
			groupKey := mustClusterGroupKey("hyperfleet", clusterID)

			cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
			conditions, err := json.Marshal([]metav1.Condition{{
				Type: tc.conditionType, Status: metav1.ConditionFalse,
				Reason: tc.reason, Message: "ingress is not ready",
			}})
			require.NoError(t, err)

			tr := mock.New()
			tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
				Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
				ResourceStatuses: map[string]map[string]string{
					hostedClusterResourceKey(cluster): {
						"availableCondition": "True",
						"versionConditions":  string(conditions),
					},
				},
			}

			r, store := buildReconciler(t, cluster, nil, tr, nil)
			_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
			require.NoError(t, err)
			require.True(t, store.statusWriter.called)

			updated := store.statusWriter.captured.(*privatev1.Cluster)
			available := meta.FindStatusCondition(updated.Status.Conditions, "HostedClusterAvailable")
			require.NotNil(t, available)
			require.Equal(t, metav1.ConditionFalse, available.Status)
			require.Equal(t, tc.reason, available.Reason)

			condition := meta.FindStatusCondition(updated.Status.Conditions, tc.conditionName)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, tc.reason, condition.Reason)
		})
	}
}

// ---------------------------------------------------------------------------
// IAM dispatch protocol
// ---------------------------------------------------------------------------

// hcTestTemplateSpec is the live catalog contract the pinned references in
// these tests observe; its executable digest is derived, never invented, so
// the boundary's direct template observation can verify the pin.
var hcTestTemplateSpec = privatev1.WIFConfigTemplateSpec{SchemaVersion: 1}

var hcTestPin = privatev1.WIFConfigTemplateReference{Name: "5.0.0", UID: "template-uid", Digest: hcTemplateDigest(hcTestTemplateSpec)}

func hcTemplateDigest(spec privatev1.WIFConfigTemplateSpec) string {
	digest, err := privatev1.WIFConfigDigest(spec)
	if err != nil {
		panic(err)
	}
	return digest
}

// hcObservedTemplate returns the live pinned template in the given
// verification state, as the boundary's direct catalog observation sees it.
func hcObservedTemplate(verified bool) *privatev1.WIFConfigTemplate {
	template := &privatev1.WIFConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: hcTestPin.Name, UID: types.UID(hcTestPin.UID)},
		Spec:       hcTestTemplateSpec,
	}
	if verified {
		template.Spec.Verified = ptr.To(true)
	}
	return template
}

func dispatchVersion(name string, available bool, reason string) *privatev1.Version {
	v := &privatev1.Version{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 2},
		Spec: privatev1.VersionSpec{
			ReleaseImage:               "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64",
			ChannelGroups:              []string{"stable"},
			WIFConfigTemplateReference: &hcTestPin,
		},
	}
	status, message := metav1.ConditionFalse, reason
	if available {
		status, reason, message = metav1.ConditionTrue, "Available", "Available"
	}
	v.Status.Conditions = []metav1.Condition{{Type: privatev1.VersionAvailable, Status: status, Reason: reason, Message: message, ObservedGeneration: 2}}
	return v
}

func coveredCluster(version string) *privatev1.Cluster {
	cluster := buildReadyCluster("cluster-abc", version)
	cluster.Spec.Platform.GCP.IAM = &privatev1.ClusterIAMSpec{
		WorkerServiceAccount: "123456789012-compute@developer.gserviceaccount.com",
		TemplateApplications: []privatev1.WIFConfigTemplateReference{hcTestPin},
	}
	return cluster
}

// persistCapturedStatus simulates a durable status write for multi-reconcile
// flows backed by the mock store.
func persistCapturedStatus(t *testing.T, store *mockStoreClient) {
	t.Helper()
	require.NotNil(t, store.statusWriter.captured)
	cluster, ok := store.statusWriter.captured.(*privatev1.Cluster)
	require.True(t, ok)
	store.cluster.Status = cluster.Status
}

// Receipts are maintained even while enforcement is off: the durable receipt
// for the exact target is persisted before any external Apply, and a
// successful accepted dispatch write promotes it. Zero Apply on failed persistence.
func TestReconcile_IAMDispatchReceiptPersistedBeforeApply(t *testing.T) {
	for _, statusErr := range []error{nil, fmt.Errorf("status unavailable"), conflictErr()} {
		name := "successful write"
		if statusErr != nil {
			name = statusErr.Error()
		}
		t.Run(name, func(t *testing.T) {
			cluster := coveredCluster("5.0.6")
			tr := mock.New()
			r, store := buildReconciler(t, cluster, nil, tr, statusErr)
			store.version = dispatchVersion("5.0.6", true, "")

			_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
			if statusErr != nil && !apierrors.IsConflict(statusErr) {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, tr.ApplyCalls, "the IAM receipt must be durable before any external Apply")
			captured := store.statusWriter.captured.(*privatev1.Cluster)
			require.NotNil(t, captured.Status.IAMDispatch.Pending, "the pending receipt must be persisted")
			require.Nil(t, captured.Status.IAMDispatch.Dispatched)
			receipt := captured.Status.IAMDispatch.Pending
			require.Equal(t, string(cluster.UID), receipt.ObjectUID)
			require.Equal(t, string(cluster.UID), receipt.ClusterUID)
			require.Equal(t, "5.0.6", receipt.ReleaseVersion)
			require.Equal(t, cluster.Status.VersionResolution.ReleaseImage, receipt.ReleaseImage, "the receipt binds the payload actually dispatched")
			require.Equal(t, "stable", receipt.ChannelGroup)
			require.Equal(t, hcTestPin, receipt.TemplateReference)
			require.NotNil(t, captured.Status.IAMRequirements, "the requirements projection refreshes in the same write")
			require.NotNil(t, captured.Status.IAMRequirements.Pending)

			if statusErr != nil {
				return
			}
			persistCapturedStatus(t, store)
			_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
			require.NoError(t, err)
			require.Len(t, tr.ApplyCalls, 1, "a committed receipt authorizes its own exact target")
			captured = store.statusWriter.captured.(*privatev1.Cluster)
			require.NotNil(t, captured.Status.IAMDispatch.Dispatched, "an accepted dispatch write promotes the receipt")
			require.Equal(t, receipt, captured.Status.IAMDispatch.Dispatched)
			require.Equal(t, receipt, captured.Status.IAMDispatch.Pending, "the committed pending intent is preserved for redelivery")
		})
	}
}

// Enforcement blocks an uncovered installation fail-closed with the customer
// action reason, never dispatching; the gate is level-triggered and releases
// as soon as the exact application assertion appears.
func TestReconcile_IAMEnforcementBlocksUncoveredInstall(t *testing.T) {
	cluster := coveredCluster("5.0.6")
	cluster.Spec.Platform.GCP.IAM.TemplateApplications = nil
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.6", true, "")
	r.WithIAMDispatchEnforcement(true)

	result, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Empty(t, tr.ApplyCalls, "an uncovered installation must not dispatch")
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionFalse, gate.Status)
	require.Equal(t, privatev1.WIFConfigUpdateRequired, gate.Reason)

	// The customer asserts the exact pinned contract; the next pass proceeds.
	store.cluster.Spec.Platform.GCP.IAM.TemplateApplications = []privatev1.WIFConfigTemplateReference{hcTestPin}
	store.cluster.Status = captured.Status
	_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "the first unblocked pass persists the receipt before Apply")
	captured = store.statusWriter.captured.(*privatev1.Cluster)
	require.NotNil(t, captured.Status.IAMDispatch.Pending)
	gate = meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.Equal(t, metav1.ConditionTrue, gate.Status)
}

// An unavailable version contract blocks enforcement fail-closed with the
// platform action reason, carrying the Version's own availability reason.
func TestReconcile_IAMEnforcementBlocksUnavailableVersion(t *testing.T) {
	cluster := coveredCluster("5.0.6")
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.6", false, "TemplateUnverified")
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "an unverifiable contract must not dispatch")
	gate := meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionFalse, gate.Status)
	require.Equal(t, privatev1.VersionIAMUnavailable, gate.Reason)
	require.Contains(t, gate.Message, "TemplateUnverified")
}

// The revocation race Plan §5 closes: the Version's Available condition is a
// version-sync snapshot that has not caught up with the template flip, so
// only the boundary's direct template observation sees the revocation. New
// work is blocked in the same reconcile that would persist the receipt, not
// one eligibility interval later.
func TestReconcile_IAMEnforcementBlocksRevokedTemplateDespiteStaleCondition(t *testing.T) {
	cluster := coveredCluster("5.0.6")
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.6", true, "")
	store.template = hcObservedTemplate(false)
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "a revoked template must not dispatch, even with a stale available condition")
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	require.Nil(t, captured.Status.IAMDispatch, "no receipt may be committed for a revoked target")
	gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionFalse, gate.Status)
	require.Equal(t, privatev1.VersionIAMUnavailable, gate.Reason)
	require.Contains(t, gate.Message, "TemplateUnverified", "the direct observation carries the revocation reason")

	// The template is re-verified; the next pass proceeds.
	store.template = hcObservedTemplate(true)
	persistCapturedStatus(t, store)
	_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "the first unblocked pass persists the receipt before Apply")
	captured = store.statusWriter.captured.(*privatev1.Cluster)
	require.NotNil(t, captured.Status.IAMDispatch.Pending)
	gate = meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.Equal(t, metav1.ConditionTrue, gate.Status)
}

// Continued reconciliation of the observed release is not gated: a
// verification revocation never recalls a committed rollout, but the receipts
// for the running target are still maintained.
func TestReconcile_IAMEnforcementMaintenanceNotGated(t *testing.T) {
	cluster := coveredCluster("5.0.6")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "5.0.6", DesiredVersion: "5.0.6"}
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.6", false, "TemplateUnverified")
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "the first pass persists the receipt before Apply")
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate, "the gate condition is reported for enforced objects")
	require.Equal(t, metav1.ConditionTrue, gate.Status, "maintenance of the observed release is not gated")
	require.NotNil(t, captured.Status.IAMDispatch.Pending)

	persistCapturedStatus(t, store)
	_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1, "maintenance of the observed release must continue")
	require.NotNil(t, store.statusWriter.captured.(*privatev1.Cluster).Status.IAMDispatch.Dispatched)
}

// An already committed exact target may be redelivered after a revocation;
// it never authorizes a different target. The revocation is observed directly
// through the live template while the Version's condition is still a stale
// available snapshot: the boundary sees the revocation, and the committed
// receipt retains the redelivery authority anyway.
func TestReconcile_IAMCommittedTargetRedeliveredAfterRevocation(t *testing.T) {
	cluster := coveredCluster("5.0.3")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "5.0.0", DesiredVersion: "5.0.0"}
	cluster.Status.ControlPlaneUpgrade = &privatev1.ControlPlaneUpgradeResult{TargetVersion: "5.0.3"}
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{Type: privatev1.ControlPlaneUpgradeAccepted, Status: metav1.ConditionTrue, ObservedGeneration: 5})
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{Type: privatev1.ControlPlaneUpgradeSubmitted, Status: metav1.ConditionUnknown, Reason: "Dispatching", ObservedGeneration: 5})
	cluster.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: &privatev1.IAMDispatchReceipt{
		ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID), ReleaseVersion: "5.0.3",
		ReleaseImage: cluster.Status.VersionResolution.ReleaseImage, ChannelGroup: "stable", TemplateReference: hcTestPin,
	}}
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.3", true, "")
	store.template = hcObservedTemplate(false)
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "the first pass records the gate condition before Apply")
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionTrue, gate.Status, "a committed target must not be re-gated")

	persistCapturedStatus(t, store)
	_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1, "a committed exact target is redelivered despite the revocation")
	captured = store.statusWriter.captured.(*privatev1.Cluster)
	require.NotNil(t, captured.Status.IAMDispatch.Dispatched)
}

// A target that differs from the observed release is new work even without a
// current approval: a legacy rollout started before receipts existed must
// not dispatch an uncovered target just because the HostedCluster already
// desires it. A committed receipt for that exact target keeps its delivery
// authority.
func TestReconcile_IAMEnforcementGatesUncommittedDesiredVersion(t *testing.T) {
	legacyCluster := func() *privatev1.Cluster {
		cluster := coveredCluster("5.0.5")
		cluster.Status.VersionResolution.ReleaseVersion = "5.0.6"
		cluster.Status.VersionResolution.ReleaseImage = "quay.io/openshift-release-dev/ocp-release:5.0.6-x86_64"
		cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "5.0.5", DesiredVersion: "5.0.6"}
		return cluster
	}

	t.Run("uncovered desired target is blocked", func(t *testing.T) {
		cluster := legacyCluster()
		cluster.Spec.Platform.GCP.IAM.TemplateApplications = nil
		tr := mock.New()
		r, store := buildReconciler(t, cluster, nil, tr, nil)
		store.version = dispatchVersion("5.0.6", true, "")
		r.WithIAMDispatchEnforcement(true)

		result, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
		require.NoError(t, err)
		require.Equal(t, 15*time.Second, result.RequeueAfter)
		require.Empty(t, tr.ApplyCalls, "an uncovered legacy target must not dispatch")
		captured := store.statusWriter.captured.(*privatev1.Cluster)
		require.Nil(t, captured.Status.IAMDispatch, "no receipt may be committed for a blocked target")
		gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
		require.NotNil(t, gate)
		require.Equal(t, metav1.ConditionFalse, gate.Status)
		require.Equal(t, privatev1.WIFConfigUpdateRequired, gate.Reason)
	})

	t.Run("committed desired target is redelivered", func(t *testing.T) {
		cluster := legacyCluster()
		cluster.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: &privatev1.IAMDispatchReceipt{
			ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID), ReleaseVersion: "5.0.6",
			ReleaseImage: cluster.Status.VersionResolution.ReleaseImage, ChannelGroup: "stable", TemplateReference: hcTestPin,
		}}
		tr := mock.New()
		r, store := buildReconciler(t, cluster, nil, tr, nil)
		store.version = dispatchVersion("5.0.6", true, "")
		r.WithIAMDispatchEnforcement(true)

		_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
		require.NoError(t, err)
		require.Empty(t, tr.ApplyCalls, "the first pass records the gate condition before Apply")
		captured := store.statusWriter.captured.(*privatev1.Cluster)
		gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
		require.NotNil(t, gate)
		require.Equal(t, metav1.ConditionTrue, gate.Status, "a committed legacy target keeps delivery authority")
		require.Equal(t, privatev1.IAMPermissionsReady, gate.Reason, "an asserted committed target keeps reporting the coverage assertion")

		persistCapturedStatus(t, store)
		_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
		require.NoError(t, err)
		require.Len(t, tr.ApplyCalls, 1, "a committed exact target is redelivered")
	})
}

// A blocked target must not leave the previous generation's requirements
// projection recorded as Complete: the projection refreshes in the same
// write that records the block.
func TestReconcile_IAMBlockedTargetRefreshesRequirementsProjection(t *testing.T) {
	cluster := coveredCluster("5.0.5")
	cluster.Status.VersionResolution.ReleaseVersion = "5.0.6"
	cluster.Status.VersionResolution.ReleaseImage = "quay.io/openshift-release-dev/ocp-release:5.0.6-x86_64"
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{Version: "5.0.5", DesiredVersion: "5.0.6"}
	cluster.Spec.Platform.GCP.IAM.TemplateApplications = nil
	// A previously committed target and the Complete projection it produced.
	cluster.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: &privatev1.IAMDispatchReceipt{
		ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID), ReleaseVersion: "5.0.5",
		ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64", ChannelGroup: "stable", TemplateReference: hcTestPin,
	}}
	cluster.Status.IAMRequirements = &privatev1.IAMRequirementsStatus{
		State: "Complete", ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID),
		Pending: &privatev1.IAMReleaseRequirement{ReleaseVersion: "5.0.5", ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.15.0-x86_64", ChannelGroup: "stable", TemplateReference: hcTestPin},
	}
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.6", true, "")
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls)
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	require.NotNil(t, captured.Status.IAMRequirements, "the projection refreshes in the blocked write")
	require.Equal(t, "Incomplete", captured.Status.IAMRequirements.State, "a blocked target must not keep the previous Complete projection")
	gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionFalse, gate.Status)
	require.Equal(t, privatev1.WIFConfigUpdateRequired, gate.Reason)
}

// Catalog aging after commitment: the committed receipt keeps delivery
// authority for its exact target even when the Version has disappeared,
// while new work without a receipt fails closed on the same catalog state.
func TestReconcile_IAMCommittedTargetRedeliveredAfterCatalogRemoval(t *testing.T) {
	cluster := coveredCluster("5.0.6")
	cluster.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: &privatev1.IAMDispatchReceipt{
		ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID), ReleaseVersion: "5.0.6",
		ReleaseImage: cluster.Status.VersionResolution.ReleaseImage, ChannelGroup: "stable", TemplateReference: hcTestPin,
	}}
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = nil // the Version aged out of the catalog after commitment
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "the first pass records the gate condition before Apply")
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionTrue, gate.Status, "a committed target keeps delivery authority after catalog aging")
	require.Equal(t, privatev1.IAMDispatchCommitted, gate.Reason, "an unasserted committed target reports receipt authority, not a coverage assertion")

	persistCapturedStatus(t, store)
	_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1, "a committed exact target is redelivered after catalog aging")

	// Without a committed receipt the same catalog state fails closed.
	fresh := coveredCluster("5.0.6")
	tr2 := mock.New()
	r2, store2 := buildReconciler(t, fresh, nil, tr2, nil)
	store2.version = nil
	r2.WithIAMDispatchEnforcement(true)
	result, err := r2.Reconcile(t.Context(), clusterReq(fresh.Name))
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, result.RequeueAfter)
	require.Empty(t, tr2.ApplyCalls, "new work without a receipt must fail closed when the Version is gone")
	gate = meta.FindStatusCondition(store2.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, privatev1.IAMPermissionsReady)
	require.NotNil(t, gate)
	require.Equal(t, metav1.ConditionFalse, gate.Status)
	require.Equal(t, privatev1.VersionIAMUnavailable, gate.Reason)
	require.Contains(t, gate.Message, "VersionNotFoundInCatalog")
}

// The installer boundary evaluates the channel group the resolved payload was
// resolved against, not the current spec group: a spec group change that has
// not yet been re-resolved must not re-evaluate the same payload under a group
// it was not resolved in, or record receipts against it.
func TestReconcile_IAMDispatchUsesResolvedChannelGroup(t *testing.T) {
	cluster := coveredCluster("5.0.6")
	cluster.Status.VersionResolution.ChannelGroup = "fast"
	tr := mock.New()
	r, store := buildReconciler(t, cluster, nil, tr, nil)
	store.version = dispatchVersion("5.0.6", true, "")
	store.version.Spec.ChannelGroups = []string{"fast"}
	r.WithIAMDispatchEnforcement(true)

	_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Empty(t, tr.ApplyCalls, "the first pass persists the receipt before Apply")
	captured := store.statusWriter.captured.(*privatev1.Cluster)
	require.NotNil(t, captured.Status.IAMDispatch.Pending, "the payload is evaluated in the group it was resolved in")
	require.Equal(t, "fast", captured.Status.IAMDispatch.Pending.ChannelGroup, "the receipt records the resolved channel group")

	persistCapturedStatus(t, store)
	_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)
}

// A recreated Version must not inherit an old receipt's authority: when the
// catalog serves an intent, the full receipt match is required, so a Version
// recreated with a different template pin is new work even though the release
// payload is unchanged. The payload-only commitment fallback applies only
// when catalog aging has removed the Version entirely.
func TestReconcile_IAMRecreatedVersionRequiresFreshCoverage(t *testing.T) {
	recreatedPin := privatev1.WIFConfigTemplateReference{Name: "5.0.0-recreated", UID: "template-uid-2", Digest: hcTemplateDigest(hcTestTemplateSpec)}
	recreatedTemplate := hcObservedTemplate(true)
	recreatedTemplate.Name = recreatedPin.Name
	recreatedTemplate.UID = types.UID(recreatedPin.UID)

	t.Run("uncovered recreated pin is blocked", func(t *testing.T) {
		cluster := coveredCluster("5.0.6") // asserts only the original pin
		cluster.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: &privatev1.IAMDispatchReceipt{
			ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID), ReleaseVersion: "5.0.6",
			ReleaseImage: cluster.Status.VersionResolution.ReleaseImage, ChannelGroup: "stable", TemplateReference: hcTestPin,
		}}
		tr := mock.New()
		r, store := buildReconciler(t, cluster, nil, tr, nil)
		store.version = dispatchVersion("5.0.6", true, "")
		store.version.Spec.WIFConfigTemplateReference = &recreatedPin
		store.template = recreatedTemplate
		r.WithIAMDispatchEnforcement(true)

		result, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
		require.NoError(t, err)
		require.Equal(t, 15*time.Second, result.RequeueAfter)
		require.Empty(t, tr.ApplyCalls, "a recreated pin must not inherit the old receipt's authority")
		captured := store.statusWriter.captured.(*privatev1.Cluster)
		require.Equal(t, hcTestPin, captured.Status.IAMDispatch.Pending.TemplateReference, "the committed receipt is not replaced for a blocked target")
		gate := meta.FindStatusCondition(captured.Status.Conditions, privatev1.IAMPermissionsReady)
		require.NotNil(t, gate)
		require.Equal(t, metav1.ConditionFalse, gate.Status)
		require.Equal(t, privatev1.WIFConfigUpdateRequired, gate.Reason)
		require.Contains(t, gate.Message, recreatedPin.Name)
	})

	t.Run("asserted recreated pin dispatches", func(t *testing.T) {
		cluster := coveredCluster("5.0.6")
		cluster.Spec.Platform.GCP.IAM.TemplateApplications = []privatev1.WIFConfigTemplateReference{hcTestPin, recreatedPin}
		cluster.Status.IAMDispatch = &privatev1.IAMDispatchState{Pending: &privatev1.IAMDispatchReceipt{
			ObjectUID: string(cluster.UID), ClusterUID: string(cluster.UID), ReleaseVersion: "5.0.6",
			ReleaseImage: cluster.Status.VersionResolution.ReleaseImage, ChannelGroup: "stable", TemplateReference: hcTestPin,
		}}
		tr := mock.New()
		r, store := buildReconciler(t, cluster, nil, tr, nil)
		store.version = dispatchVersion("5.0.6", true, "")
		store.version.Spec.WIFConfigTemplateReference = &recreatedPin
		store.template = recreatedTemplate
		r.WithIAMDispatchEnforcement(true)

		_, err := r.Reconcile(t.Context(), clusterReq(cluster.Name))
		require.NoError(t, err)
		require.Empty(t, tr.ApplyCalls, "the first pass re-commits the receipt for the recreated pin before Apply")
		captured := store.statusWriter.captured.(*privatev1.Cluster)
		require.Equal(t, recreatedPin, captured.Status.IAMDispatch.Pending.TemplateReference, "an asserted recreated pin is dispatched with its own receipt")

		persistCapturedStatus(t, store)
		_, err = r.Reconcile(t.Context(), clusterReq(cluster.Name))
		require.NoError(t, err)
		require.Len(t, tr.ApplyCalls, 1)
	})
}
