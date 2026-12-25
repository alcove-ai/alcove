#!/usr/bin/env bash
# The staging suite, first version. Two checks: staging is healthy, and it
# runs exactly the promoted version. No login; the health endpoint answers
# without one.
#
# Contract: ALCOVE_TARGET_URL is the install's base URL (no trailing slash),
# ALCOVE_EXPECTED_VERSION is the version without the v (e.g. 0.63.6).
# Exit 0 = pass, 1 = fail. Only bash, curl and coreutils are needed, so the
# runner image stays small.

set -uo pipefail

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

[ -n "${ALCOVE_TARGET_URL:-}" ] || fail "ALCOVE_TARGET_URL not set"
[ -n "${ALCOVE_EXPECTED_VERSION:-}" ] || fail "ALCOVE_EXPECTED_VERSION not set"

url="${ALCOVE_TARGET_URL%/}/api/v1/health"
bodyfile="$(mktemp)"
trap 'rm -f "$bodyfile"' EXIT

code="$(curl -sS --max-time 30 -o "$bodyfile" -w '%{http_code}' "$url")" \
  || fail "health endpoint unreachable: $url"

body="$(cat "$bodyfile")"
[ "$code" = "200" ] || fail "health status $code, want 200: $body"
echo "$body" | grep -q '"status":"healthy"' || fail "install not healthy: $body"
echo "$body" | grep -q '"db":true' || fail "database not up: $body"
echo "$body" | grep -q "\"version\":\"$ALCOVE_EXPECTED_VERSION\"" \
  || fail "wrong version: $body (want $ALCOVE_EXPECTED_VERSION)"

echo "PASS: healthy on $ALCOVE_EXPECTED_VERSION"

# The staging-stop drill (goal 2, real run 2): a marker file at the release
# tag fails the suite on purpose, after the real checks above passed, so the
# promoter's stop path runs without breaking the install. The marker's path
# comes from the environment so the suite's own tests can point it at a
# fixture instead of the repo root; unset, it is the root file, which is how
# the promoter's real run sees it.
drill_marker="${ALCOVE_DRILL_MARKER:-.staging-drill}"
if [ -e "$drill_marker" ]; then
  fail "deliberate staging-stop drill: $drill_marker present (goal 2, real run 2)"
fi
