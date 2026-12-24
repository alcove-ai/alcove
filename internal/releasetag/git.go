package releasetag

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"
)

// Git runs a git command in dir and returns its trimmed stdout. Errors carry
// the command and stderr, because "malformed object name" style failures
// must be readable in a job log.
func Git(dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// newerTag reports whether a sorts as a newer version than b.
func newerTag(a, b string) bool {
	ma, na, pa, ea := ParseVersion(a)
	mb, nb, pb, eb := ParseVersion(b)
	if ea != nil || eb != nil {
		return a > b // best effort for non-semantic tags
	}
	switch {
	case ma != mb:
		return ma > mb
	case na != nb:
		return na > nb
	default:
		return pa > pb
	}
}

// sortTags sorts newest first.
func sortTags(tags []string) {
	sort.SliceStable(tags, func(i, j int) bool { return newerTag(tags[i], tags[j]) })
}

// TagsAt returns the tags pointing at a commit, newest version first.
// --points-at takes the next argument as its value, so the sha comes
// straight after it and the sort happens here, not in git.
func TagsAt(dir, sha string) ([]string, error) {
	out, err := Git(dir, "tag", "--points-at", sha)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	tags := strings.Split(out, "\n")
	sortTags(tags)
	return tags, nil
}

// LatestTag returns the newest v* tag, or "" when there is none.
func LatestTag(dir string) (string, error) {
	out, err := Git(dir, "tag", "-l", "v*")
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", nil
	}
	tags := strings.Split(out, "\n")
	sortTags(tags)
	return tags[0], nil
}

// ChangedFiles lists the files changed between two refs.
func ChangedFiles(dir, from, to string) ([]string, error) {
	out, err := Git(dir, "diff", "--name-only", from, to)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// RevList lists the commits in from..to, oldest first.
func RevList(dir, from, to string) ([]string, error) {
	out, err := Git(dir, "rev-list", "--reverse", from+".."+to)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}
