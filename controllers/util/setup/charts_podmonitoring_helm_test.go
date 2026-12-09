package setup_test

// This file shares renderChart and controllerCharts with the Phase 3 metrics
// port test and pins the D-01/D-02/D-06/D-07 GMP collection contract for every
// controller chart: one values-gated PodMonitoring per chart, selecting that
// chart's own pods on the named container port metrics, with one identical
// metricRelabeling keep rule.
//
// Prometheus relabel regexes are fully anchored, so the trailing .* inside the
// group is required: a bare prefix list would drop every series in production
// (Phase 2 finding). The HELM_BIN-gated tests skip under make test and in CI,
// so TestControllerKeepFilterRegex and TestPodMonitoringTemplateSource always
// run and pin the contract from the template sources without Helm.

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"sigs.k8s.io/yaml"
)

// controllerKeepFilterRegex is the one keep regex every controller
// PodMonitoring carries (D-05, D-06, D-07).
const controllerKeepFilterRegex = `^(?:(gecko_|replication_|controller_runtime_|workqueue_|rest_client_|go_|process_).*)$`

// podMonitoringGate is the required first line of every controller
// podmonitoring.yaml (D-02): nothing renders unless a region overlay opts in.
const podMonitoringGate = `{{- if .Values.podMonitoring.enabled }}`

// replicationEnabledSets are the values gecko-replication needs for its gated
// Deployment to render: they satisfy validateValues (renderChart already sets
// image.tag), so the app is enabled and the PodMonitoring gate can be tested
// against a real Deployment.
var replicationEnabledSets = []string{
	"enabled=true",
	"region=us-east1",
	"leaderRegion=us-east1",
	"leaderGeneration=1",
	"pubsub.topicProjectId=tp",
	"pubsub.subscriptionProjectId=sp",
	"pubsub.dataSubscription=ds",
	"pubsub.controlSubscription=cs",
	"identity.projectId=ip",
	"identity.accountId=replication-sa",
}

// podMonitoringChart is one chart under the PodMonitoring contract. sets are
// extra key=value values the chart needs for its Deployment to render. gate is
// the exact required first line of the chart's podmonitoring.yaml; empty means
// podMonitoringGate. literalSelector is non-nil for a chart whose Deployment
// hardcodes its selector lines instead of including <chart>.selectorLabels.
type podMonitoringChart struct {
	name            string
	sets            []string
	gate            string
	literalSelector []string
}

var podMonitoringCharts = []podMonitoringChart{
	{name: "gecko-hc"},
	{name: "gecko-nodepool"},
	{name: "gecko-version-sync"},
	{name: "gecko-control-plane-upgrade"},
	{name: "gecko-nodepool-vr-resolution"},
	{name: "gecko-nodepool-upgrade"},
	{name: "gecko-placement"},
	{name: "gecko-version-resolution"},
	{
		name: "gecko-replication",
		sets: replicationEnabledSets,
		gate: "{{- if and .Values.enabled .Values.podMonitoring.enabled }}",
		literalSelector: []string{
			"app.kubernetes.io/name: gecko-replication",
			"app.kubernetes.io/instance: {{ .Release.Name }}",
		},
	},
	{name: "gecko-gar-access"},
	{name: "gecko-slug"},
}

// podMonitoring is the strict shape of a controller PodMonitoring. Decoding
// with yaml.UnmarshalStrict makes any extra field (scheme, tls, namespace,
// targetLabels) a test failure.
type podMonitoring struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Endpoints []struct {
			Port             string `json:"port"`
			Interval         string `json:"interval"`
			MetricRelabeling []struct {
				Action       string   `json:"action"`
				Regex        string   `json:"regex"`
				SourceLabels []string `json:"sourceLabels"`
			} `json:"metricRelabeling"`
		} `json:"endpoints"`
	} `json:"spec"`
}

// docsOfKind returns the documents of a multi-document render whose top-level
// kind line is kind.
func docsOfKind(out []byte, kind string) [][]byte {
	kindLine := regexp.MustCompile(`(?m)^kind:\s*` + regexp.QuoteMeta(kind) + `\s*$`)
	var docs [][]byte
	for _, doc := range bytes.Split(out, []byte("\n---")) {
		if kindLine.Match(doc) {
			docs = append(docs, doc)
		}
	}
	return docs
}

