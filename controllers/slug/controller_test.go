package slug

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/util/constants"
	"github.com/openshift-online/gecko/controllers/util/logger"
	"github.com/openshift-online/gecko/controllers/util/setup"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// testLogger creates a logger for tests.
func testLogger(t *testing.T) logger.Logger {
	t.Helper()
	log, err := logger.NewLogger(logger.Config{
		Level:     "debug",
		Format:    logger.FormatText,
		Output:    "stdout",
		Component: "test",
		Version:   "test",
	})
	require.NoError(t, err)
	return log
}

// slugCluster builds a Cluster with the given identity and safeName.
func slugCluster(namespace, name, uid, safeName string) *privatev1.Cluster {
	cluster := &privatev1.Cluster{}
	cluster.SetNamespace(namespace)
	cluster.SetName(name)
	cluster.SetUID(types.UID(uid))
	cluster.Spec.SafeName = safeName
	return cluster
}

// newClient builds a fake client with the Cluster status subresource and
// the given objects.
func newClient(objects ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(setup.NewScheme()).
		WithStatusSubresource(&privatev1.Cluster{}).
		WithObjects(objects...).
		Build()
}

// reconcileSlug runs one reconcile of the target cluster against the given
// cached client and (uncached) verification reader.
func reconcileSlug(t *testing.T, cached, reader client.Client, cluster *privatev1.Cluster) (reconcile.Result, error) {
	t.Helper()
	r := NewReconciler(testLogger(t), cached, reader)
	return r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name},
	})
}

// storedCluster fetches the current state of the cluster from the client.
func storedCluster(t *testing.T, c client.Client, cluster *privatev1.Cluster) *privatev1.Cluster {
	t.Helper()
	var stored privatev1.Cluster
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(cluster), &stored))
	return &stored
}

func requireSlugCommitted(t *testing.T, stored *privatev1.Cluster, wantSlug, wantReason string) {
	t.Helper()
	require.Equal(t, wantSlug, stored.Spec.Slug, "spec.slug")
	require.Equal(t, wantSlug, stored.Labels[constants.LabelDNSSlug], "slug label")
	cond := apiMeta.FindStatusCondition(stored.Status.Conditions, ConditionSlugComputed)
	require.NotNil(t, cond, "SlugComputed condition")
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, wantReason, cond.Reason)
}

func TestReconcile_HappyPath(t *testing.T) {
	cluster := slugCluster("proj-1", "cluster-one", "uid-zzz", "cluster-one")
	c := newClient(cluster)

	res, err := reconcileSlug(t, c, c, cluster)
	require.NoError(t, err)
	require.Equal(t, reconcile.Result{}, res, "happy path must not requeue")

	stored := storedCluster(t, c, cluster)
	requireSlugCommitted(t, stored, hashSlug(cluster.UID), ReasonSlugAllocated)
}

func TestReconcile_ExistingClusterBackfillsUser(t *testing.T) {
	cluster := slugCluster("proj-1", "cluster-one", "uid-zzz", "cluster-one")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		APIEndpoint: "api.cluster-one-user.example.com",
	}
	c := newClient(cluster)

	_, err := reconcileSlug(t, c, c, cluster)
	require.NoError(t, err)

	stored := storedCluster(t, c, cluster)
	requireSlugCommitted(t, stored, "user", ReasonSlugBackfilled)
}

func TestReconcile_SlugAlreadySetIsNeverRecomputed(t *testing.T) {
	cluster := slugCluster("proj-1", "cluster-one", "uid-zzz", "cluster-one")
	cluster.Spec.Slug = hashSlug(cluster.UID) + "ab"
	cluster.Labels = map[string]string{constants.LabelDNSSlug: cluster.Spec.Slug}
	cluster.Status.Conditions = []metav1.Condition{{
		Type:               ConditionSlugComputed,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonSlugAllocated,
		ObservedGeneration: cluster.Generation,
	}}
	before := cluster.DeepCopy()
	c := newClient(cluster)

	_, err := reconcileSlug(t, c, c, cluster)
	require.NoError(t, err)

	stored := storedCluster(t, c, cluster)
	require.Equal(t, before.Spec.Slug, stored.Spec.Slug)
	require.Equal(t, before.Labels[constants.LabelDNSSlug], stored.Labels[constants.LabelDNSSlug])
}

