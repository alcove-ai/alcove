// Command release-tag is the thin driver for the release flow's deciding
// and tagging half. All logic lives in internal/releasetag, with tests that
// run these commands against temporary git repositories and a fake GitHub
// API; this file only wires flags and environment to it.
//
// Subcommands:
//
//	decide  -- print the Decision JSON for a commit (skip, next, recover)
//	wait-ci -- block until all required checks on the commit are green
//	tag     -- tag the commit and start the release, or recover a stranded
//	           tag; newest commit wins
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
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

func newClient() (*releasetag.Client, error) {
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
	return &releasetag.Client{API: api, Repo: repo, Token: token}, nil
}

func cmdDecide(args []string) error {
	fs := flag.NewFlagSet("decide", flag.ExitOnError)
	sha := fs.String("sha", "", "the commit to decide about")
	dir := fs.String("dir", ".", "the repository to run git in")
	fs.Parse(args)
	if *sha == "" {
		return fmt.Errorf("--sha is required")
	}
	// Optional overrides for the release-run wait, so tests can shrink it
	// without recompiling. Unset in the workflow.
	if d := os.Getenv("RELEASE_TAG_WAIT_TIMEOUT"); d != "" {
		if v, err := time.ParseDuration(d); err == nil {
			releasetag.SetReleaseWaitTimeout(v)
		}
	}
	if d := os.Getenv("RELEASE_TAG_WAIT_POLL"); d != "" {
		if v, err := time.ParseDuration(d); err == nil {
			releasetag.SetReleaseWaitPoll(v)
		}
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	d, err := releasetag.DecideCommit(c, *dir, *sha)
	if err != nil {
		return err
	}
	out, _ := json.Marshal(d)
	fmt.Println(string(out))
	return nil
}

func cmdWaitCI(args []string) error {
	fs := flag.NewFlagSet("wait-ci", flag.ExitOnError)
	sha := fs.String("sha", "", "the commit to wait for")
	timeout := fs.Duration("timeout", 80*time.Minute, "how long to wait")
	poll := fs.Duration("poll", 60*time.Second, "how often to poll")
	fs.Parse(args)
	if *sha == "" {
		return fmt.Errorf("--sha is required")
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	return releasetag.WaitCI(c, *sha, *timeout, *poll)
}

func cmdTag(args []string) error {
	fs := flag.NewFlagSet("tag", flag.ExitOnError)
	sha := fs.String("sha", "", "the commit to tag")
	tag := fs.String("tag", "", "the tag to create or recover")
	last := fs.String("last", "", "the latest tag the decided version was based on; the version is reworked from the repository when it has moved")
	minor := fs.Bool("minor", false, "the decided version was a minor bump; kept when the version is reworked")
	dir := fs.String("dir", ".", "the repository to run git in")
	recovering := fs.Bool("recover", false, "the tag exists and only the release is missing; skip the newest-wins check")
	dryRun := fs.Bool("dry-run", false, "print what would happen and change nothing")
	fs.Parse(args)
	if *sha == "" || *tag == "" {
		return fmt.Errorf("--sha and --tag are required")
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	msg, err := releasetag.TagAndRelease(c, *dir, *sha, *tag, *last, *minor, *dryRun, *recovering)
	if err != nil {
		return err
	}
	fmt.Println(msg)
	return nil
}
