// Emulator-backed proof of the desire write metrics. These tests self-skip when
// FIRESTORE_EMULATOR_HOST is unset, and CI has no Firestore emulator job.
//
// To run locally, start the emulator and point the tests at it:
//
//	podman run -d --rm --name gecko-fs-emu -p 8686:8686 \
//	  gcr.io/google.com/cloudsdktool/google-cloud-cli:emulators \
//	  sh -c 'gcloud emulators firestore start --host-port=0.0.0.0:8686'
//	FIRESTORE_EMULATOR_HOST=localhost:8686 go test ./client/transport/firestore/ -run TestIntegration_ApplyMetrics -count=1 -v
package firestore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/openshift-online/gecko/controllers/client/transport"
	fstransport "github.com/openshift-online/gecko/controllers/client/transport/firestore"
	"github.com/openshift-online/gecko/controllers/util/logger"
	"github.com/openshift-online/kube-applier-gcp/pkg/api/kubeapplier"
)

// zeroDesireWrites is the full series set of a bound controller with no writes.
func zeroDesireWrites() map[string]float64 {
	return map[string]float64{
		"apply/success": 0, "apply/error": 0,
		"read/success": 0, "read/error": 0,
		"delete/success": 0, "delete/error": 0,
	}
}

// newMetricsClient builds a metrics-bound transport client on the emulator.
func newMetricsClient(t *testing.T, controller string) (*fstransport.Client, *prometheus.Registry) {
	t.Helper()
	log, err := logger.NewLogger(logger.DefaultConfig())
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	c := fstransport.New(log, emulatorOpts(t)...).WithMetrics(fstransport.NewMetrics(reg), controller)
	t.Cleanup(c.Close)
	return c, reg
}

// failingUnary fails every unary RPC whose full method name ends in
// methodSuffix with PermissionDenied and passes all others through.
func failingUnary(methodSuffix string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if strings.HasSuffix(method, methodSuffix) {
			return status.Error(codes.PermissionDenied, "injected")
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// newFailingMetricsClient builds a metrics-bound transport client whose unary
// RPCs ending in methodSuffix fail with PermissionDenied. opts must come from
// emulatorOpts and any seeding client must already be built: with
// FIRESTORE_EMULATOR_HOST set the Firestore SDK dials its own connection and
// ignores dial options, so the variable is cleared here, before the transport
// client's first (lazy) connection. t.Setenv restores it when the test ends,
// which is why none of these tests may run in parallel.
func newFailingMetricsClient(t *testing.T, opts []option.ClientOption, controller, methodSuffix string) (*fstransport.Client, *prometheus.Registry) {
	t.Helper()
	t.Setenv("FIRESTORE_EMULATOR_HOST", "")
	log, err := logger.NewLogger(logger.DefaultConfig())
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	opts = append(opts, option.WithGRPCDialOption(grpc.WithChainUnaryInterceptor(failingUnary(methodSuffix))))
	c := fstransport.New(log, opts...).WithMetrics(fstransport.NewMetrics(reg), controller)
	t.Cleanup(c.Close)
	return c, reg
}

// unnamedConfigMap is a manifest that parseManifest rejects with
// "parse manifest: missing metadata.name".
func unnamedConfigMap(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"namespace": "clusters-cluster-abc"},
	})
	require.NoError(t, err)
	return raw
}

// seedDesirePairs writes n ApplyDesire + ReadDesire pairs for groupKey into the
// specs database of project and returns after the writes are flushed.
func seedDesirePairs(ctx context.Context, t *testing.T, project, groupKey string, n int) {
	t.Helper()
	specsClient, err := firestore.NewClientWithDatabase(ctx, project, "specs", emulatorOpts(t)...)
	require.NoError(t, err)
	closeFirestoreClient(t, specsClient)

	batch := specsClient.BulkWriter(ctx)
	for i := range n {
		name := fmt.Sprintf("resource-%d", i)
		docID := fmt.Sprintf("seed-%d", i)

		ad := specsApplyDesire(groupKey, name)
		_, err := batch.Set(specsClient.Collection("applydesires").Doc(docID), ad)
		require.NoError(t, err)

		rd := kubeapplier.ReadDesire{Spec: kubeapplier.ReadDesireSpec{
			ManagementCluster: testMCName,
			GroupKey:          groupKey,
			TargetItem:        ad.Spec.TargetItem,
		}}
		_, err = batch.Set(specsClient.Collection("readdesires").Doc(docID), rd)
		require.NoError(t, err)
	}
	batch.Flush()
}

