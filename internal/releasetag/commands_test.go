package releasetag

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests run the real commands: a temporary git repository with a bare
// remote, and a fake GitHub API. Every case here is one a dry run on main
// cannot reach.

// fixture is a git repo: main branch checked out at C, a bare origin, and
// A tagged v0.1.0. B changes code, C changes only docs.
type fixture struct {
	dir    string
	bare   string
	shaA   string
	shaB   string
	shaC   string
	remote *remote
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	bare := t.TempDir()
	f := &fixture{dir: dir, bare: bare}

	for _, args := range [][]string{
		{"init", "-q", "-b", "main", "."},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "test"},
	} {
		if _, err := Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Git(bare, "init", "-q", "--bare", "-b", "main", "."); err != nil {
		t.Fatal(err)
	}

	write := func(name, content string) {
		t.Helper()
		if err := writeGitFile(dir, name, content); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(dir, "add", "-A"); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(dir, "commit", "-q", "-m", "add "+name); err != nil {
			t.Fatal(err)
		}
	}

	write("README.md", "hello")
	write("cmd/bridge/main.go", "package main\n")
	f.shaA = mustSha(t, dir)
	if _, err := Git(dir, "tag", "-a", "v0.1.0", "-m", "first", f.shaA); err != nil {
		t.Fatal(err)
	}

	// Docs-only change first, so that main's head (shaB) is a code change
	// with origin/main pointing at it.
	write("docs/notes.md", "docs only\n")
	f.shaC = mustSha(t, dir)

	write("internal/foo/bar.go", "package foo\n")
	f.shaB = mustSha(t, dir)

	if _, err := Git(dir, "remote", "add", "origin", bare); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(dir, "fetch", "-q", "origin"); err != nil {
		t.Fatal(err)
	}
	f.remote = newRemote(t)
	return f
}

func writeGitFile(dir, name, content string) error {
	return writeFile(dir+"/"+name, content)
}

func mustSha(t *testing.T, dir string) string {
	t.Helper()
	sha, err := Git(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// remote is a fake GitHub API. Behavior is set per test.
type remote struct {
	mu              sync.Mutex
	srv             *httptest.Server
	releases        map[string]int // tag -> status code (200 release exists)
	runCount        int            // active release runs
	runStatus       string         // status of an active run; default in_progress
	activeBranch    string         // tag whose release run is active
	runsQueried     int            // queries the runs endpoint has served
	runsExpireAfter int            // after this many queries, no active runs
	pullCount       map[string]int // sha -> status code for /pulls
	labels          map[string][]string
	checks          []RunInfo
	dispatched      []string
}

func newRemote(t *testing.T) *remote {
	r := &remote{
		releases:  map[string]int{},
		pullCount: map[string]int{},
		labels:    map[string][]string{},
		runStatus: "in_progress",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		path := req.URL.Path
		switch {
		case strings.Contains(path, "/releases/tags/"):
			tag := path[strings.LastIndex(path, "/")+1:]
			code, ok := r.releases[tag]
			if !ok {
				code = 200
			}
			w.WriteHeader(code)
			if code == 200 {
				fmt.Fprint(w, `{"tag_name":"`+tag+`"}`)
			}
		case strings.Contains(path, "/actions/workflows/release.yml/runs"):
			// Behave like GitHub: filter by the branch query parameter. An
			// unknown parameter name (head_branch) is ignored and returns
			// every run, so pinning the parameter here catches that bug.
			branch := req.URL.Query().Get("branch")
			r.runsQueried++
			active := r.runCount > 0 && branch == r.activeBranch
			if r.runsExpireAfter > 0 && r.runsQueried > r.runsExpireAfter {
				active = false
			}
			if active {
				fmt.Fprintf(w, `{"workflow_runs":[{"status":%q}]}`, r.runStatus)
			} else {
				fmt.Fprint(w, `{"workflow_runs":[]}`)
			}
		case strings.HasSuffix(path, "/dispatches") && req.Method == "POST":
			var body struct{ Ref string }
			json.NewDecoder(req.Body).Decode(&body)
			r.dispatched = append(r.dispatched, body.Ref)
			w.WriteHeader(204)
		case strings.Contains(path, "/pulls"):
			sha := path[strings.Index(path, "/commits/")+len("/commits/"):]
			sha = sha[:strings.Index(sha, "/")]
			code, ok := r.pullCount[sha]
			if !ok {
				code = 200
			}
			w.WriteHeader(code)
			if code == 200 {
				var labels []string
				for _, l := range r.labels[sha] {
					labels = append(labels, `{"name":`+fmt.Sprintf("%q", l)+`}`)
				}
				fmt.Fprintf(w, `[{"labels":[%s]}]`, strings.Join(labels, ","))
			}
		case strings.Contains(path, "/check-runs"):
			var runs []string
			for _, c := range r.checks {
				runs = append(runs, fmt.Sprintf(
					`{"id":%d,"name":%q,"status":%q,"conclusion":%q,"app":{"id":%d}}`,
					c.ID, c.Name, c.Status, c.Conclusion, c.App.ID))
			}
			fmt.Fprintf(w, `{"check_runs":[%s]}`, strings.Join(runs, ","))
		default:
			w.WriteHeader(404)
		}
	})
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	return r
}

func (r *remote) client() *Client {
	return &Client{API: r.srv.URL, Repo: "o/r", Token: "t", HTTP: r.srv.Client()}
}

func (r *remote) dispatches() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.dispatched...)
}

