#!/usr/bin/env bash
# Tests for staging-tests/run.sh against a fake Bridge, run in CI. Serves
# canned health responses with python3's http server and checks that run.sh
# passes a healthy install on the right version and fails everything else.

set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(mktemp -d)"
mkdir -p "$root/api/v1"
port="$(( 18000 + RANDOM % 20000 ))"
( cd "$root" && exec python3 -m http.server "$port" --bind 127.0.0.1 >/dev/null 2>&1 ) &
server=$!
trap 'kill $server 2>/dev/null; rm -rf "$root"' EXIT

for _ in $(seq 1 50); do
  curl -s -o /dev/null "http://127.0.0.1:$port/api/v1/health" && break
  sleep 0.1
done

failures=0

# The drill marker's path is an environment variable so these tests can
# point it somewhere other than the repo root: on a branch that carries
# .staging-drill, the default path would make every pass case here fail.
no_drill="$root/no-drill-marker"
drill="$root/drill-marker"

check() { # name expected(0=pass) body version [marker]
  local name="$1" want="$2" body="$3" version="$4" marker="${5:-$no_drill}" got
  printf '%s' "$body" > "$root/api/v1/health"
  ALCOVE_TARGET_URL="http://127.0.0.1:$port" \
    ALCOVE_EXPECTED_VERSION="$version" \
    ALCOVE_DRILL_MARKER="$marker" \
    bash "$here/run.sh" > "$root/out" 2>&1
  got=$?
  if [ "$got" != "$want" ]; then
    echo "FAIL $name: run.sh exited $got, want $want"
    sed 's/^/    /' "$root/out"
    failures=$(( failures + 1 ))
  else
    echo "ok   $name"
  fi
}

healthy='{"status":"healthy","runtime":"kubernetes","db":true,"version":"9.9.9"}'

check "healthy on the right version" 0 "$healthy" "9.9.9"
check "wrong version" 1 "$healthy" "9.9.8"
check "degraded database" 1 '{"status":"degraded","runtime":"kubernetes","db":false,"version":"9.9.9"}' "9.9.9"
check "unhealthy status" 1 '{"status":"unhealthy","runtime":"kubernetes","db":true,"version":"9.9.9"}' "9.9.9"
check "garbage body" 1 'not json at all' "9.9.9"

# The staging-stop drill: with the marker present the suite must fail, and
# only after the health and version checks passed, so a drill failure is
# never mistaken for an unhealthy install. Without the marker the very same
# input passes.
touch "$drill"
check "drill marker fails the suite" 1 "$healthy" "9.9.9" "$drill"
grep -q "PASS: healthy on 9.9.9" "$root/out" \
  || { echo "FAIL drill marker: health and version checks did not pass first"; failures=$(( failures + 1 )); }
grep -q "deliberate staging-stop drill" "$root/out" \
  || { echo "FAIL drill marker: suite output does not name the drill"; failures=$(( failures + 1 )); }
check "no drill marker passes" 0 "$healthy" "9.9.9"

# An unreachable endpoint must fail too.
ALCOVE_TARGET_URL="http://127.0.0.1:1" ALCOVE_EXPECTED_VERSION="9.9.9" \
  bash "$here/run.sh" > "$root/out" 2>&1 \
  && { echo "FAIL unreachable: run.sh exited 0, want 1"; failures=$(( failures + 1 )); } \
  || echo "ok   unreachable"

if [ "$failures" != 0 ]; then
  echo "$failures staging test(s) failed"
  exit 1
fi
echo "staging suite tests: all green"
