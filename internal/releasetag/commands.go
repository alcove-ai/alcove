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

// waitForReleaseRun blocks while a release run for the tag has not finished.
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
//     release run on it has not finished yet;
//   - a tagged commit with its release in place releases nothing;
//   - docs/CI-only changes release nothing;
//   - the next version is the next patch, or the next minor when any pull
//     request merged since the last tag carries release-minor.
//
// A recovery does not end the decision: the run recovers the stranded release
// and still decides whether the commit it stands on needs a new one, so a
// merge that lands next to a stranded tag is not silently swallowed.
func DecideCommit(c *Client, dir, sha string) (Decision, error) {
	last, err := LatestTag(dir)
	if err != nil {
		return Decision{}, err
	}
	if last == "" {
		return Decision{}, fmt.Errorf("no previous release tag to version from")
	}
	d := Decision{Last: last}

	// A release run for the latest tag that has not finished blocks the
	// decision whether its page exists yet or not: the release object
	// appears early in the run, so deciding on the page alone would tag the
	// next version and dispatch a second release while the first is still
	// building. Wait it out, then decide.
	if err := waitForReleaseRun(c, last); err != nil {
		return Decision{}, err
	}

	// The run finished; the page may still be missing (a run cancelled
	// between tag push and dispatch), which is the recover case.
	hasRelease, err := c.GetRelease(last)
	if err != nil {
		return Decision{}, err
	}
	if !hasRelease {
		d.Recover = true
		d.RecoverTag = last
		d.Reason = "tag " + last + " has no release and none is running: recovering"
	}

	// This commit is already tagged: nothing to tag for it. A recovery
	// decided above still runs, so a re-run of a run that died between the
	// tag push and the dispatch recovers its own release.
	tagsAt, err := TagsAt(dir, sha)
	if err != nil {
		return Decision{}, err
	}
	if len(tagsAt) > 0 {
		d.Skip = true
		if d.Reason == "" {
			d.Reason = "already tagged: " + tagsAt[0]
		}
		return d, nil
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

	sub, err := Decide(last, files, minor)
	if err != nil {
		return Decision{}, err
	}
	d.Skip = sub.Skip
	switch {
	case d.Reason != "" && sub.Reason != "":
		d.Reason = d.Reason + "; " + sub.Reason
	case sub.Reason != "":
		d.Reason = sub.Reason
	}
	if sub.Skip {
		return d, nil
	}
	d.Next = sub.Next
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
// last and minor are what the decide step based the version on. Between
// decide and tag another run may have tagged a version, so the version is
// worked out again here from what the repository holds now: a merge must not
// lose its release to a lost race on the name.
//
// The tag is looked up by name, not at the running commit: a stranded tag
// points at an older commit than the one the run stands on, and a version
// pushed by another run in the meantime must not fail with "tag exists".
func TagAndRelease(c *Client, dir, sha, tag, last string, minor bool, dryRun, recovering bool) (string, error) {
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

	if !recovering && last != "" {
		latest, err := LatestTag(dir)
		if err != nil {
			return "", err
		}
		if latest != last {
			next, err := NextVersion(latest, minor)
			if err != nil {
				return "", err
			}
			if next != tag {
				tag = next
			}
		}
	}

	// Two releases building at once interleave their :latest image pushes,
	// and skiff-base is built from skiff-tooling:latest, so one release can
	// end up containing parts of the other. A recovery makes this concrete:
	// it dispatches the old tag's release and the tag job then dispatches
	// the new one. Before tagging anything — or dispatching a stranded
	// tag's release — wait until the release run of the newest existing tag
	// has finished.
	newest, err := LatestTag(dir)
	if err != nil {
		return "", err
	}
	if newest != "" {
		if err := waitForReleaseRun(c, newest); err != nil {
			return "", err
		}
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
		// This commit is already tagged under another name (a run that won
		// the version race on this very commit). Never tag a commit twice:
		// dispatch the existing tag's release if it is missing, else this
		// commit is already released.
		existing := tagsAt[0]
		hasRelease, err := c.GetRelease(existing)
		if err != nil {
			return "", err
		}
		if hasRelease {
			return fmt.Sprintf("%s already tags %s and its release exists; nothing to do", existing, sha), nil
		}
		if dryRun {
			return fmt.Sprintf("DRY RUN: would start the release for existing tag %s", existing), nil
		}
		if err := c.DispatchRelease(existing); err != nil {
			return "", err
		}
		return fmt.Sprintf("tag %s already tagged %s without a release; release started", existing, sha), nil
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