// desireWrites returns gecko_desire_writes_total for controller keyed by
// "desire_kind/result".
func desireWrites(t *testing.T, reg *prometheus.Registry, controller string) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, mf := range families {
		if mf.GetName() != "gecko_desire_writes_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["controller"] != controller {
				continue
			}
			out[labels["desire_kind"]+"/"+labels["result"]] = m.GetCounter().GetValue()
		}
	}
	return out
}

// desireWriteObservations returns the gecko_desire_write_duration_seconds
// sample count for controller.
func desireWriteObservations(t *testing.T, reg *prometheus.Registry, controller string) uint64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var count uint64
	for _, mf := range families {
		if mf.GetName() != "gecko_desire_write_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["controller"] == controller {
				count += m.GetHistogram().GetSampleCount()
			}
		}
	}
	return count
}

func TestIntegration_ApplyMetrics_CountsEachDesireDocument(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	log, err := logger.NewLogger(logger.DefaultConfig())
	require.NoError(t, err)

	reg := prometheus.NewRegistry()
	m := fstransport.NewMetrics(reg)
	c := fstransport.New(log, emulatorOpts(t)...).WithMetrics(m, fstransport.ControllerHC)
	t.Cleanup(c.Close)

	project := uniqueIntegrationProject("metrics-apply")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-hc")
	require.NoError(t, err)

	manifests := [][]byte{
		hcManifest(t, testClusterID, "metrics-hc"),
		npManifest(t, testClusterID, "np-a"),
		npManifest(t, testClusterID, "np-b"),
	}

	_, err = c.Apply(ctx, project, groupKey, manifests)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"apply/success": 3, "apply/error": 0,
		"read/success": 3, "read/error": 0,
		"delete/success": 0, "delete/error": 0,
	}, desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(1), desireWriteObservations(t, reg, fstransport.ControllerHC))

	_, err = c.Apply(ctx, project, groupKey, manifests)
	require.NoError(t, err)
	got := desireWrites(t, reg, fstransport.ControllerHC)
	assert.InDelta(t, 6, got["apply/success"], 0)
	assert.InDelta(t, 6, got["read/success"], 0)
	assert.InDelta(t, 0, got["apply/error"], 0)
	assert.InDelta(t, 0, got["read/error"], 0)
	assert.Equal(t, uint64(2), desireWriteObservations(t, reg, fstransport.ControllerHC))
}

func TestIntegration_ObserveMetrics_CountsReadDocuments(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, reg := newMetricsClient(t, fstransport.ControllerNodePool)
	project := uniqueIntegrationProject("metrics-observe")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-observe")
	require.NoError(t, err)

	second := spannerEtcdRef
	second.Name = "my-hc-second"

	require.NoError(t, c.Observe(ctx, project, groupKey, []transport.ResourceRef{spannerEtcdRef, second}))

	want := zeroDesireWrites()
	want["read/success"] = 2
	assert.Equal(t, want, desireWrites(t, reg, fstransport.ControllerNodePool))
	assert.Equal(t, uint64(1), desireWriteObservations(t, reg, fstransport.ControllerNodePool))
}

func TestIntegration_DeleteMetrics_CountsAcrossChunks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, reg := newMetricsClient(t, fstransport.ControllerHC)
	project := uniqueIntegrationProject("metrics-delete")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-delete")
	require.NoError(t, err)

	// 200 ApplyDesires need two transactions (maxDeleteBatchSize is 166).
	const resourceCount = 200
	seedDesirePairs(ctx, t, project, groupKey, resourceCount)

	require.NoError(t, c.Delete(ctx, project, groupKey))

	want := zeroDesireWrites()
	want["delete/success"] = resourceCount
	assert.Equal(t, want, desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(1), desireWriteObservations(t, reg, fstransport.ControllerHC),
		"one observation covers both chunks")
}

func TestIntegration_DesireMetrics_ZeroWriteCallsRecordNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, reg := newMetricsClient(t, fstransport.ControllerHC)
	project := uniqueIntegrationProject("metrics-zero")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-zero")
	require.NoError(t, err)

	require.NoError(t, c.Delete(ctx, project, groupKey), "no ApplyDesires for the groupKey")
	_, err = c.Apply(ctx, project, groupKey, [][]byte{nil, {}})
	require.NoError(t, err, "only empty manifests")

	assert.Equal(t, zeroDesireWrites(), desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(0), desireWriteObservations(t, reg, fstransport.ControllerHC))
}

func TestIntegration_DesireMetrics_PreWriteFailureRecordsNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, reg := newMetricsClient(t, fstransport.ControllerHC)
	project := uniqueIntegrationProject("metrics-prewrite")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-prewrite")
	require.NoError(t, err)

	_, err = c.Apply(ctx, project, groupKey, [][]byte{unnamedConfigMap(t)})
	require.ErrorContains(t, err, "parse manifest")

	assert.Equal(t, zeroDesireWrites(), desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(0), desireWriteObservations(t, reg, fstransport.ControllerHC))
}

