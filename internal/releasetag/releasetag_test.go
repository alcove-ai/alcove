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
	}
	irrelevant := []string{
		"docs/design/architecture.md",
		".github/workflows/ci.yml",
		"README.md",
		"docs/sub/deep/file.txt", // docs/ is whole-tree irrelevant
		"cmd/release-tag/main.go",
		"internal/releasetag/releasetag.go",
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
	d, err = Decide("v0.63.5", []string{"cmd/bridge/main.go"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if d.Skip || d.Next != "v0.64.0" {
		t.Fatalf("minor must release v0.64.0, got %+v", d)
	}
}

func TestEvaluateCI(t *testing.T) {
	green := func() []CIState {
		var out []CIState
		for _, n := range RequiredChecks {
			out = append(out, CIState{Name: n, Status: "completed", Conclusion: "success"})
		}
		return out
	}
	if err := EvaluateCI(green(), RequiredChecks); err != nil {
		t.Errorf("all green: got %v, want nil", err)
	}

	// A skipped suite is not a pass.
	st := green()
	st[1] = CIState{Name: RequiredChecks[1], Status: "completed", Conclusion: "skipped"}
	err := EvaluateCI(st, RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Errorf("skipped suite must fail, got %v", err)
	}

	// Missing and pending checks keep waiting.
	err = EvaluateCI(green()[:3], RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Errorf("missing check must wait, got %v", err)
	}
	st = green()
	st[2] = CIState{Name: RequiredChecks[2], Status: "in_progress"}
	err = EvaluateCI(st, RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "waiting") {
		t.Errorf("pending check must wait, got %v", err)
	}

	// Failure stops.
	st = green()
	st[0] = CIState{Name: RequiredChecks[0], Status: "completed", Conclusion: "failure"}
	err = EvaluateCI(st, RequiredChecks)
	if err == nil || !strings.Contains(err.Error(), "failure") {
		t.Errorf("failed check must error, got %v", err)
	}
}
