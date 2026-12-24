#!/usr/bin/env bash
# The "Refuse anything but a v* tag ref" step of the Release workflow, as a
# script so tests can run exactly what the workflow runs. Env it reads:
#   GITHUB_REF   the ref the workflow runs on
# Tested by internal/releasetag/workflow_steps_test.go; keep the two in sync.
#
# The regex must be written with a single backslash before the dot: inside
# [[ =~ ]] bash takes the pattern as-is, so "\\." means a literal backslash
# followed by any character and refuses every real tag like v0.63.6.
set -euo pipefail
if ! [[ "$GITHUB_REF" =~ ^refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "::error::release.yml must run on a vX.Y.Z tag ref, got $GITHUB_REF"
  exit 1
fi
