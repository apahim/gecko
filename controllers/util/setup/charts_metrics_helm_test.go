package setup_test

// This test lives in package setup (D-17) because setup.NewManager owns the
// ctrl.Options whose Metrics field is left unset, so controller-runtime binds
// its default :8080, the port every controller chart must declare. The
// package imports no cmd package, so the chart test compiles and runs
// independently of controller changes.

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"sigs.k8s.io/yaml"
)

// controllerCharts lists the controller charts that must declare the metrics
// container port and tcpSocket probes. gecko-replication is excluded: it is
// the verbatim source of the block and its deployment is values-gated, so
// --show-only cannot render it with the shared minimal values.
var controllerCharts = []string{
	"gecko-hc",
	"gecko-nodepool",
	"gecko-version-sync",
	"gecko-control-plane-upgrade",
	"gecko-nodepool-upgrade",
	"gecko-nodepool-vr-resolution",
	"gecko-gar-access",
	"gecko-placement",
	"gecko-version-resolution",
	"gecko-slug",
}

// serviceKindLine matches a top-level `kind: Service` line exactly, so
// ServiceAccount documents do not trip the no-Service assertion.
var serviceKindLine = regexp.MustCompile(`(?m)^kind:\s*Service\s*$`)

// renderChart runs `helm template` for the named controller chart with the
// shared minimal values that satisfy every chart's required values (including
// gecko-placement's validateValues and the GAR repositories for
// gecko-gar-access and gecko-nodepool). Callers
// pass extra key=value overrides in sets; they are appended after the shared
// base values so they win.
func renderChart(t *testing.T, chart string, showOnly bool, sets ...string) []byte {
	t.Helper()
	helm := os.Getenv("HELM_BIN")
	if helm == "" {
		t.Skip("set HELM_BIN to run the local Helm packaging integration check")
	}
	args := []string{
		"template", "metrics-test",
		filepath.Join("..", "..", "..", "helm", "charts", chart),
		"--set", "image.tag=test",
		"--set-string", "garAccess.repository=projects/p/locations/l/repositories/r",
		"--set-string", "garQuayRepository=projects/p/locations/l/repositories/r",
		"--set", "secretManagerProject=p",
		"--set", "hcDnsDomains=example.com",
	}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	if showOnly {
		args = append(args, "--show-only", "templates/deployment.yaml")
	}
	// cmd.Output keeps helm warnings on stderr out of the YAML.
	out, err := exec.CommandContext(t.Context(), helm, args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("helm template %s: %v: %s", chart, err, exitErr.Stderr)
		}
		t.Fatalf("helm template %s: %v", chart, err)
	}
	return out
}

func TestControllerChartsExposeMetricsPortAndProbes(t *testing.T) {
	for _, chart := range controllerCharts {
		t.Run(chart, func(t *testing.T) {
			var dep appsv1.Deployment
			require.NoError(t, yaml.UnmarshalStrict(renderChart(t, chart, true), &dep))

			containers := dep.Spec.Template.Spec.Containers
			require.Len(t, containers, 1)
			c := containers[0]

			require.Len(t, c.Ports, 1)
			assert.Equal(t, "metrics", c.Ports[0].Name)
			assert.Equal(t, int32(8080), c.Ports[0].ContainerPort)

			metrics := intstr.FromString("metrics")

			require.NotNil(t, c.LivenessProbe)
			require.NotNil(t, c.LivenessProbe.TCPSocket)
			assert.Nil(t, c.LivenessProbe.HTTPGet)
			assert.Equal(t, metrics, c.LivenessProbe.TCPSocket.Port)
			assert.Equal(t, int32(15), c.LivenessProbe.InitialDelaySeconds)
			assert.Equal(t, int32(20), c.LivenessProbe.PeriodSeconds)

			require.NotNil(t, c.ReadinessProbe)
			require.NotNil(t, c.ReadinessProbe.TCPSocket)
			assert.Nil(t, c.ReadinessProbe.HTTPGet)
			assert.Equal(t, metrics, c.ReadinessProbe.TCPSocket.Port)
			assert.Equal(t, int32(0), c.ReadinessProbe.InitialDelaySeconds)
			assert.Equal(t, int32(10), c.ReadinessProbe.PeriodSeconds)

			// Declaring containerPort must not publish the port: no Service
			// document may appear anywhere in the full chart render.
			for _, doc := range bytes.Split(renderChart(t, chart, false), []byte("\n---")) {
				assert.False(t, serviceKindLine.Match(doc), "chart %s renders a Service document", chart)
			}
		})
	}
}
