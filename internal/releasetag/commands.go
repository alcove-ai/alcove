package releasetag

import (
	"fmt"
	"strings"
	"time"
)

// DecideCommit puts the decide rule together for one commit:
//   - the latest tag's release may be missing (a run cancelled between tag
//     push and dispatch): recover it, whatever main points at now, unless a
//     release run is already queued or in progress on it;
//   - a tagged commit with its release in place releases nothing;
//   - docs/CI-only changes release nothing;
//   - the next version is the next patch, or the next minor when any pull
//     request merged since the last tag carries release-minor.
func DecideCommit(c *Client, dir, sha string) (Decision, error) {
	last, err := LatestTag(dir)
	if err != nil {
		return Decision{}, err
	}
	if last == "" {
		return Decision{}, fmt.Errorf("no previous release tag to version from")
	}

	hasRelease, err := c.GetRelease(last)
	if err != nil {
		return Decision{}, err
	}
	if !hasRelease {
		active, err := c.ReleaseRunActive(last)
		if err != nil {
			return Decision{}, err
		}
		if active {
			return Decision{Skip: true,
				Reason: "release for " + last + " is still running"}, nil
		}
		return Decision{Recover: true, Next: last,
			Reason: "tag " + last + " has no release and none is running: recovering"}, nil
	}

	// This commit is already tagged: nothing to do.
	tagsAt, err := TagsAt(dir, sha)
	if err != nil {
		return Decision{}, err
	}
	if len(tagsAt) > 0 {
		return Decision{Skip: true, Reason: "already tagged: " + tagsAt[0]}, nil
	}

	files, err := ChangedFiles(dir, last, sha)
	if err != nil {
		return Decision{}, err
	}

	minor := false
	commits, err := RevList(dir, last, sha)
	if err != nil {
		return Decision{}, err
	}
	for _, commit := range commits {
		labels, err := c.PullRequestLabels(commit)
		if err != nil {
			return Decision{}, err
		}
		for _, l := range labels {
			if l == "release-minor" {
				minor = true
			}
		}
	}

	d, err := Decide(last, files, minor)
	if err != nil {
		return Decision{}, err
	}
	d.Last = last
	d.Minor = minor
	return d, nil
}

// WaitCI blocks until all required checks on the commit are green, the
// timeout runs out, or a completed check is anything but success. Only runs
// from the GitHub Actions app count; the newest run per check name wins.
func WaitCI(c *Client, sha string, timeout, poll time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		runs, err := c.CommitCheckRuns(sha)
		if err != nil {
			return err
		}
		err = EvaluateCIRuns(runs, RequiredChecks)
		if err == nil {
			return nil
		}
		if !strings.HasPrefix(err.Error(), "waiting") {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out: %s", err)
		}
		time.Sleep(poll)
	}
}

// TagAndRelease tags the commit and starts the release workflow, recovering
// a stranded tag. The dry run prints what would happen and changes nothing.
func TagAndRelease(c *Client, dir, sha, tag string, dryRun, recovering bool) (string, error) {
	// Newest commit wins: if main has moved on, this run is superseded —
	// unless we are recovering a stranded tag, whose release must start no
	// matter what main points at now.
	if !dryRun && !recovering {
		if _, err := Git(dir, "fetch", "-q", "origin", "main"); err != nil {
			return "", err
		}
		head, err := Git(dir, "rev-parse", "origin/main")
		if err != nil {
			return "", err
		}
		if head != sha {
			return "", nil
		}
	}

	tagsAt, err := TagsAt(dir, sha)
	if err != nil {
		return "", err
	}
	for _, t := range tagsAt {
		if t == tag {
			// Whole-line comparison: v0.63.1 must not match inside v0.63.10.
			hasRelease, err := c.GetRelease(tag)
			if err != nil {
				return "", err
			}
			if hasRelease {
				return fmt.Sprintf("%s exists and its release exists; nothing to do", tag), nil
			}
			if dryRun {
				return fmt.Sprintf("DRY RUN: would start the release for existing tag %s", tag), nil
			}
			if err := c.DispatchRelease(tag); err != nil {
				return "", err
			}
			return fmt.Sprintf("tag %s existed without a release; release started", tag), nil
		}
	}
	if len(tagsAt) > 0 {
		return "", fmt.Errorf("%s is tagged %s, not %s", sha, strings.Join(tagsAt, ", "), tag)
	}

	if dryRun {
		return fmt.Sprintf("DRY RUN: would tag %s at %s and start the release", tag, sha), nil
	}
	if _, err := Git(dir, "tag", "-a", tag, "-m", "Release "+tag, sha); err != nil {
		return "", err
	}
	if _, err := Git(dir, "push", "-q", "origin", tag); err != nil {
		return "", err
	}
	// A GITHUB_TOKEN tag push starts no workflows; call the release directly.
	if err := c.DispatchRelease(tag); err != nil {
		return "", err
	}
	return fmt.Sprintf("tagged %s at %s and started the release", tag, sha), nil
}
