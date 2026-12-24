package releasetag

import (
	"fmt"
	"strings"
	"time"
)

// How long decide waits for a running release workflow before failing the
// run (visible, unlike a silent skip). Package vars so tests can shrink them.
var (
	releaseWaitTimeout = 30 * time.Minute
	releaseWaitPoll    = 60 * time.Second
)

// SetReleaseWaitTimeout and SetReleaseWaitPoll let the decide command shrink
// the wait from the environment; the workflow never sets them.
func SetReleaseWaitTimeout(d time.Duration) { releaseWaitTimeout = d }
func SetReleaseWaitPoll(d time.Duration)    { releaseWaitPoll = d }

// waitForReleaseRun blocks while a release run for the tag is queued or in
// progress.
func waitForReleaseRun(c *Client, tag string) error {
	deadline := time.Now().Add(releaseWaitTimeout)
	for {
		active, err := c.ReleaseRunActive(tag)
		if err != nil {
			return err
		}
		if !active {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("release run for %s still active after %s", tag, releaseWaitTimeout)
		}
		time.Sleep(releaseWaitPoll)
	}
}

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
		// A release run still building means the page does not exist yet.
		// Skipping here would silently swallow every merge that lands while
		// a release builds, so wait it out instead, then decide again.
		if err := waitForReleaseRun(c, last); err != nil {
			return Decision{}, err
		}
		// The run finished; the page may still be missing (a run cancelled
		// between tag push and dispatch), which is the recover case.
		hasRelease, err = c.GetRelease(last)
		if err != nil {
			return Decision{}, err
		}
		if !hasRelease {
			return Decision{Recover: true, Next: last,
				Reason: "tag " + last + " has no release and none is running: recovering"}, nil
		}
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
//
// The tag is looked up by name, not at the running commit: a stranded tag
// points at an older commit than the one the run stands on, and a version
// pushed by another run in the meantime must not fail with "tag exists".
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
	// Tags pushed after this checkout happened must be visible too.
	if _, err := Git(dir, "fetch", "-q", "--tags", "origin"); err != nil {
		return "", err
	}

	exists, err := tagExists(dir, tag)
	if err != nil {
		return "", err
	}
	if exists {
		tagsAt, err := TagsAt(dir, sha)
		if err != nil {
			return "", err
		}
		atThisSha := false
		for _, t := range tagsAt {
			if t == tag {
				atThisSha = true
			}
		}
		// Recovering: the tag may point at an older commit than the one
		// this run stands on; dispatch its release. Not recovering: the tag
		// at this very sha means an earlier run of this commit was cut off
		// after the push (same recovery, same commit). Anything else — the
		// name taken by some other commit — is refused, not silently
		// retagged.
		if recovering || atThisSha {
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
		return "", fmt.Errorf("tag %s exists but not at %s; refusing to move it", tag, sha)
	}
	if recovering {
		return "", fmt.Errorf("recovering %s, but the tag does not exist", tag)
	}

	tagsAt, err := TagsAt(dir, sha)
	if err != nil {
		return "", err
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

// tagExists reports whether the tag ref exists locally.
func tagExists(dir, tag string) (bool, error) {
	if _, err := Git(dir, "rev-parse", "-q", "--verify", "refs/tags/"+tag); err == nil {
		return true, nil
	}
	return false, nil
}
