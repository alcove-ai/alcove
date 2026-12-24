package releasetag

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Client talks to the GitHub API. Errors stop the run: a minor release must
// never silently ship as a patch because an API call failed.
type Client struct {
	API   string
	Repo  string
	Token string
	HTTP  *http.Client
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *Client) do(method, path string, payload any, out any, allow404 bool) (int, error) {
	var rdr io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.API+path, rdr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound && allow404 {
		return resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(body))
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(body, out)
	}
	return resp.StatusCode, nil
}

// GetRelease reports whether a release exists for the tag. 404 is a valid
// answer here and nowhere else.
func (c *Client) GetRelease(tag string) (bool, error) {
	code, err := c.do(http.MethodGet, "/repos/"+c.Repo+"/releases/tags/"+tag, nil, nil, true)
	if err != nil {
		return false, err
	}
	return code == http.StatusOK, nil
}

// ReleaseRunActive reports whether a release workflow run for the tag has not
// finished yet. Everything except "completed" counts as active: "requested",
// "waiting" and "pending" are all a run that has not ended, and treating them
// as idle would dispatch a second release while the first is still going. A
// tag whose release is still building has no release page yet, so this is
// also what keeps it from being started twice.
func (c *Client) ReleaseRunActive(tag string) (bool, error) {
	var resp struct {
		WorkflowRuns []struct {
			Status string `json:"status"`
		} `json:"workflow_runs"`
	}
	// The query parameter is `branch`: `head_branch` is silently ignored by
	// GitHub, which would make this return every run of the workflow.
	path := "/repos/" + c.Repo + "/actions/workflows/release.yml/runs?per_page=100&branch=" + url.PathEscape(tag)
	if _, err := c.do(http.MethodGet, path, nil, &resp, false); err != nil {
		return false, err
	}
	for _, r := range resp.WorkflowRuns {
		if r.Status != "completed" {
			return true, nil
		}
	}
	return false, nil
}

// PullRequestLabels returns the labels of the pull requests associated with
// a commit. Works for merge, squash and rebase merges alike: the
// commit-to-PR association comes from GitHub, not from the graph.
func (c *Client) PullRequestLabels(sha string) ([]string, error) {
	var prs []struct {
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if _, err := c.do(http.MethodGet, "/repos/"+c.Repo+"/commits/"+sha+"/pulls?per_page=100", nil, &prs, false); err != nil {
		return nil, fmt.Errorf("pull requests of %s: %w", sha, err)
	}
	var labels []string
	for _, pr := range prs {
		for _, l := range pr.Labels {
			labels = append(labels, l.Name)
		}
	}
	return labels, nil
}

// RunInfo is one check run as the API returns it.
type RunInfo struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	App        struct {
		ID int64 `json:"id"`
	} `json:"app"`
}

// AppID is the app that posted the run.
func (r RunInfo) AppID() int64 { return r.App.ID }

// GitHubActionsAppID is the app that posts workflow check runs. Only its
// runs count: anyone with write access can post a plain status with the same
// context name.
const GitHubActionsAppID = 15368

func (c *Client) CommitCheckRuns(sha string) ([]RunInfo, error) {
	var resp struct {
		CheckRuns []RunInfo `json:"check_runs"`
	}
	if _, err := c.do(http.MethodGet, "/repos/"+c.Repo+"/commits/"+sha+"/check-runs?per_page=100", nil, &resp, false); err != nil {
		return nil, err
	}
	return resp.CheckRuns, nil
}

// DispatchRelease starts the release workflow on the tag. A GITHUB_TOKEN tag
// push starts no workflows, so the release must be started explicitly.
func (c *Client) DispatchRelease(tag string) error {
	_, err := c.do(http.MethodPost, "/repos/"+c.Repo+"/actions/workflows/release.yml/dispatches",
		map[string]string{"ref": tag}, nil, false)
	return err
}
