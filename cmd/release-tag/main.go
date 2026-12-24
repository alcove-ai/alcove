// Command release-tag is the deciding and tagging half of the release flow.
// The rules live in internal/releasetag; this file is plumbing: git for the
// diff and the tags, the GitHub API for pull request labels, check runs and
// the release dispatch.
//
// Subcommands:
//
//	decide  -- print the Decision JSON for a commit (skip, next version)
//	wait-ci -- block until all required checks on the commit are green
//	tag     -- tag the commit and start the release workflow, or recover a
//	           tag whose release never started; newest commit wins
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/alcove-ai/alcove/internal/releasetag"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "decide":
		err = cmdDecide(os.Args[2:])
	case "wait-ci":
		err = cmdWaitCI(os.Args[2:])
	case "tag":
		err = cmdTag(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "release-tag:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: release-tag decide|wait-ci|tag [flags]")
	os.Exit(2)
}

// --- git plumbing ---

func git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), ee.Stderr)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// --- GitHub plumbing ---

type ghClient struct {
	api   string
	repo  string
	token string
	http  *http.Client
}

func newGH() (*ghClient, error) {
	repo := os.Getenv("GITHUB_REPOSITORY")
	if repo == "" {
		return nil, fmt.Errorf("GITHUB_REPOSITORY not set")
	}
	api := os.Getenv("GITHUB_API_URL")
	if api == "" {
		api = "https://api.github.com"
	}
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("GITHUB_TOKEN not set")
	}
	return &ghClient{api: api, repo: repo, token: token, http: &http.Client{Timeout: 30 * time.Second}}, nil
}

func (g *ghClient) get(path string, out any) (int, error) {
	req, _ := http.NewRequest(http.MethodGet, g.api+path, nil)
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := g.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return resp.StatusCode, nil
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("GET %s: %s: %s", path, resp.Status, bytes.TrimSpace(body))
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(body, out)
	}
	return resp.StatusCode, nil
}

func (g *ghClient) post(path string, payload any, want int) error {
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, g.api+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		return fmt.Errorf("POST %s: %s: %s", path, resp.Status, bytes.TrimSpace(rb))
	}
	return nil
}