func chartTemplatePath(chart, file string) string {
	return filepath.Join("..", "..", "..", "helm", "charts", chart, "templates", file)
}

// selectorHelperPattern matches a matchLabels: line directly followed by the
// chart's own selectorLabels include, so a PodMonitoring selector and a
// Deployment spec.selector rendered by the same helper of the same chart match
// the same pattern, and a stale prefix copied from another chart does not.
func selectorHelperPattern(chart string) *regexp.Regexp {
	include := regexp.QuoteMeta(`{{- include "` + chart + `.selectorLabels" . | nindent 6 }}`)
	return regexp.MustCompile(`matchLabels:[ \t]*\n[ \t]*` + include)
}

func TestControllerKeepFilterRegex(t *testing.T) {
	re := regexp.MustCompile(controllerKeepFilterRegex)

	keep := []string{
		"gecko_clusters",
		"gecko_nodepools_conditions",
		"gecko_version_sync_errors_total",
		"gecko_desire_write_duration_seconds_bucket",
		"replication_events_published_total",
		"controller_runtime_reconcile_total",
		"workqueue_depth",
		"rest_client_requests_total",
		"rest_client_request_duration_seconds_bucket",
		"go_goroutines",
		"process_cpu_seconds_total",
	}
	for _, name := range keep {
		assert.True(t, re.MatchString(name), "keep filter must retain %s", name)
	}

	drop := []string{
		"certwatcher_read_certificate_total",
		"leader_election_master_status",
		"kube_state_metrics_labels_total",
		"apiserver_request_total",
		"promhttp_metric_handler_requests_total",
		"my_gecko_metric",
		"gecko",
	}
	for _, name := range drop {
		assert.False(t, re.MatchString(name), "keep filter must drop %s", name)
	}

	// The regex is a hardcoded literal in every template, with no values
	// override, so a values typo can never widen collection (D-06).
	for _, c := range podMonitoringCharts {
		t.Run(c.name, func(t *testing.T) {
			content, err := os.ReadFile(chartTemplatePath(c.name, "podmonitoring.yaml"))
			require.NoError(t, err)
			text := string(content)
			assert.Equal(t, 1, strings.Count(text, "regex: "+controllerKeepFilterRegex+"\n"),
				"%s must carry the keep regex line exactly once", c.name)
			assert.Equal(t, 1, strings.Count(text, "regex:"),
				"%s must carry exactly one regex key", c.name)
		})
	}
}

