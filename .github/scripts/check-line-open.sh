#!/usr/bin/env bash
# Required check for the merge queue: the promoter's line must be open.
#
# The promoter (in the hosted agents deployment) writes the line state as
# commit statuses on main, posted by hosted-pulp-bot — an identity
# alcove-dev does not hold. This check verifies who posted each status,
# not just its name and value, and fails closed: a missing status, a
# status from anyone else, or an API error all fail.
#
# Statuses on main's head, by hosted-pulp-bot:
#   alcove-line       success, "open"
#                     failure, "stopped at <tag> on <short sha> since <UTC time>"
#   alcove-production success, "production at <tag>"
#                     failure, "behind: production <tag or none>, newest <tag>"
#
# Rules:
#   - Line open: queued commits merge. If the change adds a database
#     migration, production must also be at the newest good release
#     (alcove-production success), because a catch-up after a stop could
#     otherwise skip a migration into a database that is behind.
#   - Line stopped: the only thing that merges is the fix for the stopped
#     release: a pull request approved by hosted-pulp-bot with an approval
#     whose body carries a whole line "line-fix: <tag>" naming the stopped
#     release, submitted after the stop time recorded in the line status's
#     "since <UTC time>", on the pull request's current head. An ordinary
#     approval, whoever it is from, does not open the line. A line-fix
#     approval also covers a migration of its own.
#
# Runs only on merge_group events; a plain pull request has no queue entry
# to gate. The workflow passes the merge queue's own values, because the
# queued commit is a merge commit GitHub created for the queue — its sha
# differs from the pull request's head, so reviews are never compared
# against it:
#   MG_HEAD_SHA   github.event.merge_group.head_sha  (the queued merge
#                  commit; only the migration diff uses it)
#   MG_BASE_SHA   github.event.merge_group.base_sha  (main when queued)
#   MG_PR         the pull request number, parsed from head_ref, which is
#                  a full ref: refs/heads/gh-readonly-queue/main/pr-<n>-<sha>
# A merge can change main's head a moment before this runs, and the
# promoter posts the line status on its next tick, so a missing status is
# retried for a few minutes before the check fails. Self-tests override
# GH_API, LINE_MAIN_SHA and the repo dir, and shrink the retry loop.

# -e: a failed API call inside a command substitution (api_all) must end
# the whole check, not leave the caller parsing the failure message as JSON.
set -euo pipefail

repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY not set}"
head_sha="${MG_HEAD_SHA:?MG_HEAD_SHA not set (not a merge queue run)}"
base_sha="${MG_BASE_SHA:?MG_BASE_SHA not set (not a merge queue run)}"
pr="${MG_PR:?MG_PR not set (not a merge queue run)}"
bot="hosted-pulp-bot"
# How long to wait for the promoter's status on a fresh main head.
wait_seconds="${LINE_WAIT_SECONDS:-360}"
retry_delay="${LINE_RETRY_DELAY:-30}"

fail() {
  echo "FAIL line check: $*"
  exit 1
}

# api <path>: one GitHub REST call. Overridable for tests; every error
# fails the check rather than counting as empty.
api() {
  local out
  if [ -n "${GH_API:-}" ]; then
    if ! out="$("$GH_API" "$1" 2>/dev/null)"; then
      fail "GitHub API call failed: $1"
    fi
  else
    if ! out="$(gh api "$1" 2>/dev/null)"; then
      fail "GitHub API call failed: $1"
    fi
  fi
  printf '%s' "$out"
}

# api_all <path>: every page of a list endpoint, concatenated. Statuses
# and reviews both paginate at 100; stopping at page one would let a
# line-fix or a forged status hide on page two.
api_all() {
  local path="$1" page out all
  all="[]"
  page=1
  while :; do
    out="$(api "$path?per_page=100&page=$page")"
    if ! jq -e 'type == "array"' >/dev/null <<<"$out"; then
      fail "expected an array from $path"
    fi
    all="$(jq -c --argjson acc "$all" --argjson page "$out" '$acc + $page' <<<"$all")"
    if [ "$(jq 'length' <<<"$out")" -lt 100 ]; then
      break
    fi
    page=$((page + 1))
  done
  printf '%s' "$all"
}

# status_of <json> <context>: the {state, description} of the newest
# status with that context posted by $bot, or empty when the context has
# no such status. Other creators are ignored, never trusted: the combined
# endpoint returns every creator's statuses under one context name.
status_of() {
  local json="$1" context="$2"
  printf '%s' "$json" | jq -c --arg c "$context" --arg b "$bot" '
    map(select(.context == $c and .creator.login == $b))
    | max_by(.updated_at)
    | select(. != null)
    | {state, description}
  '
}

