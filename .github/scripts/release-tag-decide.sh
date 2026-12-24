#!/usr/bin/env bash
# The "Decide what to release" step of the Release tag workflow, as a script
# so tests can run exactly what the workflow runs. Env it reads:
#   GITHUB_SHA          the commit to decide about
#   GITHUB_OUTPUT       Actions output file (a temp file in tests)
#   GITHUB_REPOSITORY, GITHUB_API_URL, GITHUB_TOKEN   the GitHub API
# Tested by internal/releasetag/workflow_steps_test.go; keep the two in sync.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
go run ./cmd/release-tag decide --sha "$GITHUB_SHA" | tee decision.json
jq -e . decision.json > /dev/null
# `.skip // empty` cannot be used here: jq's // treats false like null, so a
# skip:false decision would print nothing and fail this check. Require the
# key to exist and be a boolean instead.
jq -e '(.skip | type) == "boolean"' decision.json > /dev/null
echo "skip=$(jq -r .skip decision.json)" >> "$GITHUB_OUTPUT"
echo "recover=$(jq -r '.recover // false' decision.json)" >> "$GITHUB_OUTPUT"
echo "next=$(jq -r 'if .skip then "" else .next end' decision.json)" >> "$GITHUB_OUTPUT"
cat decision.json