// TestPodMonitoringTemplateSource pins the COLL-01 contract from the template
// and values sources with no Helm binary. CI and make test never set
// HELM_BIN, so this test is what makes a broken selector, name, port, gate or
// values default fail CI; the render tests prove the same contract on real
// Helm output locally.
func TestPodMonitoringTemplateSource(t *testing.T) {
	for _, c := range podMonitoringCharts {
		t.Run(c.name, func(t *testing.T) {
			chart := c.name
			pmBytes, err := os.ReadFile(chartTemplatePath(chart, "podmonitoring.yaml"))
			require.NoError(t, err)
			depBytes, err := os.ReadFile(chartTemplatePath(chart, "deployment.yaml"))
			require.NoError(t, err)
			valuesBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "helm", "charts", chart, "values.yaml"))
			require.NoError(t, err)
			pm, dep := string(pmBytes), string(depBytes)

			// (a) gate: nothing renders outside the values gate (D-02). A chart
			// whose Deployment is itself gated names its own dual gate (D-17).
			gate := podMonitoringGate
			if c.gate != "" {
				gate = c.gate
			}
			assert.True(t, strings.HasPrefix(pm, gate+"\n"),
				"podmonitoring.yaml must start with the gate line %s", gate)
			assert.True(t, strings.HasSuffix(strings.TrimSpace(pm), "{{- end }}"),
				"podmonitoring.yaml must end with the gate's end")

			// (b) name and labels equal the Deployment's (D-01).
			nameLine := `name: {{ include "` + chart + `.fullname" . }}`
			labelsInclude := `{{- include "` + chart + `.labels" . | nindent 4 }}`
			for file, src := range map[string]string{"podmonitoring.yaml": pm, "deployment.yaml": dep} {
				assert.Contains(t, src, nameLine, "%s name must use the chart fullname helper", file)
				assert.Contains(t, src, labelsInclude, "%s labels must use the chart labels helper", file)
			}

			// (c) selector comes from the same helper of the same chart.
			selector := selectorHelperPattern(chart)
			assert.True(t, selector.MatchString(pm), "PodMonitoring matchLabels must use %s.selectorLabels", chart)
			if c.literalSelector == nil {
				assert.True(t, selector.MatchString(dep), "Deployment matchLabels must use %s.selectorLabels", chart)
			} else {
				// CI-run drift check between two textually separate selector
				// definitions (D-17): the Deployment keeps a literal selector
				// because spec.selector is immutable, and the PodMonitoring
				// helper must render exactly those lines. The render-based
				// drift test needs HELM_BIN, which CI never sets.
				quoted := make([]string, len(c.literalSelector))
				for i, l := range c.literalSelector {
					quoted[i] = regexp.QuoteMeta(l)
				}
				literal := regexp.MustCompile(`matchLabels:[ \t]*\n[ \t]*` + strings.Join(quoted, `[ \t]*\n[ \t]*`) + `[ \t]*\n`)
				assert.True(t, literal.MatchString(dep),
					"Deployment matchLabels must list exactly %v directly under matchLabels:", c.literalSelector)

				helpersBytes, err := os.ReadFile(chartTemplatePath(chart, "_helpers.tpl"))
				require.NoError(t, err)
				var helperBody []string
				inDefine := false
				for _, raw := range strings.Split(string(helpersBytes), "\n") {
					line := strings.TrimSpace(raw)
					if !inDefine {
						inDefine = strings.Contains(line, `define "`+chart+`.selectorLabels"`)
						continue
					}
					if strings.HasPrefix(line, "{{- end") {
						break
					}
					if line != "" {
						helperBody = append(helperBody, line)
					}
				}
				assert.Equal(t, c.literalSelector, helperBody,
					"%s.selectorLabels must render the Deployment's literal selector", chart)
			}

			// (d) endpoint shape over non-comment lines (D-01, D-04, D-06).
			var portLines []string
			counts := map[string]int{}
			for _, raw := range strings.Split(pm, "\n") {
				line := strings.TrimSpace(raw)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if strings.HasPrefix(line, "- port:") || strings.HasPrefix(line, "port:") {
					portLines = append(portLines, line)
				}
				for _, forbidden := range []string{"scheme:", "tls:", "namespace:", "targetLabels:"} {
					assert.False(t, strings.HasPrefix(line, forbidden), "unexpected %q key: %s", forbidden, line)
				}
				counts[line]++
			}
			assert.Equal(t, []string{"- port: metrics"}, portLines)
			assert.Equal(t, 1, counts["interval: {{ .Values.podMonitoring.interval }}"])
			assert.Equal(t, 1, counts["- action: keep"])
			assert.Equal(t, 1, counts["sourceLabels: [__name__]"])

			// (e) the Deployment declares the target port (Phase 3 D-15).
			metricsPort := regexp.MustCompile(`(?m)^[ \t]*- name: metrics\n[ \t]*containerPort: 8080[ \t]*$`)
			assert.True(t, metricsPort.MatchString(dep), "Deployment must declare container port metrics on 8080")

			// (f) values default off, 30s interval (D-02, D-04).
			var values struct {
				PodMonitoring *struct {
					Enabled  bool   `json:"enabled"`
					Interval string `json:"interval"`
				} `json:"podMonitoring"`
			}
			require.NoError(t, yaml.Unmarshal(valuesBytes, &values))
			require.NotNil(t, values.PodMonitoring, "values.yaml must declare podMonitoring")
			assert.False(t, values.PodMonitoring.Enabled)
			assert.Equal(t, "30s", values.PodMonitoring.Interval)
		})
	}
}

func TestPodMonitoringAbsentByDefault(t *testing.T) {
	for _, c := range podMonitoringCharts {
		t.Run(c.name, func(t *testing.T) {
			out := renderChart(t, c.name, false, c.sets...)
			assert.Len(t, docsOfKind(out, "Deployment"), 1)
			assert.Empty(t, docsOfKind(out, "PodMonitoring"))
		})
	}

	// D-17: a gated app with collection on must not leave an orphan scrape
	// target when the app itself is disabled.
	t.Run("gecko-replication-app-disabled", func(t *testing.T) {
		out := renderChart(t, "gecko-replication", false, "podMonitoring.enabled=true")
		assert.Empty(t, docsOfKind(out, "PodMonitoring"))
		assert.Empty(t, docsOfKind(out, "Deployment"))
	})
}

