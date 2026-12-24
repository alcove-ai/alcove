#!/usr/bin/env bash
# The "Wait for CI to be green on the exact commit" step of the Release tag
# workflow. Only runs when the decide step did not skip.
# Tested by internal/releasetag/workflow_steps_test.go; keep the two in sync.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
go run ./cmd/release-tag wait-ci --sha "$GITHUB_SHA" "$@"
