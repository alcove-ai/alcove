// Package releasetag holds the release-tag workflow's deciding logic:
// which commit gets a release, what the next version is, and when CI on a
// commit counts as green. It is pure code with tests on purpose; a dry run
// on main exercises the easy paths and none of these.
package releasetag

import (
	"fmt"
	"strconv"
	"strings"
)

// RequiredChecks are the CI jobs that must be green on the exact commit
// before it is tagged. Only "success" counts: a skipped suite is not a pass.
var RequiredChecks = []string{
	"check",
	"functional-tests-podman",
	"functional-tests-k8s",
	"dev-container-tests",
}

// Decision is what the decide step concludes about a commit.
type Decision struct {
	// Skip is true when this commit must not be tagged.
	Skip bool `json:"skip"`
	// Recover is true when the commit is already tagged but its release
	// never started (a run cancelled between tag push and dispatch). The
	// tag job then dispatches the release without re-deciding.
	Recover bool `json:"recover,omitempty"`
	// Reason explains a skip (or an empty release reason).
	Reason string `json:"reason,omitempty"`
	// Next is the version to tag (v-prefixed), set when Skip is false.
	Next string `json:"next,omitempty"`
	// Last is the release tag this commit follows.
	Last string `json:"last,omitempty"`
	// Minor is true when a merged pull request asked for a minor bump.
	Minor bool `json:"minor,omitempty"`
}

// ParseVersion turns "v0.63.5" into (0, 63, 5).
func ParseVersion(tag string) (major, minor, patch int, err error) {
	if !strings.HasPrefix(tag, "v") {
		return 0, 0, 0, fmt.Errorf("tag %q is not v-prefixed", tag)
	}
	parts := strings.Split(tag[1:], ".")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("tag %q is not major.minor.patch", tag)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" || (len(p) > 1 && p[0] == '0') {
			return 0, 0, 0, fmt.Errorf("tag %q has bad component %q", tag, p)
		}
		switch i {
		case 0:
			major = n
		case 1:
			minor = n
		case 2:
			patch = n
		}
	}
	return major, minor, patch, nil
}

// NextVersion computes the next tag from the last one. Minor bumps reset the
// patch counter.
func NextVersion(lastTag string, minor bool) (string, error) {
	major, mn, patch, err := ParseVersion(lastTag)
	if err != nil {
		return "", err
	}
	if minor {
		return fmt.Sprintf("v%d.%d.0", major, mn+1), nil
	}
	return fmt.Sprintf("v%d.%d.%d", major, mn, patch+1), nil
}

// ReleaseRelevant reports whether a changed file can ship in a release.
// Docs, workflows, markdown and this tool itself ship nothing.
func ReleaseRelevant(file string) bool {
	if strings.HasPrefix(file, "docs/") || strings.HasPrefix(file, ".github/") {
		return false
	}
	if strings.HasSuffix(file, ".md") {
		return false
	}
	if strings.HasPrefix(file, "cmd/release-tag/") || strings.HasPrefix(file, "internal/releasetag/") {
		return false
	}
	return true
}

// AnyReleaseRelevant is the decide rule for a whole diff: no relevant file,
// no release.
func AnyReleaseRelevant(files []string) bool {
	for _, f := range files {
		if ReleaseRelevant(f) {
			return true
		}
	}
	return false
}

// Decide puts the rules together for one commit.
func Decide(lastTag string, changedFiles []string, minor bool) (Decision, error) {
	if lastTag == "" {
		return Decision{}, fmt.Errorf("no previous release tag to version from")
	}
	if !AnyReleaseRelevant(changedFiles) {
		return Decision{Skip: true, Reason: "only docs/CI changes since " + lastTag, Last: lastTag}, nil
	}
	next, err := NextVersion(lastTag, minor)
	if err != nil {
		return Decision{}, err
	}
	return Decision{Next: next, Last: lastTag, Minor: minor}, nil
}

// CIState is the conclusion of one check run on a commit.
type CIState struct {
	Name       string
	Status     string // queued, in_progress, completed
	Conclusion string // success, failure, skipped, ...
}

// EvaluateCI decides whether the required checks on a commit are green.
// Missing and pending checks mean "keep waiting". Any completed check whose
// conclusion is not success — including skipped — is a hard no: a skipped
// functional suite on main means CI never really ran.
func EvaluateCI(states []CIState, required []string) error {
	byName := map[string]CIState{}
	for _, s := range states {
		// Keep the newest run per name (re-runs append).
		byName[s.Name] = s
	}
	var missing, pending, bad []string
	for _, name := range required {
		s, ok := byName[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		switch {
		case s.Status != "completed":
			pending = append(pending, name)
		case s.Conclusion != "success":
			bad = append(bad, name+"("+s.Conclusion+")")
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("CI is not green: %s; no release", strings.Join(bad, " "))
	}
	if len(pending) > 0 || len(missing) > 0 {
		both := append(missing, pending...)
		return fmt.Errorf("waiting for %s", strings.Join(both, " "))
	}
	return nil
}
