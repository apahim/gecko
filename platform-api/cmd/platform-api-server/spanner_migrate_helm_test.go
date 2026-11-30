package main

import (
	"os"
	"strings"
	"testing"
)

// The Spanner DDL migration Job follows the API image: any image bump
// recreates the Force=true,Replace=true Job and re-runs the migration code
// shipped with that image, so the migration runner can never be older than
// the API server. The ensure-style DDL is create-if-missing — it skips
// tables, indexes and change streams that already exist — so additive
// changes to existing DDL still require explicit migration handling. There
// is no separately pinned migration image (GCP-1506): the replay costs a
// few no-op admin RPCs, while an independent pin let the Job silently keep
// running an older image than the API server.
func TestSpannerMigrateJobHelmRendering(t *testing.T) {
	want, err := os.ReadFile("testdata/spanner-migrate-job-golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	spannerSets := []string{
		"spanner.enabled=true",
		"spanner.projectId=test-project",
		"spanner.instanceId=test-instance",
	}
	golden := helmTemplateOutput(t, wifChartPath, spannerSets, "templates/spanner-migrate-job.yaml")
	if golden != string(want) {
		t.Fatal("default migration Job rendering drifted from the reviewed golden output")
	}
	apiBump := helmTemplateOutput(t, wifChartPath, append(spannerSets,
		"image.tag=deadbee",
		"wifConfigTemplates.enabled=true",
	), "templates/spanner-migrate-job.yaml")
	if apiBump == string(want) {
		t.Fatal("API image bump did not change the rendered migration Job")
	}
	if !strings.Contains(apiBump, "gecko-platform-api-server:deadbee") {
		t.Fatal("migration Job does not follow the API image")
	}
	deployment := helmTemplateOutput(t, wifChartPath, append(spannerSets,
		"image.tag=deadbee",
	), "templates/deployment.yaml")
	if !strings.Contains(deployment, "gecko-platform-api-server:deadbee") {
		t.Fatal("API deployment does not use the requested image")
	}
}