func TestDecideUntagged(t *testing.T) {
	f := newFixture(t)
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err != nil {
		t.Fatal(err)
	}
	if d.Skip || d.Recover || d.Next != "v0.1.1" {
		t.Fatalf("want next v0.1.1, got %+v", d)
	}
}

func TestDecideTaggedCommit(t *testing.T) {
	f := newFixture(t)
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaA)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Skip || !strings.Contains(d.Reason, "already tagged") {
		t.Fatalf("want skip already tagged, got %+v", d)
	}
}

func TestDecideDocsOnly(t *testing.T) {
	f := newFixture(t)
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaC)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Skip || !strings.Contains(d.Reason, "docs") {
		t.Fatalf("want skip docs-only, got %+v", d)
	}
}

func TestDecideMinorLabel(t *testing.T) {
	f := newFixture(t)
	f.remote.mu.Lock()
	f.remote.labels[f.shaB] = []string{"release-minor"}
	f.remote.mu.Unlock()
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err != nil {
		t.Fatal(err)
	}
	if d.Skip || d.Next != "v0.2.0" || !d.Minor {
		t.Fatalf("want minor v0.2.0, got %+v", d)
	}
}

func TestDecideMinorAPIErrorStops(t *testing.T) {
	f := newFixture(t)
	f.remote.mu.Lock()
	f.remote.pullCount[f.shaB] = 500
	f.remote.mu.Unlock()
	_, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err == nil || !strings.Contains(err.Error(), "pull requests") {
		t.Fatalf("API error must stop the run, got %v", err)
	}
}

func TestDecideStrandedTag(t *testing.T) {
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.mu.Unlock()
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err != nil {
		t.Fatal(err)
	}
	// The run stands on the tagged commit itself: recover it, and nothing
	// new to tag.
	if !d.Recover || d.RecoverTag != "v0.2.0" || !d.Skip || d.Next != "" {
		t.Fatalf("want recover v0.2.0 and skip, got %+v", d)
	}
}

func TestDecideWaitsForActiveReleaseRun(t *testing.T) {
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	// The release run for v0.2.0 is still active; a merge that lands now
	// must wait for it, not skip and lose its release. The run finishes
	// after the first poll, but its release page never appears (cancelled
	// run), so the wait ends in a recover decision.
	oldTimeout, oldPoll := releaseWaitTimeout, releaseWaitPoll
	releaseWaitTimeout, releaseWaitPoll = time.Minute, time.Millisecond
	t.Cleanup(func() { releaseWaitTimeout, releaseWaitPoll = oldTimeout, oldPoll })
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.2.0"
	f.remote.runsExpireAfter = 1
	f.remote.mu.Unlock()
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Recover || d.RecoverTag != "v0.2.0" || !d.Skip {
		t.Fatalf("want recover v0.2.0 after waiting, got %+v", d)
	}
}

func TestDecideReleaseRunNeverEnds(t *testing.T) {
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	oldTimeout, oldPoll := releaseWaitTimeout, releaseWaitPoll
	releaseWaitTimeout, releaseWaitPoll = 5*time.Millisecond, time.Millisecond
	t.Cleanup(func() { releaseWaitTimeout, releaseWaitPoll = oldTimeout, oldPoll })
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.2.0"
	f.remote.mu.Unlock()
	_, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err == nil || !strings.Contains(err.Error(), "still active") {
		t.Fatalf("a never-ending release run must fail the decide, got %v", err)
	}
}