func TestPodMonitoringContract(t *testing.T) {
	for _, c := range podMonitoringCharts {
		t.Run(c.name, func(t *testing.T) {
			sets := append(append([]string{}, c.sets...), "podMonitoring.enabled=true")
			out := renderChart(t, c.name, false, sets...)

			deps := docsOfKind(out, "Deployment")
			require.Len(t, deps, 1)
			var dep appsv1.Deployment
			require.NoError(t, yaml.UnmarshalStrict(deps[0], &dep))

			pms := docsOfKind(out, "PodMonitoring")
			require.Len(t, pms, 1)
			var pm podMonitoring
			require.NoError(t, yaml.UnmarshalStrict(pms[0], &pm))

			assert.Equal(t, "monitoring.googleapis.com/v1", pm.APIVersion)
			assert.Equal(t, "PodMonitoring", pm.Kind)
			assert.Equal(t, dep.Name, pm.Metadata.Name)
			assert.Equal(t, dep.Labels, pm.Metadata.Labels)

			require.NotNil(t, dep.Spec.Selector)
			assert.NotEmpty(t, pm.Spec.Selector.MatchLabels)
			assert.Equal(t, dep.Spec.Selector.MatchLabels, pm.Spec.Selector.MatchLabels)
			for k, v := range pm.Spec.Selector.MatchLabels {
				assert.Equal(t, v, dep.Spec.Template.Labels[k], "selector pair %s must be in the pod template labels", k)
			}

			require.Len(t, pm.Spec.Endpoints, 1)
			ep := pm.Spec.Endpoints[0]
			assert.Equal(t, "metrics", ep.Port)
			var targetPorts []string
			for _, container := range dep.Spec.Template.Spec.Containers {
				for _, p := range container.Ports {
					if p.ContainerPort == 8080 {
						targetPorts = append(targetPorts, p.Name)
					}
				}
			}
			assert.Contains(t, targetPorts, ep.Port)
			assert.Equal(t, "30s", ep.Interval)

			require.Len(t, ep.MetricRelabeling, 1)
			rule := ep.MetricRelabeling[0]
			assert.Equal(t, "keep", rule.Action)
			assert.Equal(t, []string{"__name__"}, rule.SourceLabels)
			assert.Equal(t, controllerKeepFilterRegex, rule.Regex)

			override := append(append([]string{}, sets...), "podMonitoring.interval=15s")
			var overridden podMonitoring
			overriddenDocs := docsOfKind(renderChart(t, c.name, false, override...), "PodMonitoring")
			require.Len(t, overriddenDocs, 1)
			require.NoError(t, yaml.UnmarshalStrict(overriddenDocs[0], &overridden))
			require.Len(t, overridden.Spec.Endpoints, 1)
			assert.Equal(t, "15s", overridden.Spec.Endpoints[0].Interval)
		})
	}
}

