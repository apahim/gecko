#!/usr/bin/env bash
set -euo pipefail

chart_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
repository=projects/platform-project/locations/us-central1/repositories/gcp-hcp-quay

render() {
	helm template test "$chart_dir" --set image.tag=test "$@"
}

expect_render_failure() {
	local expected=$1 output
	shift
	if output=$(render "$@" 2>&1); then
		echo "Expected chart render to fail: $expected" >&2
		exit 1
	fi
	grep -Fq -- "$expected" <<< "$output" || {
		printf 'Expected %s, got:\n%s\n' "$expected" "$output" >&2
		exit 1
	}
}

expect_render_failure "garQuayRepository must be set"
expect_render_failure "garQuayRepository must be a full projects/PROJECT/locations/LOCATION/repositories/REPO name" \
	--set-string garQuayRepository=us-central1-docker.pkg.dev/platform-project/gcp-hcp-quay

deployment=$(render --set-string garQuayRepository="$repository" --show-only templates/deployment.yaml)
grep -Fxq -- "            - --gar-quay-repository=$repository" <<< "$deployment"
echo 'NodePool GAR repository chart tests passed.'
