#!/bin/sh
# Staging-suite fixture executable (goal: staging tests cover real team
# usage, lines 3 and 7). Test data only.
#
# The suite dispatches the agent that downloads this file from the fixture
# branch and asserts the run received the configured args and env: every arg
# is echoed on its own line between the markers, and the fixture env
# variables are printed, so both appear in the run's transcript.
set -eu
echo "ALCOVE-SUITE-EXEC-FIXTURE args-begin"
for arg in "$@"; do
  echo "ALCOVE-SUITE-EXEC-FIXTURE arg: $arg"
done
echo "ALCOVE-SUITE-EXEC-FIXTURE args-end"
echo "ALCOVE-SUITE-EXEC-FIXTURE env: ALCOVE_SUITE_FIXTURE_ENV=${ALCOVE_SUITE_FIXTURE_ENV:-<unset>}"
# Credential lines (goal line 4): the cred fixture maps a stored Bridge
# credential into ALCOVE_SUITE_STORED_CREDENTIAL and the k8s fixture a
# k8s-secret: reference into ALCOVE_SUITE_K8S_CREDENTIAL; each echoes what it
# received so the suite can assert the value reached the run. The values
# are suite-created dummy markers, never real secrets.
echo "ALCOVE-SUITE-EXEC-FIXTURE env: ALCOVE_SUITE_STORED_CREDENTIAL=${ALCOVE_SUITE_STORED_CREDENTIAL:-<unset>}"
echo "ALCOVE-SUITE-EXEC-FIXTURE env: ALCOVE_SUITE_K8S_CREDENTIAL=${ALCOVE_SUITE_K8S_CREDENTIAL:-<unset>}"
echo "ALCOVE-SUITE-EXEC-FIXTURE host=$(cat /etc/hostname)"
# Workflow step outputs: skiff-init reads /tmp/alcove-outputs.json after the
# executable exits and forwards the fields as the step's outputs, so the
# fixture workflow's draft-pr step consumes a real produced output.
printf '{"summary":"alcove-suite-exec-fixture ran with %d args"}\n' "$#" \
  > /tmp/alcove-outputs.json
echo "ALCOVE-SUITE-EXEC-FIXTURE done"