// TestNodePoolUpgradeNetworkPolicyMetrics pins D-16 on real Helm output:
// gecko-nodepool-upgrade is the only controller chart with a NetworkPolicy, on
// by default with no ingress, so enabling the PodMonitoring must admit exactly
// the metrics port and nothing else, and the default render must stay closed.
func TestNodePoolUpgradeNetworkPolicyMetrics(t *testing.T) {
	const chart = "gecko-nodepool-upgrade"

	decodePolicies := func(t *testing.T, out []byte) []networkingv1.NetworkPolicy {
		t.Helper()
		var policies []networkingv1.NetworkPolicy
		for _, doc := range docsOfKind(out, "NetworkPolicy") {
			var np networkingv1.NetworkPolicy
			require.NoError(t, yaml.UnmarshalStrict(doc, &np))
			policies = append(policies, np)
		}
		return policies
	}
	wantPolicyTypes := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}

	defaultOut := renderChart(t, chart, false)
	defaultPolicies := decodePolicies(t, defaultOut)
	require.Len(t, defaultPolicies, 1)
	defaultEgress := defaultPolicies[0].Spec.Egress

	t.Run("default", func(t *testing.T) {
		assert.Empty(t, defaultPolicies[0].Spec.Ingress, "default render must keep ingress denied")
		assert.Equal(t, wantPolicyTypes, defaultPolicies[0].Spec.PolicyTypes)
		assert.Empty(t, docsOfKind(defaultOut, "PodMonitoring"))
	})

	t.Run("monitoring-enabled", func(t *testing.T) {
		out := renderChart(t, chart, false, "podMonitoring.enabled=true")
		policies := decodePolicies(t, out)
		require.Len(t, policies, 1)
		spec := policies[0].Spec

		require.Len(t, spec.Ingress, 1)
		// The scrape is admitted only from the GMP collector: its namespace
		// (GKE managed collection runs in gke-gmp-system, the self-managed
		// operator in gmp-system) AND its pod label, in one peer. No ipBlock,
		// no namespace-only or pod-only peer.
		require.Len(t, spec.Ingress[0].From, 1, "exactly one peer: the GMP collector")
		peer := spec.Ingress[0].From[0]
		assert.Nil(t, peer.IPBlock)
		require.NotNil(t, peer.NamespaceSelector, "the peer must be restricted to the collector namespace")
		assert.Empty(t, peer.NamespaceSelector.MatchLabels)
		assert.Equal(t, []metav1.LabelSelectorRequirement{{
			Key:      "kubernetes.io/metadata.name",
			Operator: metav1.LabelSelectorOpIn,
			Values:   []string{"gke-gmp-system", "gmp-system"},
		}}, peer.NamespaceSelector.MatchExpressions)
		require.NotNil(t, peer.PodSelector, "the peer must be restricted to the collector pods")
		assert.Equal(t, map[string]string{"app.kubernetes.io/name": "collector"}, peer.PodSelector.MatchLabels)
		assert.Empty(t, peer.PodSelector.MatchExpressions)
		require.Len(t, spec.Ingress[0].Ports, 1)
		port := spec.Ingress[0].Ports[0]
		require.NotNil(t, port.Protocol)
		assert.Equal(t, corev1.ProtocolTCP, *port.Protocol)
		require.NotNil(t, port.Port)
		assert.Equal(t, intstr.FromInt32(8080), *port.Port)

		// The admitted port is the Deployment's metrics containerPort, the
		// scrape target of the PodMonitoring.
		deps := docsOfKind(out, "Deployment")
		require.Len(t, deps, 1)
		var dep appsv1.Deployment
		require.NoError(t, yaml.UnmarshalStrict(deps[0], &dep))
		var metricsPorts []int32
		for _, container := range dep.Spec.Template.Spec.Containers {
			for _, p := range container.Ports {
				if p.Name == "metrics" {
					metricsPorts = append(metricsPorts, p.ContainerPort)
				}
			}
		}
		assert.Equal(t, []int32{8080}, metricsPorts)

		assert.Equal(t, defaultEgress, spec.Egress, "enabling collection must not change egress")
		assert.Equal(t, wantPolicyTypes, spec.PolicyTypes)
		assert.Len(t, docsOfKind(out, "PodMonitoring"), 1)
	})

	t.Run("policy-disabled", func(t *testing.T) {
		out := renderChart(t, chart, false, "networkPolicy.enabled=false", "podMonitoring.enabled=true")
		assert.Empty(t, docsOfKind(out, "NetworkPolicy"))
		assert.Len(t, docsOfKind(out, "PodMonitoring"), 1)
	})
}

