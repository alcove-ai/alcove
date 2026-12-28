package releasetag

import (
	"strings"
	"testing"
)

func TestNextVersion(t *testing.T) {
	cases := []struct {
		last  string
		minor bool
		want  string
		err   bool
	}{
		{"v0.63.5", false, "v0.63.6", false},
		{"v0.63.5", true, "v0.64.0", false},
		{"v1.2.9", false, "v1.2.10", false},
		{"v1.2.9", true, "v1.3.0", false},
		{"0.63.5", false, "", true},
		{"v0.63", false, "", true},
		{"v0.63.x", false, "", true},
		{"v0.63.05", false, "", true},
	}
	for _, c := range cases {
		got, err := NextVersion(c.last, c.minor)
		if c.err {
			if err == nil {
				t.Errorf("NextVersion(%q, %v) = %q, want error", c.last, c.minor, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NextVersion(%q, %v): %v", c.last, c.minor, err)
			continue
		}
		if got != c.want {
			t.Errorf("NextVersion(%q, %v) = %q, want %q", c.last, c.minor, got, c.want)
		}
	}
}

func TestReleaseRelevant(t *testing.T) {
	relevant := []string{
		"cmd/bridge/main.go",
		"internal/foo/bar.go",
		"build/Containerfile.bridge",
		"README.md.changed",
		// the promoter runs the staging suite on every release, so a
		// staging-tests change ships with one
		"staging-tests/run.sh",
		"staging-tests/test.sh",
	}
	irrelevant := []string{
		"docs/design/architecture.md",
		".github/workflows/ci.yml",
		"README.md",
		"docs/sub/deep/file.txt", // docs/ is whole-tree irrelevant
		"cmd/release-tag/main.go",
		"internal/releasetag/releasetag.go",
		"scripts/test-line-open-check.sh", // no scripts/ file ships in an image
		"CODEOWNERS",
	}
	for _, f := range relevant {
		if !ReleaseRelevant(f) {
			t.Errorf("ReleaseRelevant(%q) = false, want true", f)
		}
	}
	for _, f := range irrelevant {
		if ReleaseRelevant(f) {
			t.Errorf("ReleaseRelevant(%q) = true, want false", f)
		}
	}
}

func TestDecideSkipsDocsOnly(t *testing.T) {
	d, err := Decide("v0.63.5", []string{"docs/a.md", ".github/workflows/ci.yml"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Skip {
		t.Fatalf("docs-only diff must skip, got %+v", d)
	}
	d, err = Decide("v0.63.5", []string{"docs/a.md", "cmd/bridge/main.go"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.Skip || d.Next != "v0.63.6" {
		t.Fatalf("code diff must release v0.63.6, got %+v", d)
	}
	d, err = Decide("v0.63.5", []string{"staging-tests/run.sh", "CODEOWNERS"}, false)
	if err != nil {
		t.Fatal(err)
	}
	// staging-tests changes reach staging only through a release, so a
	// staging-tests diff must cut one: the suite that runs on staging is
	// the one the release carries.
	if d.Skip || d.Next != "v0.63.6" {
		t.Fatalf("staging-tests diff must release v0.63.6, got %+v", d)
	}
	d, err = Decide("v0.63.5", []string{"docs/a.md", "CODEOWNERS"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Skip {
		t.Fatalf("docs/CODEOWNERS-only diff must skip, got %+v", d)
	}
	d, err = Decide("v0.63.5", []string{"cmd/bridge/main.go"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if d.Skip || d.Next != "v0.64.0" {
		t.Fatalf("minor must release v0.64.0, got %+v", d)
	}
}

func mkRun(id int64, name, status, conclusion string, app int64) RunInfo {
	var r RunInfo
	r.ID, r.Name, r.Status, r.Conclusion = id, name, status, conclusion
	r.App.ID = app
	return r
}

func greenRuns() []RunInfo {
	var out []RunInfo
	for i, n := range RequiredChecks {
		out = append(out, mkRun(int64(100+i), n, "completed", "success", GitHubActionsAppID))
	}
	return out
}

func TestEvaluateCIRuns(t *testing.T) {
	if err := EvaluateCIRuns(greenRuns(), RequiredChecks); err != nil {
		t.Errorf("all green: got %v, want nil", err)
	}

	// A skipped suite is not a pass.
	st := greenRuns()
	st[1] = mkRun(101, RequiredChecks[1], "completed", "skipped", GitHubActionsAppID)
	err := EvaluateCIRuns(st, RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Errorf("skipped suite must fail, got %v", err)
	}

	// Missing and pending checks keep waiting.
	err = EvaluateCIRuns(greenRuns()[:3], RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Errorf("missing check must wait, got %v", err)
	}
	st = greenRuns()
	st[2] = mkRun(102, RequiredChecks[2], "in_progress", "", GitHubActionsAppID)
	err = EvaluateCIRuns(st, RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Errorf("pending check must wait, got %v", err)
	}

	// Failure stops.
	st = greenRuns()
	st[0] = mkRun(100, RequiredChecks[0], "completed", "failure", GitHubActionsAppID)
	err = EvaluateCIRuns(st, RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "failure") {
		t.Errorf("failed check must error, got %v", err)
	}
}

func TestEvaluateCINewestRunWins(t *testing.T) {
	// A failed run then a green rerun: newest (highest id) decides, in
	// either API order. Check runs come back newest first.
	failedThenGreen := []RunInfo{
		mkRun(2, "check", "completed", "success", GitHubActionsAppID),
		mkRun(1, "check", "completed", "failure", GitHubActionsAppID),
		mkRun(4, "functional-tests-podman", "completed", "success", GitHubActionsAppID),
		mkRun(3, "functional-tests-podman", "completed", "success", GitHubActionsAppID),
		mkRun(6, "functional-tests-k8s", "completed", "success", GitHubActionsAppID),
		mkRun(5, "functional-tests-k8s", "completed", "failure", GitHubActionsAppID),
		mkRun(8, "dev-container-tests", "completed", "success", GitHubActionsAppID),
		mkRun(7, "dev-container-tests", "completed", "success", GitHubActionsAppID),
	}
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		runs := shuffle(failedThenGreen, order[0] != 0)
		if err := EvaluateCIRuns(runs, RequiredChecks); err != nil {
			t.Errorf("newest run must win (swap=%v): %v", order[0] != 0, err)
		}
	}

	// Green then failed rerun: the failure decides.
	greenThenFailed := []RunInfo{
		mkRun(2, "check", "completed", "failure", GitHubActionsAppID),
		mkRun(1, "check", "completed", "success", GitHubActionsAppID),
	}
	err := EvaluateCIRuns(greenThenFailed, []string{"check"})
	if err == nil || !strings.Contains(err.Error(), "failure") {
		t.Errorf("newest failed run must decide, got %v", err)
	}

	// Runs from another app do not count, whatever their name.
	onlyOtherApp := []RunInfo{mkRun(1, "check", "completed", "success", 99999)}
	err = EvaluateCIRuns(onlyOtherApp, []string{"check"})
	if err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Errorf("non-Actions run must not count, got %v", err)
	}
}

func shuffle(runs []RunInfo, swap bool) []RunInfo {
	out := append([]RunInfo(nil), runs...)
	if swap {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out
}
