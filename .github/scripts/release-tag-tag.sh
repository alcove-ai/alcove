#!/usr/bin/env bash
# The "Tag and start the release" step of the Release tag workflow. Env it
# reads:
#   GITHUB_SHA     the commit to tag
#   NEXT_TAG       the tag from the decide step
#   RECOVER        "true" when the decide step found a stranded tag
#   DRY_RUN        "true" prints what would happen and changes nothing
#   GITHUB_REPOSITORY, GITHUB_API_URL, GITHUB_TOKEN   the GitHub API
# Tested by internal/releasetag/workflow_steps_test.go; keep the two in sync.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
git config user.name "release-tag workflow"
git config user.email "alcove-bot@users.noreply.github.com"
args=(--sha "$GITHUB_SHA" --tag "$NEXT_TAG")
if [ "$RECOVER" = "true" ]; then args+=(--recover); fi
if [ "$DRY_RUN" = "true" ]; then args+=(--dry-run); fi
go run ./cmd/release-tag tag "${args[@]}"
