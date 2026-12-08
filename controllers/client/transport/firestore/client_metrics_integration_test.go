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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/client/transport"
	fstransport "github.com/openshift-online/gecko/controllers/client/transport/firestore"
	"github.com/openshift-online/gecko/controllers/util/logger"
)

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