// minorLabel reports whether any pull request merged into the commit range
// carries the release-minor label. Works for merge, squash and rebase merges
// alike: the commit-to-PR association comes from GitHub, not from the graph.
// An API error stops the run: a minor release must not silently ship as a
// patch.
func (g *ghClient) minorLabel(commits []string) (bool, error) {
	for _, sha := range commits {
		var prs []struct {
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		}
		if _, err := g.get("/repos/"+g.repo+"/commits/"+sha+"/pulls", &prs); err != nil {
			return false, fmt.Errorf("pull requests of %s: %w", sha, err)
		}
		for _, pr := range prs {
			for _, l := range pr.Labels {
				if l.Name == "release-minor" {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// --- decide ---

func cmdDecide(args []string) error {
	fs := flag.NewFlagSet("decide", flag.ExitOnError)
	sha := fs.String("sha", "", "the commit to decide about")
	fs.Parse(args)
	if *sha == "" {
		return fmt.Errorf("--sha is required")
	}

	// Already tagged. The release normally exists too; if it does not, the
	// run that pushed the tag died before starting the release, and this
	// run recovers it without re-deciding or re-gating CI.
	tagged, err := git("tag", "--points-at", "--sort=-v:refname", *sha)
	if err != nil {
		return err
	}
	if tagged != "" {
		tag := strings.SplitN(tagged, "\n", 2)[0]
		g, err := newGH()
		if err != nil {
			return err
		}
		code, err := g.get("/repos/"+g.repo+"/releases/tags/"+tag, nil)
		if err != nil {
			return err
		}
		if code == http.StatusOK {
			return printDecision(releasetag.Decision{Skip: true, Reason: "already tagged: " + tag})
		}
		return printDecision(releasetag.Decision{Recover: true, Next: tag,
			Reason: "tagged without a release: " + tag})
	}

	last, err := git("tag", "-l", "v*", "--sort=-v:refname")
	if err != nil {
		return err
	}
	if last == "" {
		return fmt.Errorf("no previous release tag to version from")
	}
	last = strings.SplitN(last, "\n", 2)[0]

	diffOut, err := git("diff", "--name-only", last, *sha)
	if err != nil {
		return err
	}
	var files []string
	if diffOut != "" {
		files = strings.Split(diffOut, "\n")
	}

	revOut, err := git("rev-list", last+".."+*sha)
	if err != nil {
		return err
	}
	var commits []string
	if revOut != "" {
		commits = strings.Split(revOut, "\n")
	}

	minor := false
	if len(commits) > 0 {
		g, err := newGH()
		if err != nil {
			return err
		}
		minor, err = g.minorLabel(commits)
		if err != nil {
			return err
		}
	}

	d, err := releasetag.Decide(last, files, minor)
	if err != nil {
		return err
	}
	return printDecision(d)
}

func printDecision(d releasetag.Decision) error {
	out, _ := json.Marshal(d)
	fmt.Println(string(out))
	return nil
}

// --- wait-ci ---

func cmdWaitCI(args []string) error {
	fs := flag.NewFlagSet("wait-ci", flag.ExitOnError)
	sha := fs.String("sha", "", "the commit to wait for")
	timeout := fs.Duration("timeout", 80*time.Minute, "how long to wait")
	fs.Parse(args)
	if *sha == "" {
		return fmt.Errorf("--sha is required")
	}
	g, err := newGH()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(*timeout)
	for {
		var crs struct {
			CheckRuns []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if _, err := g.get("/repos/"+g.repo+"/commits/"+*sha+"/check-runs?per_page=100", &crs); err != nil {
			return err
		}
		var states []releasetag.CIState
		for _, cr := range crs.CheckRuns {
			states = append(states, releasetag.CIState{Name: cr.Name, Status: cr.Status, Conclusion: cr.Conclusion})
		}
		err := releasetag.EvaluateCI(states, releasetag.RequiredChecks)
		if err == nil {
			fmt.Println("all required checks green on", *sha)
			return nil
		}
		if !strings.HasPrefix(err.Error(), "waiting") {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out: %s", err)
		}
		fmt.Println(err)
		time.Sleep(60 * time.Second)
	}
}

// --- tag ---

func cmdTag(args []string) error {
	fs := flag.NewFlagSet("tag", flag.ExitOnError)
	sha := fs.String("sha", "", "the commit to tag")
	tag := fs.String("tag", "", "the tag to create or recover")
	recovering := fs.Bool("recover", false, "the tag exists and only the release is missing; skip the newest-wins check")
	dryRun := fs.Bool("dry-run", false, "print what would happen and change nothing")
	fs.Parse(args)
	if *sha == "" || *tag == "" {
		return fmt.Errorf("--sha and --tag are required")
	}

	// Newest commit wins: if main has moved on, this run is superseded —
	// unless we are recovering a stranded tag, whose release must start
	// no matter what main points at now.
	if !*dryRun && !*recovering {
		if _, err := git("fetch", "-q", "origin", "main"); err != nil {
			return err
		}
		head, err := git("rev-parse", "origin/main")
		if err != nil {
			return err
		}
		if head != *sha {
			fmt.Printf("main has moved to %s; newest commit wins, nothing tagged\n", head)
			return nil
		}
	}

	g, err := newGH()
	if err != nil {
		return err
	}

	// A tag without a release (a cancelled run between push and dispatch) is
	// recovered here: if the release does not exist, dispatch it again.
	taggedAt, err := git("tag", "--points-at", *sha)
	if err != nil {
		return err
	}
	if strings.Contains(taggedAt, *tag) {
		code, err := g.get("/repos/"+g.repo+"/releases/tags/"+*tag, nil)
		if err != nil {
			return err
		}
		if code == http.StatusOK {
			fmt.Printf("%s exists and its release exists; nothing to do\n", *tag)
			return nil
		}
		if *dryRun {
			fmt.Printf("DRY RUN: would start the release for existing tag %s\n", *tag)
			return nil
		}
		fmt.Printf("tag %s exists without a release; starting the release\n", *tag)
		return g.post("/repos/"+g.repo+"/actions/workflows/release.yml/dispatches",
			map[string]string{"ref": *tag}, http.StatusNoContent)
	}
	if taggedAt != "" {
		return fmt.Errorf("%s is tagged %q, not %q", *sha, taggedAt, *tag)
	}

	if *dryRun {
		fmt.Printf("DRY RUN: would tag %s at %s and start the release\n", *tag, *sha)
		return nil
	}
	if _, err := git("tag", "-a", *tag, "-m", "Release "+*tag, *sha); err != nil {
		return err
	}
	if _, err := git("push", "-q", "origin", *tag); err != nil {
		return err
	}
	// A GITHUB_TOKEN tag push starts no workflows; call the release workflow.
	return g.post("/repos/"+g.repo+"/actions/workflows/release.yml/dispatches",
		map[string]string{"ref": *tag}, http.StatusNoContent)
}
