package manifest

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
)

func TestBuild_HappyPath(t *testing.T) {
	input := Input{
		NodePoolID:         "np-001",
		NodePoolName:       "my-nodepool",
		NodePoolGeneration: 3,
		ClusterID:          "550e8400-e29b-41d4-a716-446655440000",
		ClusterName:        "my-cluster-safe",
		Replicas:           2,
		MachineType:        "n2-standard-8",
		GCPRegion:          "us-central1",
		Zone:               "us-central1-b",
		GCPSubnet:          "my-subnet",
		DiskSizeGB:         200,
		DiskType:           "pd-standard",
		ReleaseImage:       "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64",
	}

	manifests, err := Build(input)
	require.NoError(t, err)
	require.NotNil(t, manifests)

	require.Len(t, manifests, 2)

	// Unmarshal manifest and check fields
	var nodePool map[string]any
	require.NoError(t, json.Unmarshal(manifests[0], &nodePool))

	require.Equal(t, "hypershift.openshift.io/v1beta1", nodePool["apiVersion"])
	require.Equal(t, "NodePool", nodePool["kind"])

	meta := nodePool["metadata"].(map[string]any)
	require.Equal(t, "my-nodepool", meta["name"])
	require.Equal(t, "clusters-550e8400-e29b-41d4-a716-446655440000", meta["namespace"])

	metaLabels := meta["labels"].(map[string]any)
	require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", metaLabels["gcp.managed.openshift.io/cluster-id"])
	require.Equal(t, "np-001", metaLabels["gcp.managed.openshift.io/nodepool-id"])
	require.Equal(t, "nodepool-controller", metaLabels["gcp.managed.openshift.io/managed-by"])

	metaAnnotations := meta["annotations"].(map[string]any)
	require.Equal(t, "3", metaAnnotations["gcp.managed.openshift.io/generation"])

	spec := nodePool["spec"].(map[string]any)
	require.Equal(t, "my-cluster-safe", spec["clusterName"])
	require.EqualValues(t, 2, spec["replicas"])
	require.Equal(t, "amd64", spec["arch"])

	release := spec["release"].(map[string]any)
	require.Equal(t, "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64", release["image"])

	platform := spec["platform"].(map[string]any)
	require.Equal(t, "GCP", platform["type"])
	gcp := platform["gcp"].(map[string]any)
	require.Equal(t, "n2-standard-8", gcp["machineType"])
	require.Equal(t, "us-central1-b", gcp["zone"])
	require.Equal(t, "my-subnet", gcp["subnet"])
	bootDisk := gcp["bootDisk"].(map[string]any)
	require.EqualValues(t, 200, bootDisk["diskSizeGB"])
	require.Equal(t, "pd-standard", bootDisk["diskType"])
}

func TestBuild_ZoneFallback(t *testing.T) {
	input := Input{
		NodePoolID:         "np-002",
		NodePoolName:       "np-fallback",
		NodePoolGeneration: 1,
		ClusterID:          "cluster-xyz",
		ClusterName:        "cl",
		GCPRegion:          "us-west1",
		Zone:               "", // should fall back
		ReleaseImage:       "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64",
	}

	manifests, err := Build(input)
	require.NoError(t, err)

	var nodePool map[string]any
	require.NoError(t, json.Unmarshal(manifests[0], &nodePool))

	spec := nodePool["spec"].(map[string]any)
	platform := spec["platform"].(map[string]any)
	gcp := platform["gcp"].(map[string]any)
	require.Equal(t, "us-west1-a", gcp["zone"])
}

func TestBuild_DiskDefaults(t *testing.T) {
	input := Input{
		NodePoolID:         "np-003",
		NodePoolName:       "np-defaults",
		NodePoolGeneration: 1,
		ClusterID:          "cluster-def",
		ClusterName:        "cl",
		GCPRegion:          "us-east1",
		ReleaseImage:       "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64",
		// DiskSizeGB, DiskType, MachineType intentionally zero/empty
	}

	manifests, err := Build(input)
	require.NoError(t, err)

	var nodePool map[string]any
	require.NoError(t, json.Unmarshal(manifests[0], &nodePool))

	spec := nodePool["spec"].(map[string]any)
	platform := spec["platform"].(map[string]any)
	gcp := platform["gcp"].(map[string]any)

	require.Equal(t, "n2-standard-4", gcp["machineType"])
	bootDisk := gcp["bootDisk"].(map[string]any)
	require.EqualValues(t, 100, bootDisk["diskSizeGB"])
	require.Equal(t, "pd-ssd", bootDisk["diskType"])
}

