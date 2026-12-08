package manifest

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

//go:embed assets/docker-credential-gcp
var credentialHelper []byte

var garRepositoryName = regexp.MustCompile(`^projects/([a-z0-9-]+)/locations/([a-z0-9-]+)/repositories/([a-z0-9._-]+)$`)

// ValidateGARQuayRepository checks the required GAR resource name used for worker Quay mirrors.
func ValidateGARQuayRepository(repository string) error {
	_, _, _, err := parseGARQuayRepository(repository)
	return err
}

func parseGARQuayRepository(repository string) (project, location, name string, err error) {
	if repository == "" {
		return "", "", "", errors.New("GAR repository must be set")
	}
	parts := garRepositoryName.FindStringSubmatch(repository)
	if parts == nil {
		return "", "", "", errors.New("GAR repository must be projects/PROJECT/locations/LOCATION/repositories/REPOSITORY")
	}
	return parts[1], parts[2], parts[3], nil
}

// credentialHelperConfig installs the worker credential helper and GAR mirror configuration.
func credentialHelperConfig(namespace, nodePoolName, garQuayRepository string) (*corev1.ConfigMap, error) {
	mirrorFiles, err := garMirrorFiles(garQuayRepository)
	if err != nil {
		return nil, err
	}
	files := append([]map[string]any{workerFile("/usr/local/bin/docker-credential-gcp", 0o755, credentialHelper)}, mirrorFiles...)

	machineConfig := map[string]any{
		"apiVersion": "machineconfiguration.openshift.io/v1",
		"kind":       "MachineConfig",
		"metadata": map[string]any{
			"name":   "gcp-worker-credential-helper",
			"labels": map[string]string{"machineconfiguration.openshift.io/role": "worker"},
		},
		"spec": map[string]any{"config": map[string]any{
			"ignition": map[string]string{"version": "3.2.0"},
			"storage":  map[string]any{"files": files},
		}},
	}
	config, err := json.Marshal(machineConfig)
	if err != nil {
		return nil, fmt.Errorf("marshal credential helper MachineConfig: %w", err)
	}

	// Give each pool its own stable ConfigMap so its transport group can delete it independently.
	hash := sha256.Sum256([]byte(nodePoolName))
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("gcp-worker-credential-helper-%x", hash[:12]),
			Namespace: namespace,
		},
		Data: map[string]string{"config": string(config)},
	}, nil
}

func workerFile(path string, mode int, contents []byte) map[string]any {
	return map[string]any{
		"path":      path,
		"mode":      mode,
		"overwrite": true,
		"user":      map[string]string{"name": "root"},
		"group":     map[string]string{"name": "root"},
		"contents":  map[string]string{"source": "data:;base64," + base64.StdEncoding.EncodeToString(contents)},
	}
}

func garMirrorFiles(repository string) ([]map[string]any, error) {
	project, location, name, err := parseGARQuayRepository(repository)
	if err != nil {
		return nil, err
	}
	host := location + "-docker.pkg.dev"
	mirror := fmt.Sprintf("%s/%s/%s/openshift-release-dev", host, project, name)

	// Podman and CRI-O share this worker drop-in. Keep existing auth-file
	// credentials first, and block the Quay source only for this namespace.
	registries := fmt.Sprintf(`credential-helpers = ["containers-auth.json", "gar-quay"]

[[registry]]
prefix = "quay.io/openshift-release-dev"
location = "quay.io/openshift-release-dev"
blocked = true

[[registry.mirror]]
location = %q
`, mirror)
	wrapper := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$#" -ne 1 ] || [ "$1" != get ]; then
    exit 1
fi
IFS= read -r registry || :
if [ "$registry" != %q ]; then
    printf 'credentials not found in native keychain\n'
    exit 1
fi
/usr/bin/logger -t gar-quay "Looking up worker VM credentials for $registry" 2>/dev/null || :
exec /usr/local/bin/docker-credential-gcp get
`, host)
	path := []byte("[Service]\nEnvironment=\"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\"\n")
	return []map[string]any{
		workerFile("/etc/containers/registries.conf.d/95-gar-quay.conf", 0o644, []byte(registries)),
		workerFile("/usr/local/bin/docker-credential-gar-quay", 0o755, []byte(wrapper)),
		workerFile("/etc/systemd/system/machine-config-daemon-pull.service.d/95-gar-quay.conf", 0o644, path),
		workerFile("/etc/systemd/system/crio.service.d/95-gar-quay.conf", 0o644, path),
	}, nil
}
