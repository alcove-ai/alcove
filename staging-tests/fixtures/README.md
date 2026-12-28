# Staging-suite fixtures

Test data for the staging suite's schedule checks (the "lines 1 and 2" of the
staging-coverage goal). Everything here is throwaway fixture material, tagged
with the suite's name, and owned by the suite: nothing in this directory is a
real agent.

## The fixture agent repository

The staging Bridge only schedules agents that come from an agent repository
it syncs, so the suite needs one it owns. The fixture lives on a dedicated
branch of this repository — public, so the staging test user needs no
credential to clone it, and carrying nothing but the fixture (the default
branch's own `.alcove/` content is never touched):

- repository: `https://github.com/alcove-ai/alcove`
- branch (the whole fixture repo): `staging-suite-fixture`

The branch carries exactly the `.alcove/agents/` directory from this folder
(and nothing else), so what the Bridge clones and syncs is only the fixture.
The syncer clones with `--depth=1 --branch`, so the branch's history does not
travel with it.

## Pushing the fixture branch

Only maintainers of the suite push the branch; the suite itself never writes
to it. From the root of this repository:

```bash
git fetch origin
git worktree add -B staging-suite-fixture ../wt-suite-fixture origin/staging-suite-fixture 2>/dev/null \
  || git worktree add --orphan -B staging-suite-fixture ../wt-suite-fixture
rm -rf ../wt-suite-fixture/.alcove
cp -r staging-tests/fixtures/.alcove ../wt-suite-fixture/
git -C ../wt-suite-fixture add -A
git -C ../wt-suite-fixture commit -m "staging suite: refresh fixture agents" --allow-empty
git -C ../wt-suite-fixture push origin staging-suite-fixture
```

The orphan form is used the first time; afterwards the fetch form updates the
existing branch. A person or bot with push access to this repository runs
this; the staging Bridge and the suite only read from it.

## What the suite does with it

The suite attaches the fixture repository to the staging test user's agent
repos (marker-named entry `alcove-suite-fixture`, with `ref:
staging-suite-fixture`), waits for the Bridge's syncer to create the schedule,
and then proves:

1. the schedule fires by itself, inside its slot plus slack, exactly once
   per slot, with the run completing on a real pod (the pod-hostname proof);
2. across releases, every expected slot inside the judged window — the last
   hour, or since the last verified slot when that is more recent, and never
   anything from before this version's own deploy — produced exactly one
   run, none missed, none doubled, including a run that was in progress
   while the Bridge pod was replaced and finished with its result. The
   release's own deploy slots are waited for and judged by that release's
   suite run itself, as soon as each slot's count is final (its start plus
   the dispatch slack), not left to be forgiven by the next release.

The fixture fires every five minutes and each run sleeps 330 seconds (past
its slot), so consecutive runs overlap and one is always in flight: every
Bridge replacement crosses one, the release-crossing check can require it
(it fails when no run was in flight), and there is never a gap with nothing
running that a good release could land in. One minute cannot work with the
Bridge's scheduler: it ticks
every 60 s from whenever the Bridge started, so a run lands up to a tick
into its slot and any restart moves the phase — a one-minute slot would fail
the on-time check about half the time. The suite's slack (default 150 s)
covers one tick plus a restart. The attachment is deliberate and permanent
between runs: the schedule must live across releases for check 2 to have
anything to count. The suite prunes its own finished fixture runs in bulk
once they are verified or older than the judged window, so the install
carries only a short while of fixture history at any time.

The checks run only when the suite is given the fixture settings:

```
ALCOVE_SUITE_FIXTURE_REPO_URL   repository the fixture branch lives in
ALCOVE_SUITE_FIXTURE_REPO_REF   the fixture branch (default: staging-suite-fixture)
ALCOVE_SUITE_FIXTURE_SLOT       slot length in seconds (default: 300)
ALCOVE_SUITE_FIXTURE_TIMEOUT    the fixture run's timeout (default: 480)
ALCOVE_SUITE_STATE_FILE         path for the schedule-survival state
ALCOVE_SUITE_JUDGE_WINDOW       how far back slots are judged (default: 3600)
ALCOVE_SUITE_DEPLOYED_AT        epoch the runner deployed this version
                                (required: the walk judges only slots from
                                the one before this deploy onward, and the
                                release-crossing check uses it as its
                                boundary; without it check 2 is SKIPped)
```

Without them the schedule checks are SKIPped (not failed), so releases keep
flowing in the window before the fixture settings reach the promoter.

## The full fixture set

The schedule checks (lines 1 and 2) use `agents/staging-suite-schedule.yml`
above. The remaining fixture files serve the suite's later checks; they carry
no schedules, so nothing fires on its own until the suite dispatches it:

- `agents/staging-suite-exec.yml` -- line 3 (downloaded executable, args and
  environment). The executable is a raw file on this same fixture branch
  (`executables/receiver.sh`), not a release asset: skiff-init downloads any
  https URL with plain curl and no auth headers, so a raw file needs no
  release machinery and no credential. The receiver echoes every arg and the
  marker environment variable, and writes `/tmp/alcove-outputs.json` so a
  later workflow's agent step can produce a real `summary` output (that
  workflow arrives with the line 6 GitLab fixture, not here).
- `agents/staging-suite-timeout.yml` -- line 9 (sleeps 300 s against a 60 s
  timeout; the partial transcript still carries the start marker).
- `agents/staging-suite-fail.yml` -- line 9 (exits 7).
- `agents/staging-suite-outbound.yml` -- line 5 (direct_outbound fetch of a
  public file, prints the HTTP status).
- `agents/staging-suite-prompt.yml` -- line 8 (prompt agent in a public dev
  container image with the fixture repo group checked out; needs a model
  provider credential at run time).
- `repo-groups/staging-suite-fixture-group.yml` -- line 8 (checks out
  alcove-ai/alcove-tests, the project's public test-fixture repository; never
  a team repository).

The line 7 workflow is deliberately absent: its agent step pushes a branch
to the throwaway GitLab project from line 6 and its bridge step opens the
draft merge request from that branch, so it arrives together with the line 6
fixture, tested against the fake Bridge, rather than targeting GitHub (where
`create-merge-request` needs a branch that exists and the suite holds no
write access anyway).

Everything uses the `alcove-suite-` marker prefix (agent names) or
`ALCOVE-SUITE-` transcript markers, so the suite -- and anyone reading the
install -- can tell fixture data from real data at a glance.

`internal/bridge/staging_fixture_test.go` parses every fixture with the same
parsers the syncer uses and pins these properties, so a fixture that would
fail to sync never reaches the branch.
