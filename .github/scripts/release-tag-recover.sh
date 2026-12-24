#!/usr/bin/env bash
# The "Recover a stranded release" step of the Release tag workflow. Env it
# reads:
#   GITHUB_SHA     the commit this run stands on (not the tag's commit)
#   RECOVER_TAG    the stranded tag whose release must be dispatched
#   DRY_RUN        "true" prints what would happen and changes nothing
#   GITHUB_REPOSITORY, GITHUB_API_URL, GITHUB_TOKEN   the GitHub API
# Tested by internal/releasetag/workflow_steps_test.go; keep the two in sync.
#
# This step runs in the decide job, before wait-ci, on purpose: a red CI on
# the new commit must never strand the recovery of an older release.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
git config user.name "release-tag workflow"
git config user.email "alcove-bot@users.noreply.github.com"
args=(--sha "$GITHUB_SHA" --tag "$RECOVER_TAG" --recover)
if [ "$DRY_RUN" = "true" ]; then args+=(--dry-run); fi
go run ./cmd/release-tag tag "${args[@]}"
