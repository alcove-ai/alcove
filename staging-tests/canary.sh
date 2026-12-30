#!/usr/bin/env bash
# The production canary (goal 11 criterion 8, staging-tests/canary.md).
#
# The promoter's suite runner invokes this instead of run.sh right after a
# production release goes live: same runner, same clone at the release tag,
# ALCOVE_TARGET_URL pointing at the production install, ALCOVE_EXPECTED_VERSION
# the released version, and the canary test login in the same
# ALCOVE_STAGING_TEST_USERNAME/PASSWORD variables (the runner is target
# agnostic). There is no report-only mode here: the canary decides, so a
# failed check holds the next release.
#
# Status: skeleton. The check bodies come from run.sh's gitlab-publish and
# workflow-run (the staging suite keeps its own copies); until they are
# wired in this exits 1 with a visible line, so no promoter run can mistake
# the canary for green.
set -euo pipefail

printf 'REPORT: canary checks: not implemented yet (gitlab-publish, workflow-run)\n'
exit 1