func TestIntegration_DesireMetrics_MalformedLaterManifestWritesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	c, reg := newMetricsClient(t, fstransport.ControllerHC)
	project := uniqueIntegrationProject("metrics-midloop")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-midloop")
	require.NoError(t, err)

	// The first manifest is valid, the second is malformed. The whole batch is
	// validated before any write is enqueued, so an input error cannot publish
	// a partial batch.
	_, err = c.Apply(ctx, project, groupKey, [][]byte{
		hcManifest(t, testClusterID, "metrics-midloop"),
		unnamedConfigMap(t),
	})
	require.ErrorContains(t, err, "firestore transport: Apply")
	require.ErrorContains(t, err, "parse manifest: missing metadata.name")

	assert.Equal(t, zeroDesireWrites(), desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(0), desireWriteObservations(t, reg, fstransport.ControllerHC))

	specsClient, err := firestore.NewClientWithDatabase(ctx, project, "specs", emulatorOpts(t)...)
	require.NoError(t, err)
	closeFirestoreClient(t, specsClient)
	for _, collection := range []string{"applydesires", "readdesires"} {
		snaps, err := specsClient.Collection(collection).Where("spec.groupKey", "==", groupKey).Documents(ctx).GetAll()
		require.NoError(t, err)
		assert.Empty(t, snaps, "%s: no document may be written when a later manifest is invalid", collection)
	}
}

func TestIntegration_ApplyMetrics_InjectedWriteFailureCountsEveryDocument(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	opts := emulatorOpts(t)
	c, reg := newFailingMetricsClient(t, opts, fstransport.ControllerHC, "/BatchWrite")
	project := uniqueIntegrationProject("metrics-apply-fail")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-apply-fail")
	require.NoError(t, err)

	_, err = c.Apply(ctx, project, groupKey, [][]byte{
		hcManifest(t, testClusterID, "metrics-apply-fail"),
		npManifest(t, testClusterID, "np-a"),
	})
	require.ErrorContains(t, err, "firestore transport: Apply "+project+"/"+groupKey+" write error:")
	require.ErrorContains(t, err, "PermissionDenied")

	want := zeroDesireWrites()
	want["apply/error"] = 2
	want["read/error"] = 2
	assert.Equal(t, want, desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(1), desireWriteObservations(t, reg, fstransport.ControllerHC))
}

func TestIntegration_ObserveMetrics_InjectedWriteFailureCountsEveryDocument(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	opts := emulatorOpts(t)
	c, reg := newFailingMetricsClient(t, opts, fstransport.ControllerNodePool, "/BatchWrite")
	project := uniqueIntegrationProject("metrics-observe-fail")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-observe-fail")
	require.NoError(t, err)

	second := spannerEtcdRef
	second.Name = "my-hc-second"

	err = c.Observe(ctx, project, groupKey, []transport.ResourceRef{spannerEtcdRef, second})
	require.ErrorContains(t, err, "firestore transport: Observe "+project+"/"+groupKey+" write error:")
	require.ErrorContains(t, err, "PermissionDenied")

	want := zeroDesireWrites()
	want["read/error"] = 2
	assert.Equal(t, want, desireWrites(t, reg, fstransport.ControllerNodePool))
	assert.Equal(t, uint64(1), desireWriteObservations(t, reg, fstransport.ControllerNodePool))
}

func TestIntegration_DeleteMetrics_InjectedTransactionFailureCountsChunk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	opts := emulatorOpts(t)
	project := uniqueIntegrationProject("metrics-delete-fail")
	groupKey, err := transport.ClusterGroupKey("test-ns", "metrics-delete-fail")
	require.NoError(t, err)

	// Seed while FIRESTORE_EMULATOR_HOST is still set; the failing client clears it.
	const resourceCount = 3
	seedDesirePairs(ctx, t, project, groupKey, resourceCount)

	c, reg := newFailingMetricsClient(t, opts, fstransport.ControllerHC, "/BeginTransaction")

	err = c.Delete(ctx, project, groupKey)
	require.ErrorContains(t, err, "firestore transport: Delete "+project+"/"+groupKey+": 1 chunk(s) failed")
	require.ErrorContains(t, err, "PermissionDenied")

	want := zeroDesireWrites()
	want["delete/error"] = resourceCount
	assert.Equal(t, want, desireWrites(t, reg, fstransport.ControllerHC))
	assert.Equal(t, uint64(1), desireWriteObservations(t, reg, fstransport.ControllerHC))
}
