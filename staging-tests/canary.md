# The production canary

Goal 11 criterion 8: right after each production release goes live, the
promoter runs a canary that publishes to the throwaway test project, reads
back what arrived, cleans up, and reports pass or fail by name; a failure
holds the next release until it is fixed forward.

## Why a canary at all

The staging suite proves most of the product on staging, but publishing to
GitLab can only be proven where the internal GitLab is reachable, and that
is production. The canary runs the two GitLab checks there, against the
install the team actually uses, immediately after every production release.

## Shape

The canary is the staging suite's gitlab-publish and workflow-run checks run
against production, not a new test design:

- `canary.sh` is run by the promoter's existing suite runner, cloned from
  the release tag, with the production install as its target and a test
  login of its own. Its checks always decide: there is no report-only mode,
  because the canary exists to stop the next release when publishing
  breaks.
- The fixture set under `fixtures/canary/.alcove` is the staging GitLab
  fixture subset and nothing else: the GitLab agent, its workflow, and the
  repo group. The schedule, timeout and failure fixtures stay off it, so
  syncing the canary fixture branch to production brings no schedules and
  no extra load. The files are byte-copies of the staging ones and a test
  pins that, so the two sets cannot drift apart quietly.
- The canary's team on the production install owns only these definitions,
  one plain test user, and the same throwaway GitLab test project the
  staging suite uses (same token, no new token). The promoter passes the
  login and the GitLab settings from its own config entry; the values never
  appear in this repository.

## What a run does

Health and version first, then sign in as the test user, sweep leftovers of
earlier runs (marker-tagged branches and open merge requests, closed, never
deleted), then:

1. gitlab-publish: dispatch the fixture agent by name, wait for its
   terminal state, read the project back and find the marker commit, delete
   the run.
2. workflow-run: start the fixture workflow with a direct run, assert the
   agent step's output was passed on and the bridge action opened the draft
   merge request, close the merge request, delete the marker branch, cancel
   a stuck run, delete the run.

Cleanup runs on the failure path too, and failed runs print masked detail
lines (recorded state, exit code, transcript and proxy log tails) before
they are deleted, the same FAIL-DETAIL shape the staging suite uses.

## Failure

A failed check is a production hold through the promoter's existing
machinery: the release status names the failed check, the next release
waits behind the hold, and the fix goes forward through the normal review
path. Nothing rolls back by itself.

## The hold and the fix

A canary hold must let the fix through, or it can never be lifted: if a
release really broke publishing, the canary can only turn green once the
fix is live, and the fix is itself the next release. So the hold uses the
promoter's existing one-line unhold: it names the fix release, that
release alone is let through (once it is green on staging, like every
release), its own canary runs as part of its promotion, and a green
canary clears the hold. Every other release keeps waiting and follows
once the hold is gone. The unhold line is a promoter change like any
other and carries an approver's line.

The `canary_rerun` line covers the other case: re-running the canary for
a release that is already live (an outage, not a broken release), so a
hold from a blip clears without cutting a new version.

## A restart in the middle

The canary's result is written to the release state only when a run
finishes: a pass is recorded when the canary exits 0, a failure after its
one retry. A promoter restart during the canary run or during the retry
pause finds no recorded result and starts the canary again from the
beginning; it is never taken as passed or failed from a partial run, the
same rule the staging suite already follows after a restart.