# fetch origin and read main's head; the line state lives there, not on
# the queued commit. Runs from the repository root (the workflow's
# working directory); the git commands below all operate on it.
git fetch -q origin main || fail "git fetch origin main failed"
main_head="${LINE_MAIN_SHA:-$(git rev-parse origin/main)}"

# Wait for the promoter's statuses: right after a merge, main's head has
# none until the promoter's next tick.
statuses=""
deadline=$(( $(date +%s) + wait_seconds ))
while :; do
  statuses="$(api_all "repos/$repo/commits/$main_head/statuses")"
  if [ -n "$(status_of "$statuses" alcove-line)" ]; then
    break
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    fail "no alcove-line status by $bot on $main_head"
  fi
  sleep "$retry_delay"
done
line="$(status_of "$statuses" alcove-line)"
line_state="$(jq -r .state <<<"$line")"
line_desc="$(jq -r .description <<<"$line")"

# pr_head is set by line_fix_allowed for the final message: the head the
# approval must sit on, which is the pull request's, never the queued
# merge commit.
pr_head=""
line_fix_allowed() { # stopped_tag stop_time
  local stopped="$1" stop="$2" reviews review body when commit
  # The queued commit is a merge commit GitHub created for the queue; its
  # sha differs from the pull request's head. The approval must sit on the
  # pull request's current head, read live, and reviews name the sha they
  # were left on — never the queued merge commit.
  pr_head="$(jq -r .head.sha <<<"$(api "repos/$repo/pulls/$pr")")"
  [ -n "$pr_head" ] || fail "pull request $pr has no head"
  if [ "$stop" = "unknown" ]; then
    # No recorded stop time: nothing can be proven newer than it.
    return 1
  fi
  reviews="$(api_all "repos/$repo/pulls/$pr/reviews")"
  while IFS= read -r review; do
    body="$(jq -r .body <<<"$review")"
    when="$(jq -r .submitted_at <<<"$review")"
    commit="$(jq -r .commit_id <<<"$review")"
    # Whole-line match: "line-fix: v0.63.6" must not also match v0.63.60.
    if grep -qx "line-fix: $stopped" <<<"$body" \
      && [ "$(jq -r .user.login <<<"$review")" = "$bot" ] \
      && [ "$(jq -r .state <<<"$review")" = "APPROVED" ] \
      && [ "$when" \> "$stop" ] \
      && [ "$commit" = "$pr_head" ]; then
      return 0
    fi
  done < <(jq -c '.[]' <<<"$reviews" 2>/dev/null)
  return 1
}

# adds_migration: whether the queued change adds a file under
# internal/bridge/migrations/. base_sha and head_sha are the merge
# group's own ends of the change; the queued commit is a merge commit
# whose first parent is not necessarily main. A failed diff fails the
# check: a git error must never pass as "nothing changed".
adds_migration() {
  local out rc
  out="$(git diff --no-renames --name-only --diff-filter=A \
    "$base_sha" "$head_sha" -- internal/bridge/migrations/ 2>/dev/null)" || rc=$?
  [ "${rc:-0}" -eq 0 ] || fail "git diff $base_sha..$head_sha failed"
  [ -n "$out" ]
}

if [ "$line_state" = "success" ]; then
  # Line open: a migration may merge only when production is current.
  if adds_migration; then
    prod="$(status_of "$statuses" alcove-production)"
    [ -n "$prod" ] || fail "change adds a migration and there is no alcove-production status by $bot on $main_head"
    [ "$(jq -r .state <<<"$prod")" = "success" ] \
      || fail "change adds a migration while production is behind ($(jq -r .description <<<"$prod"))"
  fi
  echo "ok   line open"
  exit 0
fi

# Line stopped: only a line-fix for the stopped release passes.
stopped_tag="$(jq -r 'try (.description | capture("stopped at (?<tag>v[0-9][^ ]*)").tag) // ""' <<<"$line")"
[ -n "$stopped_tag" ] || fail "line stopped but the status names no tag: $line_desc"
stop_time="$(jq -r 'try (.description | capture("since (?<t>[0-9][^ ]*Z)").t) // "unknown"' <<<"$line")"
if line_fix_allowed "$stopped_tag" "$stop_time"; then
  echo "ok   line stopped at $stopped_tag; approved line-fix on head $pr_head"
  exit 0
fi
fail "line stopped at $stopped_tag; no line-fix approval on head $pr_head"