func TestDecideReleaseRunOnOtherTagDoesNotCount(t *testing.T) {
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	// A release run is active, but for another tag: v0.2.0 has no release
	// and none of its own runs, so it must be recovered, not skipped.
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.9.9"
	f.remote.mu.Unlock()
	d, err := DecideCommit(f.remote.client(), f.dir, f.shaB)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Recover || d.RecoverTag != "v0.2.0" || !d.Skip {
		t.Fatalf("want recover v0.2.0, got %+v", d)
	}
}

func TestDecideWaitsDespiteExistingReleasePage(t *testing.T) {
	// The release object exists but its workflow run has not finished: the
	// decide must wait it out instead of tagging the next version and
	// dispatching a second release while the first is still building.
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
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
	oldTimeout, oldPoll := releaseWaitTimeout, releaseWaitPoll
	releaseWaitTimeout, releaseWaitPoll = time.Minute, time.Millisecond
	t.Cleanup(func() { releaseWaitTimeout, releaseWaitPoll = oldTimeout, oldPoll })
	// v0.2.0's release page exists (200) and its run is active until the
	// first poll answers.
	f.remote.mu.Lock()
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.2.0"
	f.remote.runsExpireAfter = 1
	f.remote.mu.Unlock()
	d, err := DecideCommit(f.remote.client(), f.dir, sha)
	if err != nil {
		t.Fatal(err)
	}
	if d.Skip || d.Recover || d.Next != "v0.2.1" {
		t.Fatalf("want next v0.2.1 after waiting out the active run, got %+v", d)
	}
	f.remote.mu.Lock()
	queried := f.remote.runsQueried
	f.remote.mu.Unlock()
	if queried < 2 {
		t.Fatalf("decide must poll the release run at least twice, polled %d", queried)
	}
}

func TestReleaseRunPendingStatusCountsAsActive(t *testing.T) {
	// requested, waiting and pending are all runs that have not finished;
	// only "completed" counts as done. Otherwise a release can be dispatched
	// twice.
	f := newFixture(t)
	for _, status := range []string{"requested", "waiting", "pending", "queued", "in_progress"} {
		f.remote.mu.Lock()
		f.remote.runCount = 1
		f.remote.runStatus = status
		f.remote.activeBranch = "v0.1.0"
		f.remote.mu.Unlock()
		active, err := f.remote.client().ReleaseRunActive("v0.1.0")
		if err != nil {
			t.Fatal(err)
		}
		if !active {
			t.Fatalf("status %q must count as active", status)
		}
	}
	f.remote.mu.Lock()
	f.remote.runStatus = "completed"
	f.remote.mu.Unlock()
	active, err := f.remote.client().ReleaseRunActive("v0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if active {
		t.Fatal("completed must not count as active")
	}
}

func TestTagVersionRecomputedAfterRace(t *testing.T) {
	// Another run took v0.1.1 between decide and tag: the tag job works the
	// version out again from what the repository holds now and tags v0.1.2,
	// so this merge still gets a release instead of failing on the name.
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.1.1", "-m", "race", f.shaC); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.1.1"); err != nil {
		t.Fatal(err)
	}
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "tagged v0.1.2") {
		t.Fatalf("want the recomputed tag v0.1.2, got %q", msg)
	}
	remoteTags, err := Git(f.bare, "tag", "-l")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(remoteTags, "v0.1.2") {
		t.Fatalf("v0.1.2 missing on remote: %q", remoteTags)
	}
	if ds := f.remote.dispatches(); len(ds) != 1 || ds[0] != "v0.1.2" {
		t.Fatalf("want one dispatch of v0.1.2, got %v", ds)
	}
}

func TestTagWaitsForNewestReleaseRun(t *testing.T) {
	// Between decide and tag, another run's release may still be building:
	// a recovery dispatches the old tag's release in the decide job and the
	// tag job then tags the new one. Both would push :latest, and
	// skiff-base builds from skiff-tooling:latest, so one release could
	// contain parts of the other. The tag command waits for the newest
	// existing tag's release run to finish before tagging.
	f := newFixture(t)
	oldTimeout, oldPoll := releaseWaitTimeout, releaseWaitPoll
	releaseWaitTimeout, releaseWaitPoll = time.Minute, time.Millisecond
	t.Cleanup(func() { releaseWaitTimeout, releaseWaitPoll = oldTimeout, oldPoll })
	f.remote.mu.Lock()
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.1.0"
	f.remote.runsExpireAfter = 1
	f.remote.mu.Unlock()
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "tagged v0.1.1") {
		t.Fatalf("want tagged v0.1.1 after waiting out the active run, got %q", msg)
	}
	if ds := f.remote.dispatches(); len(ds) != 1 || ds[0] != "v0.1.1" {
		t.Fatalf("want one dispatch of v0.1.1, got %v", ds)
	}
}

