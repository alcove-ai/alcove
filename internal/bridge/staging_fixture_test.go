package bridge

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The staging-suite fixtures (staging-tests/fixtures/.alcove/) are the test
// data the staging Bridge syncs from the fixture branch of this repository.
// This test parses every fixture with the same parsers the syncer uses, so a
// fixture that would fail to sync never reaches the branch. It also pins the
// properties the staging suite's checks rely on (goal alcove-ai/alcove-goals#11).

const fixtureRoot = "../../staging-tests/fixtures/.alcove"

func loadFixtureYAML(t *testing.T, rel ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{fixtureRoot}, rel...)...))
	if err != nil {
		t.Fatalf("reading fixture %s: %v", filepath.Join(rel...), err)
	}
	return data
}

func parseAllFixtures[T any](t *testing.T, dir string, parse func([]byte) (*T, error)) map[string]*T {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(fixtureRoot, dir))
	if err != nil {
		t.Fatalf("reading fixture dir %s: %v", dir, err)
	}
	parsed := make(map[string]*T)
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		data := loadFixtureYAML(t, dir, e.Name())
		def, err := parse(data)
		if err != nil {
			t.Errorf("fixture %s/%s fails to parse: %v", dir, e.Name(), err)
			continue
		}
		parsed[e.Name()] = def
	}
	return parsed
}

func TestStagingFixtureAgentsParse(t *testing.T) {
	agents := parseAllFixtures(t, "agents", ParseAgentDefinition)

	expected := map[string]func(*AgentDefinition){
		"staging-suite-schedule.yml": func(a *AgentDefinition) {
			if a.Name != "alcove-suite-schedule-fixture" {
				t.Errorf("schedule fixture name changed to %q; the suite matches scheduled sessions by it", a.Name)
			}
			if a.Schedule == nil || a.Schedule.Cron != "*/5 * * * *" || !a.Schedule.Enabled {
				t.Errorf("schedule fixture cron/enabled changed: %+v", a.Schedule)
			}
			if a.Timeout <= 480 {
				t.Errorf("schedule fixture timeout must exceed the 330 s sleep plus dispatch slack, got %d", a.Timeout)
			}
		},
		"staging-suite-exec.yml": func(a *AgentDefinition) {
			if a.Name != "alcove-suite-exec-fixture" {
				t.Errorf("exec fixture name = %q", a.Name)
			}
			if a.Executable == nil || a.Executable.URL == "" {
				t.Fatalf("exec fixture has no executable")
			}
			if !strings.Contains(a.Executable.URL, "raw.githubusercontent.com/alcove-ai/alcove/staging-suite-fixture/") {
				t.Errorf("exec fixture executable must be a raw file on the fixture branch, got %s", a.Executable.URL)
			}
			if len(a.Executable.Args) == 0 {
				t.Errorf("exec fixture must pass args to prove they reach the run")
			}
			if a.Executable.Env["ALCOVE_SUITE_FIXTURE_ENV"] == "" {
				t.Errorf("exec fixture must set a marker env var")
			}
			if a.Schedule != nil {
				t.Errorf("exec fixture must not carry a schedule: it is dispatched by the suite and by the fixture workflow only")
			}
		},
		"staging-suite-timeout.yml": func(a *AgentDefinition) {
			if a.Timeout >= 300 {
				t.Errorf("timeout fixture must exceed its 300 s sleep, got %d", a.Timeout)
			}
			joined := strings.Join(a.Executable.Args, " ")
			if !strings.Contains(joined, "sleep 300") {
				t.Errorf("timeout fixture must sleep past its timeout")
			}
		},
		"staging-suite-fail.yml": func(a *AgentDefinition) {
			joined := strings.Join(a.Executable.Args, " ")
			if !strings.Contains(joined, "exit 7") {
				t.Errorf("fail fixture must exit non-zero")
			}
		},
		"staging-suite-outbound.yml": func(a *AgentDefinition) {
			if !a.DirectOutbound {
				t.Errorf("outbound fixture must set direct_outbound")
			}
			joined := strings.Join(a.Executable.Args, " ")
			if strings.Contains(joined, "gitlab.cee") || strings.Contains(joined, "localhost") {
				t.Errorf("outbound fixture must fetch a public endpoint, nothing internal")
			}
		},
		"staging-suite-prompt.yml": func(a *AgentDefinition) {
			if a.Prompt == "" || a.Executable != nil {
				t.Errorf("prompt fixture must be a prompt agent")
			}
			if a.RepoGroup == "" {
				t.Errorf("prompt fixture must reference a repo group")
			}
			if a.DevContainer == nil || a.DevContainer.Image == "" {
				t.Errorf("prompt fixture must use a dev container")
			}
			if strings.Contains(a.Prompt, "ALCOVE-SUITE-PROMPT-FIXTURE") == false {
				t.Errorf("prompt fixture prompt must carry the suite marker")
			}
		},
	}

	for name, check := range expected {
		def, ok := agents[name]
		if !ok {
			t.Errorf("expected fixture agent %s is missing", name)
			continue
		}
		check(def)
	}
	for name, def := range agents {
		if !strings.HasPrefix(def.Name, "alcove-suite-") {
			t.Errorf("fixture agent %s has name %q outside the alcove-suite- marker prefix", name, def.Name)
		}
	}
}

