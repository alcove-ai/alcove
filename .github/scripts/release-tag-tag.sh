#!/usr/bin/env bash
# The "Tag and start the release" step of the Release tag workflow. Env it
# reads:
#   GITHUB_SHA     the commit to tag
#   NEXT_TAG       the tag from the decide step
#   LAST_TAG       the latest tag the decided version was based on
#   MINOR          "true" when the decided version was a minor bump
#   DRY_RUN        "true" prints what would happen and changes nothing
#   GITHUB_REPOSITORY, GITHUB_API_URL, GITHUB_TOKEN   the GitHub API
# Tested by internal/releasetag/workflow_steps_test.go; keep the two in sync.
#
# LAST_TAG and MINOR let the command work the version out again: another run
# may have tagged a version between decide and tag, and this merge must still
# get a release instead of failing on a taken name.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
git config user.name "release-tag workflow"
git config user.email "alcove-bot@users.noreply.github.com"
args=(--sha "$GITHUB_SHA" --tag "$NEXT_TAG" --last "$LAST_TAG")
if [ "$MINOR" = "true" ]; then args+=(--minor); fi
if [ "$DRY_RUN" = "true" ]; then args+=(--dry-run); fi
go run ./cmd/release-tag tag "${args[@]}"