func TestTagReleaseRunNeverEnds(t *testing.T) {
	// A release run that never finishes must fail the tag job visibly, not
	// tag alongside it.
	f := newFixture(t)
	oldTimeout, oldPoll := releaseWaitTimeout, releaseWaitPoll
	releaseWaitTimeout, releaseWaitPoll = 5*time.Millisecond, time.Millisecond
	t.Cleanup(func() { releaseWaitTimeout, releaseWaitPoll = oldTimeout, oldPoll })
	f.remote.mu.Lock()
	f.remote.runCount = 1
	f.remote.activeBranch = "v0.1.0"
	f.remote.mu.Unlock()
	_, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, false, false)
	if err == nil || !strings.Contains(err.Error(), "still active") {
		t.Fatalf("a never-ending release run must fail the tag, got %v", err)
	}
	if tags, _ := TagsAt(f.dir, f.shaB); len(tags) != 0 {
		t.Fatalf("nothing must be tagged while a release runs, got %v", tags)
	}
}

func TestTagSameShaTaggedUnderOtherName(t *testing.T) {
	// This commit is already tagged under another name (a run that won the
	// version race on this very commit): never tag a commit twice. With the
	// release missing, dispatch the existing tag; with it there, nothing
	// needs doing.
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.1.1", "-m", "x", f.shaB); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.1.1"); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.releases["v0.1.1"] = 404
	f.remote.mu.Unlock()
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.2", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "v0.1.1") || !strings.Contains(msg, "release started") {
		t.Fatalf("want the existing tag's release dispatched, got %q", msg)
	}
	if ds := f.remote.dispatches(); len(ds) != 1 || ds[0] != "v0.1.1" {
		t.Fatalf("want one dispatch of v0.1.1, got %v", ds)
	}

	f.remote.mu.Lock()
	f.remote.releases["v0.1.1"] = 200
	f.remote.dispatched = nil
	f.remote.mu.Unlock()
	msg, err = TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.2", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "nothing to do") {
		t.Fatalf("want nothing to do when the release exists, got %q", msg)
	}
	if ds := f.remote.dispatches(); len(ds) != 0 {
		t.Fatalf("nothing to dispatch when the release exists, got %v", ds)
	}
}

func TestTagDryRun(t *testing.T) {
	f := newFixture(t)
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "DRY RUN") {
		t.Fatalf("want dry-run message, got %q", msg)
	}
	tags, _ := TagsAt(f.dir, f.shaB)
	if len(tags) != 0 {
		t.Fatalf("dry run must not tag, got %v", tags)
	}
	if len(f.remote.dispatches()) != 0 {
		t.Fatalf("dry run must not dispatch, got %v", f.remote.dispatches())
	}
}

func TestTagRealPushToBareRemote(t *testing.T) {
	f := newFixture(t)
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "tagged v0.1.1") {
		t.Fatalf("want tagged message, got %q", msg)
	}
	// The tag landed on the bare remote, a real push.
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

func TestTagStrandedTagRecovered(t *testing.T) {
	// The workflow's exact shape: the stranded tag points at an older
	// commit, the run stands on the new main head. Recovery must not look
	// for the tag at the running commit.
	f := newFixture(t)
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
	newSha := mustSha(t, f.dir)
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.mu.Unlock()
	msg, err := TagAndRelease(f.remote.client(), f.dir, newSha, "v0.2.0", "", false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "release started") {
		t.Fatalf("want recovery message, got %q", msg)
	}
	if ds := f.remote.dispatches(); len(ds) != 1 || ds[0] != "v0.2.0" {
		t.Fatalf("want one dispatch of v0.2.0, got %v", ds)
	}
	// Recovery must not have created or moved any tag.
	tags, err := Git(f.bare, "tag", "-l")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tags, "v0.1.1") || !strings.Contains(tags, "v0.2.0") {
		t.Fatalf("unexpected tags on remote: %q", tags)
	}
}