func TestReconcile_SelfHealsMissingLabelAndCondition(t *testing.T) {
	cluster := slugCluster("proj-1", "cluster-one", "uid-zzz", "cluster-one")
	cluster.Spec.Slug = "a1b2c3d4"
	// Neither the label nor the condition is present.
	c := newClient(cluster)

	_, err := reconcileSlug(t, c, c, cluster)
	require.NoError(t, err)

	stored := storedCluster(t, c, cluster)
	requireSlugCommitted(t, stored, "a1b2c3d4", ReasonSlugAllocated)
}

func TestReconcile_CollisionLowerUIDContenderWinsBareSlug(t *testing.T) {
	ours := slugCluster("proj-1", "cluster-one", "uid-zzz", "shared-safe")
	contender := slugCluster("proj-2", "cluster-two", "uid-aaa", "shared-safe")
	// The contender holds a reservation equal to our hash (a hash collision
	// on the same safeName).
	contender.Spec.Slug = hashSlug(ours.UID)
	contender.Labels = map[string]string{constants.LabelDNSSlug: hashSlug(ours.UID)}

	reader := newClient(ours, contender)
	cached := newClient(ours)

	_, err := reconcileSlug(t, cached, reader, ours)
	require.NoError(t, err)

	stored := storedCluster(t, cached, ours)
	requireSlugCommitted(t, stored, hashSlug(ours.UID)+"a", ReasonSlugAllocated)
}

func TestReconcile_CollisionHigherUIDContenderExtendsInstead(t *testing.T) {
	ours := slugCluster("proj-1", "cluster-one", "uid-aaa", "shared-safe")
	contender := slugCluster("proj-2", "cluster-two", "uid-zzz", "shared-safe")
	contender.Spec.Slug = hashSlug(ours.UID)
	contender.Labels = map[string]string{constants.LabelDNSSlug: hashSlug(ours.UID)}

	reader := newClient(ours, contender)
	cached := newClient(ours)

	_, err := reconcileSlug(t, cached, reader, ours)
	require.NoError(t, err)

	stored := storedCluster(t, cached, ours)
	// We hold the lowest UID, so we keep the bare slug.
	requireSlugCommitted(t, stored, hashSlug(ours.UID), ReasonSlugAllocated)
}

func TestReconcile_VerificationBypassesTheCache(t *testing.T) {
	// The cached client does not contain the contender (cache lag); the
	// uncached reader does. The collision must still be detected, proving
	// the verification list goes through the reader.
	ours := slugCluster("proj-1", "cluster-one", "uid-zzz", "shared-safe")
	contender := slugCluster("proj-2", "cluster-two", "uid-aaa", "shared-safe")
	contender.Spec.Slug = hashSlug(ours.UID)
	contender.Labels = map[string]string{constants.LabelDNSSlug: hashSlug(ours.UID)}

	cached := newClient(ours)
	reader := newClient(ours, contender)

	_, err := reconcileSlug(t, cached, reader, ours)
	require.NoError(t, err)

	stored := storedCluster(t, cached, ours)
	requireSlugCommitted(t, stored, hashSlug(ours.UID)+"a", ReasonSlugAllocated)
}