func TestStagingFixtureRepoGroup(t *testing.T) {
	groups := parseAllFixtures(t, "repo-groups", ParseRepoGroupDefinition)

	group, ok := groups["staging-suite-fixture-group.yml"]
	if !ok {
		t.Fatalf("fixture repo group is missing")
	}
	if group.Name != "alcove-suite-fixture-group" {
		t.Errorf("repo group name = %q", group.Name)
	}

	// The prompt fixture agent must reference an existing group.
	agents := parseAllFixtures(t, "agents", ParseAgentDefinition)
	prompt := agents["staging-suite-prompt.yml"]
	found := false
	for _, g := range groups {
		if g.Name == prompt.RepoGroup {
			found = true
		}
	}
	if !found {
		t.Errorf("prompt fixture references repo group %q that no fixture defines", prompt.RepoGroup)
	}

	// The group must never check out the team's repositories.
	for _, repo := range group.Repos {
		if strings.Contains(repo.URL, "alcove-ai/alcove") && !strings.Contains(repo.URL, "alcove-tests") {
			t.Errorf("repo group checks out the team repository %s", repo.URL)
		}
	}
}

func TestStagingFixtureWorkflow(t *testing.T) {
	workflows := parseAllFixtures(t, "workflows", ParseWorkflowDefinition)

	wf, ok := workflows["staging-suite-workflow.yml"]
	if !ok {
		t.Fatalf("fixture workflow is missing")
	}
	if wf.Name != "alcove-suite-workflow-fixture" {
		t.Errorf("workflow name = %q", wf.Name)
	}

	// The trigger must be a labeled issue on the fixture repository only.
	gh := wf.Trigger.GitHub
	if gh == nil {
		t.Fatalf("workflow trigger must be a github trigger")
	}
	if len(gh.Repos) != 1 || gh.Repos[0] != "alcove-ai/alcove-tests" {
		t.Errorf("workflow trigger repos = %v; must be exactly the fixture repository alcove-ai/alcove-tests", gh.Repos)
	}
	if !containsStr(gh.Labels, "staging-suite-fixture") || !containsStr(gh.Events, "issues") || !containsStr(gh.Actions, "labeled") {
		t.Errorf("workflow trigger must be a labeled issue event carrying the fixture label: %+v", gh)
	}

	// The agent step must reference an agent the same fixture branch defines.
	agents := parseAllFixtures(t, "agents", ParseAgentDefinition)
	agentNames := make(map[string]bool)
	for _, a := range agents {
		agentNames[a.Name] = true
	}

	var agentStep, bridgeStep *WorkflowStep
	for i := range wf.Workflow {
		s := &wf.Workflow[i]
		switch s.Type {
		case "agent":
			agentStep = s
		case "bridge":
			bridgeStep = s
		}
	}
	if agentStep == nil || bridgeStep == nil {
		t.Fatalf("workflow must have an agent step and a bridge step")
	}
	if !agentNames[agentStep.Agent] {
		t.Errorf("workflow agent step references %q which no fixture agent defines", agentStep.Agent)
	}
	if !containsStr(agentStep.Outputs, "summary") {
		t.Errorf("workflow agent step must declare the summary output the bridge step consumes")
	}
	if bridgeStep.Action != "create-merge-request" {
		t.Errorf("bridge step action = %q, want create-merge-request", bridgeStep.Action)
	}
	body, _ := bridgeStep.Inputs["body"].(string)
	if !strings.Contains(body, "{{steps."+agentStep.ID+".outputs.summary}}") {
		t.Errorf("bridge step must consume the agent step's output; body = %q", body)
	}
	if repo, _ := bridgeStep.Inputs["repo"].(string); repo != "alcove-ai/alcove-tests" {
		t.Errorf("bridge step must target the fixture repository, got %q", repo)
	}
}

func TestStagingFixtureExecutableIsValidSh(t *testing.T) {
	script := loadFixtureYAML(t, "executables", "receiver.sh")

	// Syntax check with a real shell.
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh available for the fixture syntax check")
	}
	tmp := filepath.Join(t.TempDir(), "receiver.sh")
	if err := os.WriteFile(tmp, script, 0o755); err != nil {
		t.Fatalf("writing temp copy of receiver.sh: %v", err)
	}
	if out, err := exec.Command(sh, "-n", tmp).CombinedOutput(); err != nil {
		t.Errorf("receiver.sh fails sh -n: %v\n%s", err, out)
	}

	for _, marker := range []string{
		"ALCOVE-SUITE-EXEC-FIXTURE arg:",
		"ALCOVE_SUITE_FIXTURE_ENV",
		"/tmp/alcove-outputs.json",
	} {
		if !strings.Contains(string(script), marker) {
			t.Errorf("receiver.sh is missing %q", marker)
		}
	}
}