func TestBuild_WorkerGARConfig(t *testing.T) {
	input := Input{
		NodePoolID:         "np-count",
		NodePoolName:       "np-count",
		NodePoolGeneration: 1,
		ClusterID:          "cid",
		ClusterName:        "cl",
		GCPRegion:          "us-central1",
		ReleaseImage:       "quay.io/openshift-release-dev/ocp-release:4.16.0-x86_64",
		GARQuayRepository:  "projects/test-region-project/locations/us-central1/repositories/test-quay",
	}

	manifests, err := Build(input)
	require.NoError(t, err)
	require.Len(t, manifests, 2)

	var nodePool map[string]any
	require.NoError(t, json.Unmarshal(manifests[0], &nodePool))
	var configMap corev1.ConfigMap
	require.NoError(t, json.Unmarshal(manifests[1], &configMap))
	require.Equal(t, "v1", configMap.APIVersion)
	require.Equal(t, "ConfigMap", configMap.Kind)
	require.Equal(t, "clusters-cid", configMap.Namespace)
	require.NotEmpty(t, configMap.Name)
	require.Equal(t, []any{map[string]any{"name": configMap.Name}}, nodePool["spec"].(map[string]any)["config"])
	require.Len(t, configMap.Data, 1)

	var machineConfig map[string]any
	require.NoError(t, json.Unmarshal([]byte(configMap.Data["config"]), &machineConfig))
	require.Equal(t, "MachineConfig", machineConfig["kind"])
	config := machineConfig["spec"].(map[string]any)["config"].(map[string]any)
	require.Equal(t, map[string]any{"version": "3.2.0"}, config["ignition"])
	files := config["storage"].(map[string]any)["files"].([]any)
	require.Len(t, files, 5)
	require.Contains(t, files, map[string]any{
		"path":      "/usr/local/bin/docker-credential-gcp",
		"mode":      float64(0o755),
		"overwrite": true,
		"user":      map[string]any{"name": "root"},
		"group":     map[string]any{"name": "root"},
		"contents":  map[string]any{"source": "data:;base64," + base64.StdEncoding.EncodeToString(credentialHelper)},
	})
	mirror := files[1].(map[string]any)
	require.Equal(t, "/etc/containers/registries.conf.d/95-gar-quay.conf", mirror["path"])
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(mirror["contents"].(map[string]any)["source"].(string), "data:;base64,"))
	require.NoError(t, err)
	require.Contains(t, string(raw), `credential-helpers = ["containers-auth.json", "gar-quay"]`)
	require.Contains(t, string(raw), "blocked = true")
	require.Contains(t, string(raw), `location = "us-central1-docker.pkg.dev/test-region-project/test-quay/openshift-release-dev"`)

	wrapper, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(files[2].(map[string]any)["contents"].(map[string]any)["source"].(string), "data:;base64,"))
	require.NoError(t, err)
	require.Contains(t, string(wrapper), `if [ "$registry" != "us-central1-docker.pkg.dev" ]; then`)
}

func TestCredentialHelperConfig_NoRepository(t *testing.T) {
	configMap, err := credentialHelperConfig("clusters-cid", "np-count", "")
	require.NoError(t, err)

	var config struct {
		Spec struct {
			Config struct {
				Storage struct {
					Files []struct {
						Path string `json:"path"`
					} `json:"files"`
				} `json:"storage"`
			} `json:"config"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(configMap.Data["config"]), &config))
	require.Len(t, config.Spec.Config.Storage.Files, 1)
	require.Equal(t, "/usr/local/bin/docker-credential-gcp", config.Spec.Config.Storage.Files[0].Path)
}

func TestBuild_InvalidGARRepository(t *testing.T) {
	manifests, err := Build(Input{GARQuayRepository: "us-central1-docker.pkg.dev/test-region-project/test-quay"})
	require.ErrorContains(t, err, "GAR repository must be projects/PROJECT/locations/LOCATION/repositories/REPOSITORY")
	require.Empty(t, manifests)
}
