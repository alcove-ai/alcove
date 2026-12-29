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
			// The timeout must cover the 330 s sleep plus at least 120 s
			// of scheduling slack (a scheduler tick plus a restart gap);
			// 480 (sleep + the suite's 150 s slack) satisfies it.
			if a.Timeout < 330+120 {
				t.Errorf("schedule fixture timeout must be at least the 330 s sleep plus 120 s slack, got %d", a.Timeout)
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
			// The executable downloads itself, so it must go direct:
			// through the Gate the download hits the allowlist, and the
			// enforce mode (the default) answers the CONNECT with 403
			// before the executable ever starts.
			if !a.DirectOutbound {
				t.Errorf("exec fixture must set direct_outbound: its download cannot pass the Gate's allowlist")
			}
			if a.Schedule != nil {
				t.Errorf("exec fixture must not carry a schedule: it is dispatched by the suite only")
			}
		},
		"staging-suite-timeout.yml": func(a *AgentDefinition) {
			// The timeout must leave room for a slow pod start: both
			// enforcement paths count from the session's start, and a
			// start slower than the timeout would stop the run before
			// the marker is printed, making the suite red on a slow
			// start instead of on a real break. At least 120 s of
			// start slack; the sleep must exceed the timeout.
			if a.Timeout < 120 {
				t.Errorf("timeout fixture timeout must leave room for a slow pod start (at least 120 s), got %d", a.Timeout)
			}
			if a.Timeout >= 600 {
				t.Errorf("timeout fixture must exceed its 600 s sleep, got %d", a.Timeout)
			}
			joined := strings.Join(a.Executable.Args, " ")
			if !strings.Contains(joined, "sleep 600") {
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
		"staging-suite-gitlab.yml": func(a *AgentDefinition) {
			if a.Executable == nil {
				t.Fatalf("gitlab fixture has no executable")
			}
			if !a.DirectOutbound {
				t.Errorf("gitlab fixture must set direct_outbound: it authenticates on its own")
			}
			// The GitLab target reaches the run through one credential
			// only; the definition must stay free of any host, project
			// path or secret.
			joined := strings.Join(a.Executable.Args, " ")
			if strings.Contains(joined, "http://") || strings.Contains(joined, "https://") {
				t.Errorf("gitlab fixture must not hardcode a URL; the target comes from its credential env")
			}
			if !strings.Contains(joined, "PRIVATE-TOKEN: $token") {
				t.Errorf("gitlab fixture must read the token from its credential env, not inline")
			}
			if a.Credentials["ALCOVE_SUITE_GITLAB_CRED"] != "alcove-suite-gitlab-test" {
				t.Errorf("gitlab fixture must map one credential name to the env var, got %v", a.Credentials)
			}
			if a.Schedule != nil {
				t.Errorf("gitlab fixture must not carry a schedule: it is dispatched by the suite and its workflow only")
			}
			if !strings.Contains(joined, "alcove-outputs.json") {
				t.Errorf("gitlab fixture must write the branch and project to the step outputs file")
			}
		},
		"staging-suite-model.yml": func(a *AgentDefinition) {
			if a.Prompt == "" || a.Executable != nil {
				t.Errorf("model fixture must be a prompt agent (its dispatch is exactly one model call)")
			}
			// No dev container and no repo group: anything else in the
			// run would make the proxy-log assertion ambiguous.
			if a.DevContainer != nil || a.RepoGroup != "" {
				t.Errorf("model fixture must have no dev container and no repo group")
			}
			if !strings.Contains(a.Prompt, "ALCOVE-SUITE-MODEL-FIXTURE") {
				t.Errorf("model fixture prompt must carry the suite marker")
			}
			if a.Schedule != nil {
				t.Errorf("model fixture must not carry a schedule: it is dispatched by the suite only")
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

func TestStagingFixtureWorkflow(t *testing.T) {
	workflows := parseAllFixtures(t, "workflows", ParseWorkflowDefinition)

	def, ok := workflows["staging-suite-workflow.yml"]
	if !ok {
		t.Fatalf("fixture workflow is missing")
	}
	if def.Name != "alcove-suite-workflow-fixture" {
		t.Errorf("workflow fixture name = %q", def.Name)
	}
	if len(def.Workflow) != 2 {
		t.Fatalf("workflow fixture must have exactly the agent step and the bridge step, got %d", len(def.Workflow))
	}
	publish, openMR := def.Workflow[0], def.Workflow[1]
	if publish.Agent != "alcove-suite-gitlab-fixture" || publish.Type == "bridge" {
		t.Errorf("the first step must be the gitlab fixture agent step, got %+v", publish)
	}
	if openMR.Type != "bridge" || openMR.Action != "create-merge-request" {
		t.Errorf("the second step must be the create-merge-request bridge action, got %+v", openMR)
	}
	if openMR.Depends != "publish.Succeeded" {
		t.Errorf("the bridge step must depend on the agent step succeeding, got %q", openMR.Depends)
	}
	// The bridge step consumes a real produced output: the branch the
	// agent step pushes, and the project it read from its credential.
	if openMR.Inputs["source_branch"] != "{{steps.publish.outputs.branch}}" {
		t.Errorf("the bridge step must template the agent step's branch output, got %v", openMR.Inputs["source_branch"])
	}
	if openMR.Inputs["project"] != "{{steps.publish.outputs.project}}" {
		t.Errorf("the bridge step must template the agent step's project output, got %v", openMR.Inputs["project"])
	}
	// Nothing internal in the definition: the project comes from the
	// agent step's output, never a literal.
	for k, v := range openMR.Inputs {
		if s, ok := v.(string); ok && (strings.Contains(s, "http://") || strings.Contains(s, "https://")) {
			t.Errorf("workflow fixture input %s must not hardcode a URL: %q", k, s)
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

	// The group must never check out the team's repositories: every repo
	// must be the fixture repository's exact clone URL.
	if len(group.Repos) == 0 {
		t.Errorf("fixture repo group checks out no repository")
	}
	for _, repo := range group.Repos {
		if repo.URL != "https://github.com/alcove-ai/alcove-tests.git" {
			t.Errorf("repo group checks out a non-fixture repository %s", repo.URL)
		}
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

