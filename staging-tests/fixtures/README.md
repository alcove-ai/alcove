# Staging-suite fixtures

Test data for the staging suite's schedule checks (the "lines 1 and 2" of the
staging-coverage goal). Everything here is throwaway fixture material, tagged
with the suite's name, and owned by the suite: nothing in this directory is a
real agent.

## The fixture agent repository

The staging Bridge only schedules agents that come from an agent repository
it syncs, so the suite needs one it owns. To avoid creating a new GitHub
repository, the fixture lives on a dedicated branch of the public goals
repository, which contains no `.alcove/` content of its own:

- repository: `https://github.com/alcove-ai/alcove-goals`
- branch (the whole fixture repo): `suite-fixtures`

The branch carries exactly the `.alcove/agents/` directory from this folder
(and nothing else), so what the Bridge clones and syncs is only the fixture.

## Pushing the fixture branch

Only maintainers of the suite push the branch; the suite itself never writes
to it. From the root of this repository:

```bash
git fetch origin
git worktree add -B suite-fixtures ../wt-suite-fixtures origin/suite-fixtures 2>/dev/null \
  || git worktree add --orphan -B suite-fixtures ../wt-suite-fixtures
rm -rf ../wt-suite-fixtures/.alcove
cp -r staging-tests/fixtures/.alcove ../wt-suite-fixtures/
git -C ../wt-suite-fixtures add -A
git -C ../wt-suite-fixtures commit -m "staging suite: refresh fixture agents" --allow-empty
git -C ../wt-suite-fixtures push origin suite-fixtures
```

The orphan form is used the first time; afterwards the fetch form updates
the existing branch. A person or bot with push access to the goals
repository runs this; the staging Bridge and the suite only read from it.

## What the suite does with it

The suite attaches the fixture repository to the staging test user's agent
repos (marker-named entry `alcove-suite-fixture`, with `ref:
suite-fixtures`), waits for the Bridge's syncer to create the schedule, and
then proves:

1. the schedule fires by itself, inside its slot plus slack, exactly once
   per slot, with the run completing on a real pod (the pod-hostname proof);
2. across releases, every expected slot since the last check produced
   exactly one run — none missed, none doubled — including a run that was
   in progress while the Bridge pod was replaced.

The attachment is deliberate and permanent between runs: the schedule must
live across releases for check 2 to have something to count. The suite
prunes its own completed fixture runs once a newer run has verified them,
so the install carries only a few minutes of fixture history at any time.

The checks run only when the suite is given the fixture settings:

```
ALCOVE_SUITE_FIXTURE_REPO_URL   repository the fixture branch lives in
ALCOVE_SUITE_FIXTURE_REPO_REF   the fixture branch (default: suite-fixtures)
ALCOVE_SUITE_FIXTURE_SLOT       slot length in seconds (default: 120)
ALCOVE_SUITE_STATE_FILE         path for the schedule-survival state
```

Without them the schedule checks are SKIPped (not failed), so releases keep
flowing in the window before the fixture settings reach the promoter.