func TestReconcile_CrashRecoveryContinuesFromLabel(t *testing.T) {
	// The label holds a reservation that differs from the fresh hash; the
	// controller must commit the label value without recomputing.
	cluster := slugCluster("proj-1", "cluster-one", "uid-zzz", "cluster-one")
	cluster.Labels = map[string]string{constants.LabelDNSSlug: "deadbeef"}
	require.NotEqual(t, "deadbeef", hashSlug(cluster.UID))

	c := newClient(cluster)

	_, err := reconcileSlug(t, c, c, cluster)
	require.NoError(t, err)

	stored := storedCluster(t, c, cluster)
	requireSlugCommitted(t, stored, "deadbeef", ReasonSlugAllocated)
}

func TestReconcile_SameSlugDifferentSafeNameIsNotACollision(t *testing.T) {
	ours := slugCluster("proj-1", "cluster-one", "uid-zzz", "safe-one")
	contender := slugCluster("proj-2", "cluster-two", "uid-aaa", "safe-two")
	contender.Spec.Slug = hashSlug(ours.UID)
	contender.Labels = map[string]string{constants.LabelDNSSlug: hashSlug(ours.UID)}

	reader := newClient(ours, contender)
	cached := newClient(ours)

	_, err := reconcileSlug(t, cached, reader, ours)
	require.NoError(t, err)

	stored := storedCluster(t, cached, ours)
	requireSlugCommitted(t, stored, hashSlug(ours.UID), ReasonSlugAllocated)
}

func TestReconcile_ContenderMidDeletionStillCounts(t *testing.T) {
	ours := slugCluster("proj-1", "cluster-one", "uid-zzz", "shared-safe")
	contender := slugCluster("proj-2", "cluster-two", "uid-aaa", "shared-safe")
	contender.Spec.Slug = hashSlug(ours.UID)
	contender.Labels = map[string]string{constants.LabelDNSSlug: hashSlug(ours.UID)}
	now := metav1.Now()
	contender.DeletionTimestamp = &now
	contender.Finalizers = []string{"gcp.managed.openshift.io/cluster-finalizer"}

	reader := newClient(ours, contender)
	cached := newClient(ours)

	_, err := reconcileSlug(t, cached, reader, ours)
	require.NoError(t, err)

	stored := storedCluster(t, cached, ours)
	requireSlugCommitted(t, stored, hashSlug(ours.UID)+"a", ReasonSlugAllocated)
}

func TestReconcile_DiscriminatorCapFailsExplicitly(t *testing.T) {
	ours := slugCluster("proj-1", "cluster-one", "uid-zzz", "shared-safe")
	// The persisted reservation already sits at the discriminator cap.
	capped := hashSlug(ours.UID) + "aaaa"
	ours.Labels = map[string]string{constants.LabelDNSSlug: capped}

	contender := slugCluster("proj-2", "cluster-two", "uid-aaa", "shared-safe")
	contender.Spec.Slug = capped
	contender.Labels = map[string]string{constants.LabelDNSSlug: capped}

	reader := newClient(ours, contender)
	cached := newClient(ours)

	_, err := reconcileSlug(t, cached, reader, ours)
	require.Error(t, err)

	stored := storedCluster(t, cached, ours)
	require.Empty(t, stored.Spec.Slug)
	cond := apiMeta.FindStatusCondition(stored.Status.Conditions, ConditionSlugComputed)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, ReasonSlugAllocationFailed, cond.Reason)
}

func TestReconcile_UpdateConflictRequeuesViaWatch(t *testing.T) {
	cluster := slugCluster("proj-1", "cluster-one", "uid-zzz", "cluster-one")

	conflicting := fake.NewClientBuilder().
		WithScheme(setup.NewScheme()).
		WithStatusSubresource(&privatev1.Cluster{}).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				return apierrors.NewConflict(schema.GroupResource{Group: "gcp.managed.openshift.io", Resource: "clusters"}, obj.GetName(), nil)
			},
		}).
		Build()

	res, err := reconcileSlug(t, conflicting, conflicting, cluster)
	require.NoError(t, err)
	require.Equal(t, reconcile.Result{}, res, "conflicts must requeue via the watch event, not the rate limiter")
}
