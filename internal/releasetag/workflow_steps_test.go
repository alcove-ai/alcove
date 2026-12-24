package releasetag

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run the workflow's shell steps themselves — the exact scripts
// .github/workflows/release-tag.yml calls, unchanged — against a temporary
// git repository and the fake GitHub API. The fixture repo is made
// self-contained (go.mod, cmd/release-tag, internal/releasetag and the
// scripts copied in) so the scripts' `go run` works as it does on a runner.
//
// Cases: a decision with skip:false end to end (decide, wait-ci, tag), one
// with skip:true (decide only; the workflow's `if` gates the rest away), and
// a recovery, where the run stands on a commit newer than the stranded tag.

// repoRoot is this repository's root, found from this test file's location.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatalf("repo root %s has no go.mod: %v", dir, err)
	}
	return dir
}

// newScriptFixture returns a fixture whose repo also contains the module
// files the step scripts need, all committed.
func newScriptFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	root := repoRoot(t)
	for _, p := range []string{
		"go.mod",
		"cmd/release-tag/main.go",
		"internal/releasetag/client.go",
		"internal/releasetag/commands.go",
		"internal/releasetag/git.go",
		"internal/releasetag/releasetag.go",
		".github/scripts/release-ref-guard.sh",
		".github/scripts/release-tag-decide.sh",
		".github/scripts/release-tag-wait-ci.sh",
		".github/scripts/release-tag-recover.sh",
		".github/scripts/release-tag-tag.sh",
	} {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		if err := writeGitFile(f.dir, p, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{
		".github/scripts/release-ref-guard.sh",
		".github/scripts/release-tag-decide.sh",
		".github/scripts/release-tag-wait-ci.sh",
		".github/scripts/release-tag-recover.sh",
		".github/scripts/release-tag-tag.sh",
	} {
		if err := os.Chmod(filepath.Join(f.dir, s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Git(f.dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "commit", "-q", "-m", "module files"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	return f
}

// scriptEnv builds the GitHub-Actions-like environment for a step script.
// extra is appended last so tests can override.
func scriptEnv(t *testing.T, f *fixture, sha string, extra map[string]string) []string {
	t.Helper()
	out, err := os.CreateTemp("", "github-output")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(out.Name()) })
	env := os.Environ()
	env = append(env,
		"GITHUB_SHA="+sha,
		"GITHUB_OUTPUT="+out.Name(),
		"GITHUB_REPOSITORY=o/r",
		"GITHUB_API_URL="+f.remote.srv.URL,
		"GITHUB_TOKEN=t",
		"GOTOOLCHAIN=local",
	)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

func readOutputs(t *testing.T, env []string) map[string]string {
	t.Helper()
	var file string
	for _, e := range env {
		if strings.HasPrefix(e, "GITHUB_OUTPUT=") {
			file = strings.TrimPrefix(e, "GITHUB_OUTPUT=")
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.Index(line, "="); i > 0 {
			out[line[:i]] = line[i+1:]
		}
	}
	return out
}

func TestWorkflowStepsSkipFalse(t *testing.T) {
	f := newScriptFixture(t)
	sha := mustSha(t, f.dir)

	env := scriptEnv(t, f, sha, nil)
	runScriptEnv(t, f, "release-tag-decide.sh", env)
	outs := readOutputs(t, env)
	if outs["skip"] != "false" || outs["recover"] != "false" || outs["next"] != "v0.1.1" {
		t.Fatalf("want skip=false next=v0.1.1, got %v", outs)
	}

	// wait-ci: all required checks green.
	var runs []RunInfo
	for i, n := range RequiredChecks {
		runs = append(runs, mkRun(int64(200+i), n, "completed", "success", GitHubActionsAppID))
	}
	f.remote.mu.Lock()
	f.remote.checks = runs
	f.remote.mu.Unlock()
	env = scriptEnv(t, f, sha, nil)
	runScriptEnv(t, f, "release-tag-wait-ci.sh", env)

	// tag: a real push to the bare remote and a dispatch.
	env = scriptEnv(t, f, sha, map[string]string{
		"NEXT_TAG": outs["next"], "LAST_TAG": outs["last"], "MINOR": outs["minor"], "DRY_RUN": "false",
	})
	msg := runScriptEnv(t, f, "release-tag-tag.sh", env)
	if !strings.Contains(msg, "tagged v0.1.1") {
		t.Fatalf("want tagged v0.1.1, got %q", msg)
	}
	remoteTags, err := Git(f.bare, "tag", "-l")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(remoteTags, "v0.1.1") {
		t.Fatalf("tag missing on remote: %q", remoteTags)
	}
	if ds := f.remote.dispatches(); len(ds) != 1 || ds[0] != "v0.1.1" {
		t.Fatalf("want one dispatch of v0.1.1, got %v", ds)
	}
}

func TestWorkflowStepsSkipTrue(t *testing.T) {
	f := newScriptFixture(t)
	// A docs-only commit: skip=true, no version, and the workflow's `if`
	// keeps wait-ci and the tag job from running at all.
	env := scriptEnv(t, f, f.shaC, nil)
	runScriptEnv(t, f, "release-tag-decide.sh", env)
	outs := readOutputs(t, env)
	if outs["skip"] != "true" || outs["next"] != "" {
		t.Fatalf("want skip=true and empty next, got %v", outs)
	}
}

func TestWorkflowStepsRecovery(t *testing.T) {
	f := newScriptFixture(t)
	// The stranded tag points at an older commit; the run stands on the
	// new main head, as the real workflow does.
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.2.0"); err != nil {
		t.Fatal(err)
	}
	writeGitFile(f.dir, "newer.go", "package newer\n")
	if _, err := Git(f.dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "commit", "-q", "-m", "newer"); err != nil {
		t.Fatal(err)
	}
	sha := mustSha(t, f.dir)
	if _, err := Git(f.dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.mu.Unlock()

	env := scriptEnv(t, f, sha, nil)
	runScriptEnv(t, f, "release-tag-decide.sh", env)
	outs := readOutputs(t, env)
	// One decision carries both halves: recover the stranded v0.2.0 AND
	// decide the current commit, which changed code and gets v0.2.1.
	if outs["skip"] != "false" || outs["recover"] != "true" ||
		outs["recover_tag"] != "v0.2.0" || outs["next"] != "v0.2.1" || outs["last"] != "v0.2.0" {
		t.Fatalf("want recover v0.2.0 and next v0.2.1, got %v", outs)
	}

	// The recover step runs in the decide job, before wait-ci, so a red CI
	// on the new commit cannot strand the recovery.
	env = scriptEnv(t, f, sha, map[string]string{
		"RECOVER_TAG": outs["recover_tag"], "DRY_RUN": "false",
	})
	msg := runScriptEnv(t, f, "release-tag-recover.sh", env)
	if !strings.Contains(msg, "release started") {
		t.Fatalf("want release started, got %q", msg)
	}

	// wait-ci runs for the current commit (skip=false), then the tag job
	// tags v0.2.1.
	var runs []RunInfo
	for i, n := range RequiredChecks {
		runs = append(runs, mkRun(int64(300+i), n, "completed", "success", GitHubActionsAppID))
	}
	f.remote.mu.Lock()
	f.remote.checks = runs
	f.remote.mu.Unlock()
	env = scriptEnv(t, f, sha, nil)
	runScriptEnv(t, f, "release-tag-wait-ci.sh", env)

	env = scriptEnv(t, f, sha, map[string]string{
		"NEXT_TAG": outs["next"], "LAST_TAG": outs["last"], "MINOR": outs["minor"], "DRY_RUN": "false",
	})
	msg = runScriptEnv(t, f, "release-tag-tag.sh", env)
	if !strings.Contains(msg, "tagged v0.2.1") {
		t.Fatalf("want tagged v0.2.1, got %q", msg)
	}
	if ds := f.remote.dispatches(); len(ds) != 2 || ds[0] != "v0.2.0" || ds[1] != "v0.2.1" {
		t.Fatalf("want dispatches v0.2.0 then v0.2.1, got %v", ds)
	}
	remoteTags, err := Git(f.bare, "tag", "-l")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"v0.2.0", "v0.2.1"} {
		if !strings.Contains(remoteTags, want) {
			t.Fatalf("tag %s missing on remote: %q", want, remoteTags)
		}
	}
}

func TestWorkflowStepsRecoverOnlyDocsCommit(t *testing.T) {
	// A stranded tag with a docs-only commit on main: the recovery still
	// runs (skip=true would keep the tag job from running, so the recover
	// step must live in the decide job).
	f := newScriptFixture(t)
	// The stranded tag sits at main's head; the new commit changes only
	// docs, so it must not be tagged.
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", mustSha(t, f.dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.2.0"); err != nil {
		t.Fatal(err)
	}
	writeGitFile(f.dir, "docs/only.md", "docs\n")
	if _, err := Git(f.dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "commit", "-q", "-m", "docs"); err != nil {
		t.Fatal(err)
	}
	sha := mustSha(t, f.dir)
	if _, err := Git(f.dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.mu.Unlock()

	env := scriptEnv(t, f, sha, nil)
	runScriptEnv(t, f, "release-tag-decide.sh", env)
	outs := readOutputs(t, env)
	if outs["skip"] != "true" || outs["recover"] != "true" || outs["next"] != "" {
		t.Fatalf("want skip=true recover=true and no next, got %v", outs)
	}

	env = scriptEnv(t, f, sha, map[string]string{
		"RECOVER_TAG": outs["recover_tag"], "DRY_RUN": "false",
	})
	msg := runScriptEnv(t, f, "release-tag-recover.sh", env)
	if !strings.Contains(msg, "release started") {
		t.Fatalf("want the recovery to run despite skip=true, got %q", msg)
	}
	if ds := f.remote.dispatches(); len(ds) != 1 || ds[0] != "v0.2.0" {
		t.Fatalf("want one dispatch of v0.2.0, got %v", ds)
	}
	remoteTags, err := Git(f.bare, "tag", "-l")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(remoteTags, "v0.2.1") {
		t.Fatalf("a docs-only commit must not be tagged, got %q", remoteTags)
	}
}

func TestWorkflowStepsDecideWaitsForReleaseRun(t *testing.T) {
	// While the previous release is still building, a merge's decide step
	// waits for it instead of skipping; when the run finishes without a
	// release page the decision is recover.
	f := newScriptFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.2.0"); err != nil {
		t.Fatal(err)
	}
	writeGitFile(f.dir, "newer.go", "package newer\n")
	if _, err := Git(f.dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "commit", "-q", "-m", "newer"); err != nil {
		t.Fatal(err)
	}
	sha := mustSha(t, f.dir)
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.2.0"
	f.remote.runsExpireAfter = 1
	f.remote.mu.Unlock()

	oldTimeout, oldPoll := releaseWaitTimeout, releaseWaitPoll
	releaseWaitTimeout, releaseWaitPoll = time.Minute, 10*time.Millisecond
	t.Cleanup(func() { releaseWaitTimeout, releaseWaitPoll = oldTimeout, oldPoll })
	// The script runs a separate process, so shrink its wait there too.
	os.Setenv("RELEASE_TAG_WAIT_TIMEOUT", "1m")
	os.Setenv("RELEASE_TAG_WAIT_POLL", "10ms")
	t.Cleanup(func() { os.Unsetenv("RELEASE_TAG_WAIT_TIMEOUT"); os.Unsetenv("RELEASE_TAG_WAIT_POLL") })

	env := scriptEnv(t, f, sha, nil)
	if msg := runScriptEnv(t, f, "release-tag-decide.sh", env); !strings.Contains(msg, "recover") {
		t.Fatalf("expected a recover decision, got %q", msg)
	}
	outs := readOutputs(t, env)
	if outs["recover"] != "true" || outs["recover_tag"] != "v0.2.0" || outs["next"] != "v0.2.1" {
		t.Fatalf("want recover v0.2.0 and next v0.2.1, got %v", outs)
	}
}

func TestRefGuard(t *testing.T) {
	// The guard runs as a script so the test feeds it exactly what the
	// workflow feeds it. The regex must carry a single backslash before the
	// dot: a double one refuses every real tag, and a shell case pattern
	// would accept v1x.2.3.
	f := newScriptFixture(t)
	for _, good := range []string{"refs/tags/v0.63.6", "refs/tags/v1.2.3", "refs/tags/v10.20.30"} {
		env := scriptEnv(t, f, "x", map[string]string{"GITHUB_REF": good})
		runScriptEnv(t, f, "release-ref-guard.sh", env)
	}
	for _, bad := range []string{
		"refs/tags/v1x.2.3", "refs/tags/v0.63", "refs/tags/v0.63.6.7",
		"refs/tags/v0.63.6-rc1", "refs/heads/main", "refs/tags/main",
	} {
		env := scriptEnv(t, f, "x", map[string]string{"GITHUB_REF": bad})
		// Execute the path the way the workflow does (no "bash" prefix):
		// a script committed without the executable bit fails here too.
		cmd := exec.Command(".github/scripts/release-ref-guard.sh")
		cmd.Dir = f.dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("ref %q must be refused, output %q", bad, out)
		}
	}
}

func TestScriptsCommittedExecutable(t *testing.T) {
	// The workflow runs the scripts as paths, so they must carry the
	// executable bit in git; 100644 gives "Permission denied" on a runner.
	out, err := Git(repoRoot(t), "ls-files", "-s", ".github/scripts")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("no scripts listed from .github/scripts")
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "100755 ") {
			t.Fatalf("script not committed executable: %q", line)
		}
	}
}

func TestScriptStepsRunAfterCheckout(t *testing.T) {
	// A step that runs a repo script needs the script on the runner, so it
	// must come after actions/checkout in its job. Read the workflow as a
	// sequence, the way the runner does: for each step, ask what exists on
	// the runner at that moment.
	for _, wf := range []string{"release.yml", "release-tag.yml"} {
		b, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", wf))
		if err != nil {
			t.Fatal(err)
		}
		checkoutSeen := false
		for _, line := range strings.Split(string(b), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "runs-on:") {
				checkoutSeen = false // a new job starts
			}
			if strings.Contains(trimmed, "actions/checkout") {
				checkoutSeen = true
			}
			if strings.Contains(trimmed, "run: .github/scripts/") && !checkoutSeen {
				t.Fatalf("%s: step %q runs a repo script before checkout", wf, trimmed)
			}
		}
	}
}

func runScriptEnv(t *testing.T, f *fixture, script string, env []string) string {
	t.Helper()
	// Execute the path the way the workflow does: this fails on a script
	// without the executable bit, which "bash script" would hide.
	cmd := exec.Command(".github/scripts/" + script)
	cmd.Dir = f.dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", script, err, out)
	}
	return string(out)
}
