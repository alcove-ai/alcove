#!/usr/bin/env bash
# Prints the exact command line the staging suite's task runs inside the
# task image (alcove-skiff-base), given the run's marker. run.sh dispatches
# the printed line as the task, and CI runs the same line in the image the
# release ships and checks the output (see the ci.yml task-command step):
# the image has no `hostname` binary, so the line reads /etc/hostname —
# which the runtime fills with the task pod's name.
#
# The printed line must print "<marker> host=<hostname>" and exit 0.
marker="${1:?usage: task-command.sh MARKER}"
printf "printf '%%s host=%%s\\\\n' '%s' \"\$(cat /etc/hostname)\"" "$marker"