// TestNodePoolUpgradeNetworkPolicySource pins the D-16 rule from the template
// source with no Helm binary. CI never sets HELM_BIN, so this source check is
// what fails CI if the ingress rule widens, loses its podMonitoring gate or
// loses the deny-all else branch; TestNodePoolUpgradeNetworkPolicyMetrics proves
// the same on real Helm output locally.
func TestNodePoolUpgradeNetworkPolicySource(t *testing.T) {
	content, err := os.ReadFile(chartTemplatePath("gecko-nodepool-upgrade", "networkpolicy.yaml"))
	require.NoError(t, err)
	lines := strings.Split(string(content), "\n")
	require.NotEmpty(t, lines)
	assert.Equal(t, "{{- if .Values.networkPolicy.enabled }}", strings.TrimSpace(lines[0]))

	const (
		gate     = "{{- if .Values.podMonitoring.enabled }}"
		elseLine = "{{- else }}"
		endLine  = "{{- end }}"
	)
	trimmed := make([]string, len(lines))
	for i, l := range lines {
		trimmed[i] = strings.TrimSpace(l)
	}
	indexFrom := func(start int, want string) int {
		for i := start; i < len(trimmed); i++ {
			if trimmed[i] == want {
				return i
			}
		}
		return -1
	}
	count := 0
	for _, l := range trimmed {
		if l == gate {
			count++
		}
	}
	require.Equal(t, 1, count, "the file must carry the podMonitoring gate line exactly once")
	gateAt := indexFrom(0, gate)
	elseAt := indexFrom(gateAt+1, elseLine)
	require.Greater(t, elseAt, gateAt, "the gate must have an else branch")
	endAt := indexFrom(elseAt+1, endLine)
	require.Greater(t, endAt, elseAt, "the else branch must be closed")

	body := func(from, to int) []string {
		var out []string
		for _, l := range trimmed[from+1 : to] {
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			out = append(out, l)
		}
		return out
	}
	assert.Equal(t, []string{
		"ingress:",
		"- from:",
		"- namespaceSelector:",
		"matchExpressions:",
		"- key: kubernetes.io/metadata.name",
		"operator: In",
		"values:",
		"- gke-gmp-system",
		"- gmp-system",
		"podSelector:",
		"matchLabels:",
		"app.kubernetes.io/name: collector",
		"ports:",
		"- protocol: TCP",
		"port: 8080",
	}, body(gateAt, elseAt))
	assert.Equal(t, []string{"ingress: []"}, body(elseAt, endAt))

	for i, l := range trimmed {
		if i > gateAt && i < endAt {
			continue
		}
		assert.False(t, strings.HasPrefix(l, "ingress"), "line %d: ingress outside the gated span: %s", i+1, l)
	}
}

// TestPodMonitoringChartCoverage runs without Helm so CI fails when a new gecko
// chart ships without a PodMonitoring (D-03): the table, the gecko-* chart
// directories and the Phase 3 controller chart list plus gecko-replication must
// be the same set of eleven, with no duplicate table entries.
func TestPodMonitoringChartCoverage(t *testing.T) {
	seen := map[string]bool{}
	var tableNames []string
	for _, c := range podMonitoringCharts {
		require.False(t, seen[c.name], "podMonitoringCharts lists %s twice", c.name)
		seen[c.name] = true
		tableNames = append(tableNames, c.name)
	}

	dirs, err := filepath.Glob(filepath.Join("..", "..", "..", "helm", "charts", "gecko-*"))
	require.NoError(t, err)
	var dirNames []string
	for _, d := range dirs {
		dirNames = append(dirNames, filepath.Base(d))
	}

	// gecko-replication is excluded from controllerCharts because its
	// Deployment is values-gated, so it is added back here.
	expected := append(append([]string{}, controllerCharts...), "gecko-replication")

	assert.Len(t, tableNames, 11)
	assert.ElementsMatch(t, dirNames, tableNames, "every gecko-* chart directory needs a PodMonitoring table entry")
	assert.ElementsMatch(t, expected, tableNames)
}

// TestPodMonitoringUnique guards the shared gecko-system namespace: with
// collection on, every chart renders exactly one PodMonitoring, the eleven names
// are distinct, and each equals its own chart's Deployment name.
func TestPodMonitoringUnique(t *testing.T) {
	names := map[string]string{}
	for _, c := range podMonitoringCharts {
		sets := append(append([]string{}, c.sets...), "podMonitoring.enabled=true")
		out := renderChart(t, c.name, false, sets...)

		pms := docsOfKind(out, "PodMonitoring")
		require.Len(t, pms, 1, "%s must render exactly one PodMonitoring", c.name)
		var pm podMonitoring
		require.NoError(t, yaml.UnmarshalStrict(pms[0], &pm))

		deps := docsOfKind(out, "Deployment")
		require.Len(t, deps, 1)
		var dep appsv1.Deployment
		require.NoError(t, yaml.UnmarshalStrict(deps[0], &dep))
		assert.Equal(t, dep.Name, pm.Metadata.Name, "%s PodMonitoring must be named like its Deployment", c.name)

		if other, dup := names[pm.Metadata.Name]; dup {
			t.Errorf("PodMonitoring name %q is rendered by both %s and %s", pm.Metadata.Name, other, c.name)
		}
		names[pm.Metadata.Name] = c.name
	}
	assert.Len(t, names, len(podMonitoringCharts))
}