func TestTagMainMovedStillTags(t *testing.T) {
	f := newFixture(t)
	// One release per merge: move origin/main past B, then stand on B —
	// the run for B still tags B; a newer commit no longer supersedes it.
	writeGitFile(f.dir, "more.go", "package more\n")
	if _, err := Git(f.dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "commit", "-q", "-m", "newer"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "checkout", "-q", f.shaB); err != nil {
		t.Fatal(err)
	}
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "started the release") {
		t.Fatalf("main moved; the merge's own release must still start, got %q", msg)
	}
	ds := f.remote.dispatches()
	if len(ds) != 1 {
		t.Fatalf("want exactly one dispatch, got %v", ds)
	}
	if ds[0] != "v0.1.1" {
		t.Fatalf("want dispatch of v0.1.1, got %v", ds)
	}
}

func TestTagRecoverDespiteMainMoved(t *testing.T) {
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.2.0", "-m", "second", f.shaB); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.2.0"); err != nil {
		t.Fatal(err)
	}
	// Move origin/main past B, then stand on the new head: recovery must
	// ignore what main points at.
	writeGitFile(f.dir, "more.go", "package more\n")
	if _, err := Git(f.dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "commit", "-q", "-m", "newer"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	newSha := mustSha(t, f.dir)
	f.remote.mu.Lock()
	f.remote.releases["v0.2.0"] = 404
	f.remote.mu.Unlock()
	msg, err := TagAndRelease(f.remote.client(), f.dir, newSha, "v0.2.0", "", false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "release started") {
		t.Fatalf("recovery must ignore main, got %q", msg)
	}
}

func TestTagPrefixNoFalseMatch(t *testing.T) {
	f := newFixture(t)
	// v0.1.1 exists at shaB; recovering v0.1 must fail on the missing tag,
	// not match v0.1.1 as a prefix.
	if _, err := Git(f.dir, "tag", "-a", "v0.1.1", "-m", "x", f.shaB); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.releases["v0.1.1"] = 404
	f.remote.mu.Unlock()
	_, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1", "", false, false, true)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("prefix tag must not match, got err %v", err)
	}
}

func TestTagSameShaRerunDispatches(t *testing.T) {
	// An earlier run of this commit pushed the tag but died before the
	// dispatch; a re-run (recovering=false) must dispatch, not error.
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.1.1", "-m", "x", f.shaB); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(f.dir, "push", "-q", "origin", "v0.1.1"); err != nil {
		t.Fatal(err)
	}
	f.remote.mu.Lock()
	f.remote.releases["v0.1.1"] = 404
	f.remote.mu.Unlock()
	msg, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "v0.1.0", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "release started") {
		t.Fatalf("want dispatch for tag at own sha, got %q", msg)
	}
}

func TestTagNameTakenElsewhereRefused(t *testing.T) {
	// The version was tagged at another commit and main has not moved:
	// refusing beats moving the tag.
	f := newFixture(t)
	if _, err := Git(f.dir, "tag", "-a", "v0.1.1", "-m", "x", f.shaC); err != nil {
		t.Fatal(err)
	}
	_, err := TagAndRelease(f.remote.client(), f.dir, f.shaB, "v0.1.1", "", false, false, false)
	if err == nil || !strings.Contains(err.Error(), "refusing to move it") {
		t.Fatalf("tag taken elsewhere must be refused, got %v", err)
	}
}

func TestWaitCIGreen(t *testing.T) {
	f := newFixture(t)
	var runs []RunInfo
	for i, n := range RequiredChecks {
		runs = append(runs, mkRun(int64(100+i), n, "completed", "success", GitHubActionsAppID))
	}
	f.remote.mu.Lock()
	f.remote.checks = runs
	f.remote.mu.Unlock()
	if err := WaitCI(f.remote.client(), f.shaB, 0, 0); err != nil {
		t.Fatalf("green CI must pass, got %v", err)
	}
}

func TestWaitCIFailureStops(t *testing.T) {
	f := newFixture(t)
	var runs []RunInfo
	for i, n := range RequiredChecks {
		concl := "success"
		if i == 0 {
			concl = "failure"
		}
		runs = append(runs, mkRun(int64(100+i), n, "completed", concl, GitHubActionsAppID))
	}
	f.remote.mu.Lock()
	f.remote.checks = runs
	f.remote.mu.Unlock()
	err := WaitCI(f.remote.client(), f.shaB, 0, 0)
	if err == nil || !strings.Contains(err.Error(), "failure") {
		t.Fatalf("failed check must stop, got %v", err)
	}
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
