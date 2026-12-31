package bridge

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alcove-ai/alcove/internal"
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
			// path or secret. The one allowed URL is the pinned CA
			// bundle on this repository's public raw endpoint, which is
			// not the GitLab target and carries no secret.
			joined := strings.Join(a.Executable.Args, " ")
			joined = strings.ReplaceAll(joined,
				"https://raw.githubusercontent.com/alcove-ai/alcove/43087964034ba2c90e5b7d2572a8bf4244214a68/build/certs/redhat-internal-ca-bundle.pem",
				"<pinned-ca-bundle-url>")
			if strings.Contains(joined, "http://") || strings.Contains(joined, "https://") {
				t.Errorf("gitlab fixture must not hardcode a URL; the target comes from its credential env")
			}
			if !strings.Contains(joined, "PRIVATE-TOKEN: $token") {
				t.Errorf("gitlab fixture must read the token from its credential env, not inline")
			}
			if a.Credentials["ALCOVE_SUITE_GITLAB_CREDENTIAL"] != "alcove-suite-gitlab-test" {
				t.Errorf("gitlab fixture must map one credential name to the env var, got %v", a.Credentials)
			}
			if a.Schedule != nil {
				t.Errorf("gitlab fixture must not carry a schedule: it is dispatched by the suite and its workflow only")
			}
			if !strings.Contains(joined, "alcove-outputs.json") {
				t.Errorf("gitlab fixture must write the branch and project to the step outputs file")
			}
			// The commit goes through the GitLab commits API the way the
			// real one demands it: a JSON body (the actions as a JSON
			// array) and the project path URL-encoded (%2F) in the URL.
			if !strings.Contains(joined, `Content-Type: application/json`) {
				t.Errorf("gitlab fixture must post the commit as a JSON body")
			}
			if !strings.Contains(joined, "enc_project=${project//\\//%2F}") {
				t.Errorf("gitlab fixture must URL-encode the project path (%%2F) in the API URL")
			}
			if strings.Contains(joined, "data-urlencode") {
				t.Errorf("gitlab fixture must not post form-encoded data")
			}
			// The GitLab call verifies TLS against a CA bundle downloaded
			// from this repository at a pinned commit: certificate checks
			// stay on, and a failed download reports its own line and
			// exit code so it is never mistaken for a publishing failure.
			if !strings.Contains(joined, `--cacert "$ca"`) {
				t.Errorf("gitlab fixture must pass the downloaded CA bundle with --cacert")
			}
			if strings.Contains(joined, " -k ") || strings.HasSuffix(strings.TrimSpace(joined), " -k") {
				t.Errorf("gitlab fixture must not disable certificate verification")
			}
			if !strings.Contains(joined, "fail reason=ca-bundle-download") {
				t.Errorf("gitlab fixture must report a failed CA bundle download with its own marker line")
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
			if a.EnforcementMode != "monitor" {
				t.Errorf("model fixture must pin enforcement_mode: monitor (the check asserts the call was routed and logged, not that anything blocked it), got %q", a.EnforcementMode)
			}
			if a.Model != "claude-haiku-4-5@20251001" {
				t.Errorf("model fixture must pin a dated model name (the dispatcher fallback is undated and Vertex rejects it), got %q", a.Model)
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
			// The fixture carries no github service scope (the
			// dispatcher adds a service to the Gate's scope only when
			// a team credential for it resolves, and none does here),
			// so in enforce mode the Gate denies the run's own
			// repository clone; monitor mode lets the clone through
			// and logs it. The dev-container-tests job proves the
			// clone itself through a real Gate with these settings.
			if a.EnforcementMode != "monitor" {
				t.Errorf("prompt fixture must pin enforcement_mode: monitor (with no github scope, enforce mode denies the run's own repo clone), got %q", a.EnforcementMode)
			}
			if a.DevContainer == nil || a.DevContainer.Image == "" {
				t.Errorf("prompt fixture must use a dev container")
			}
			// The shim is baked into the project's own dev image, never
			// injected: an arbitrary public image has no exec endpoint on
			// 9090, so the fixture must use this one.
			if a.DevContainer.Image != "ghcr.io/alcove-ai/alcove-dev:latest" {
				t.Errorf("prompt fixture must use the project's dev image (the shim is baked into it), got %q", a.DevContainer.Image)
			}
			if strings.Contains(a.Prompt, "ALCOVE-SUITE-PROMPT-FIXTURE") == false {
				t.Errorf("prompt fixture prompt must carry the suite marker")
			}
			// The prompt must wait for the shim's healthz (the image
			// starts PostgreSQL before the shim) and reach the dev
			// container through the exec endpoint, the route every
			// prompt agent uses.
			if !strings.Contains(a.Prompt, "$DEV_CONTAINER_HOST") ||
				!strings.Contains(a.Prompt, "/healthz") ||
				!strings.Contains(a.Prompt, "/exec") ||
				!strings.Contains(a.Prompt, "/workspace/README.md") {
				t.Errorf("prompt fixture must wait for healthz and run its proofs through the exec endpoint")
			}
			// The os-release ID is the dev-container proof, so the prompt
			// must never name it; and the image floats with latest, so no
			// VERSION_ID may be asserted anywhere.
			if strings.Contains(a.Prompt, "ID=debian") {
				t.Errorf("prompt fixture prompt must not name the os-release ID the suite checks for")
			}
			if strings.Contains(a.Prompt, "VERSION_ID") {
				t.Errorf("prompt fixture must not assert VERSION_ID: the dev image floats with latest and a newer Debian must not stop a release")
			}
			if a.Model != "claude-haiku-4-5@20251001" {
				t.Errorf("prompt fixture must pin a dated model name (the dispatcher fallback is undated and Vertex rejects it), got %q", a.Model)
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

// TestStagingSuiteJSONDrift pins the exact JSON shapes the staging
// suite's workflow-run check greps for, by marshaling the real API
// types the Bridge serves. The suite parses responses with grep, so
// any drift between its patterns and the real marshaling (field order,
// omitempty fields, the sorted map keys of a respondJSON map) breaks
// the check on the real staging while a hand-written fake still passes.
// This test fails the moment that happens (goal
// alcove-ai/alcove-goals#11).
func TestStagingSuiteJSONDrift(t *testing.T) {
	// A bridge step: no session (session_id is omitempty), the engine's
	// "completed" status, empty outputs omitted. The suite greps the
	// step_id and status as adjacent substrings.
	bridgeStep := WorkflowRunStep{
		ID: "step-row-id", RunID: "run-id", StepID: "open-mr",
		Status: "completed", Iteration: 1,
	}
	b, err := json.Marshal(bridgeStep)
	if err != nil {
		t.Fatalf("marshaling bridge step: %v", err)
	}
	if !strings.Contains(string(b), `"step_id":"open-mr","status":"completed"`) {
		t.Errorf("bridge step marshals as %s: the suite's adjacency grep for step_id+status no longer matches", b)
	}
	if strings.Contains(string(b), `"session_id"`) {
		t.Errorf("bridge step marshals as %s: a bridge step must not carry a session_id", b)
	}

	// An agent step: session_id sits between step_id and status, and
	// the outputs map follows, its keys sorted (branch before project).
	agentStep := WorkflowRunStep{
		ID: "step-row-id", RunID: "run-id", StepID: "publish",
		SessionID: "session-id", Status: "completed",
		Outputs: map[string]interface{}{
			"branch":  "alcove-suite-gitlab-0123456789ab",
			"project": "group/project",
		},
		Iteration: 1,
	}
	b, err = json.Marshal(agentStep)
	if err != nil {
		t.Fatalf("marshaling agent step: %v", err)
	}
	for _, want := range []string{
		`"step_id":"publish","session_id":"session-id","status":"completed"`,
		`"outputs":{"branch":"alcove-suite-gitlab-0123456789ab","project":"group/project"}`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("agent step marshals as %s: missing %q", b, want)
		}
	}

	// The run detail response: respondJSON marshals its map with sorted
	// keys, so "steps" precedes "workflow_run", and the run's own
	// status appears inside the workflow_run object before its nested
	// step_outputs map. The suite reads the run's status only from
	// there, never off the first status-looking hit in the body.
	run := WorkflowRun{
		ID: "run-id", WorkflowID: "wf-id", Status: "completed",
		StepOutputs: map[string]interface{}{
			"publish": map[string]interface{}{"branch": "b"},
		},
		TeamID: "team", CreatedAt: time.Unix(0, 0).UTC(),
	}
	steps := []WorkflowRunStep{agentStep, bridgeStep}
	b, err = json.Marshal(map[string]interface{}{
		"workflow_run": run, "steps": steps})
	if err != nil {
		t.Fatalf("marshaling run detail: %v", err)
	}
	if !strings.HasPrefix(string(b), `{"steps":`) {
		t.Errorf("run detail marshals as %s: steps must precede workflow_run (sorted map keys)", b)
	}
	if !strings.Contains(string(b), `"workflow_run":{"id":"run-id","workflow_id":"wf-id","status":"completed"`) {
		t.Errorf("run detail marshals as %s: the suite's object-scoped status grep no longer matches", b)
	}

	// The workflows list: a stored definition embeds the whole workflow
	// between "name" and "id", so the two are never adjacent. The suite
	// takes the first uuid-shaped id after the workflow's own name;
	// nothing inside the embedded definition may look like one.
	def := StoredWorkflowDefinition{
		WorkflowDefinition: WorkflowDefinition{
			Name: "alcove-suite-workflow-fixture",
			Workflow: []WorkflowStep{
				{ID: "publish", Agent: "alcove-suite-gitlab-fixture"},
				{ID: "open-mr", Type: "bridge", Action: "create-merge-request",
					Depends: "publish.Succeeded"},
			},
		},
		ID:         "01234567-89ab-cdef-0123-456789abcdef",
		SourceKey:  "fixture",
		LastSynced: time.Unix(0, 0).UTC(),
	}
	b, err = json.Marshal(def)
	if err != nil {
		t.Fatalf("marshaling stored workflow definition: %v", err)
	}
	if strings.Contains(string(b), `"name":"alcove-suite-workflow-fixture","id":"`) {
		t.Errorf("stored workflow definition marshals as %s: name and id became adjacent; the suite's tail grep assumption needs revisiting", b)
	}
	tail := string(b[strings.Index(string(b), `"name":"alcove-suite-workflow-fixture"`):])
	firstID := regexp.MustCompile(`"id":"[0-9a-f-]{36}"`).FindString(tail)
	if firstID != `"id":"01234567-89ab-cdef-0123-456789abcdef"` {
		t.Errorf("the first id-shaped field after the workflow's name is %q, not the stored definition's id", firstID)
	}
}

// TestCanaryFixtureIsStagingSubset pins the production canary fixture set
// (goal 11 criterion 8): every file under fixtures/canary/.alcove must be
// byte-identical to its staging counterpart, and the set must contain
// exactly the GitLab agent, its workflow and the repo group — no schedules,
// no other fixtures — so syncing it to the production install brings only
// the canary's own definitions and never drifts from the staging copies.
func TestCanaryFixtureIsStagingSubset(t *testing.T) {
	want := map[string]bool{
		"agents/staging-suite-gitlab.yml":             true,
		"workflows/staging-suite-workflow.yml":        true,
		"repo-groups/staging-suite-fixture-group.yml": true,
	}
	const canaryRoot = "../../staging-tests/fixtures/canary/.alcove"
	for dir := range map[string]bool{"agents": true, "workflows": true, "repo-groups": true} {
		entries, err := os.ReadDir(filepath.Join(canaryRoot, dir))
		if err != nil {
			t.Fatalf("reading canary fixture dir %s: %v", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			rel := dir + "/" + e.Name()
			if !want[rel] {
				t.Errorf("canary fixture %s is not part of the canary set", rel)
				continue
			}
			want[rel] = false
		}
	}
	for rel, missing := range want {
		if missing {
			t.Errorf("canary fixture %s is missing", rel)
			continue
		}
		staging, err := os.ReadFile(filepath.Join(fixtureRoot, rel))
		if err != nil {
			t.Fatalf("reading staging fixture %s: %v", rel, err)
		}
		canary, err := os.ReadFile(filepath.Join(canaryRoot, rel))
		if err != nil {
			t.Fatalf("reading canary fixture %s: %v", rel, err)
		}
		if string(staging) != string(canary) {
			t.Errorf("canary fixture %s differs from the staging copy; copy it again", rel)
		}
	}
}

// The staging suite's model-call check finds the model call's own proxy-log
// entry with the shell pattern proxy_log_model_entry greps for
// (staging-tests/run.sh):
//
//	\{[^}]*"service":"llm"[^}]*"decision":"allow"[^}]*\}
//
// The Gate writes internal.ProxyLogEntry rows and the Bridge's proxy-log
// endpoint serves them as {"session_id", "proxy_log"}. This test marshals a
// real entry the way that endpoint answers and matches the suite's pattern
// against the exact bytes the check reads, so the pattern cannot drift from
// the entry shape again (it once grepped for a "type" field the entry never
// had, and could never pass on the real staging). Entries the model call did
// not make must not match: that is the "own entry" half of the check.
func TestStagingSuiteModelCallProxyLogPattern(t *testing.T) {
	pattern := regexp.MustCompile(`\{[^}]*"service":"llm"[^}]*"decision":"allow"[^}]*\}`)

	proxyLogBody := func(entries ...internal.ProxyLogEntry) []byte {
		t.Helper()
		rows := make([]json.RawMessage, 0, len(entries))
		for _, e := range entries {
			row, err := json.Marshal(e)
			if err != nil {
				t.Fatalf("marshaling ProxyLogEntry: %v", err)
			}
			rows = append(rows, row)
		}
		body, err := json.Marshal(struct {
			SessionID string            `json:"session_id"`
			ProxyLog  []json.RawMessage `json:"proxy_log"`
		}{SessionID: "528a5f8f-4606-40bd-94e0-bbc30a285d73", ProxyLog: rows})
		if err != nil {
			t.Fatalf("marshaling proxy-log body: %v", err)
		}
		return body
	}

	modelCall := internal.ProxyLogEntry{
		Timestamp:  time.Date(2026, 12, 28, 19, 49, 0, 0, time.UTC),
		Method:     "POST",
		URL:        "https://model.provider.invalid/v1/messages",
		Service:    "llm",
		Operation:  "v1/messages",
		Decision:   "allow",
		StatusCode: 200,
		SessionID:  "528a5f8f-4606-40bd-94e0-bbc30a285d73",
	}

	if !pattern.Match(proxyLogBody(modelCall)) {
		t.Errorf("the suite's pattern does not match the body the proxy-log endpoint serves for a real allowed model call")
	}

	// An unrelated entry in the same log must not pass the check: only
	// entries that are the model call's own (service llm, decision allow)
	// count.
	unrelated := modelCall
	unrelated.URL = "https://github.com/alcove-ai/alcove-tests.git/git-upload-pack"
	unrelated.Service = "github"
	unrelated.Operation = "git"
	if pattern.Match(proxyLogBody(unrelated)) {
		t.Errorf("the suite's pattern matches an unrelated (github) entry; the check must look for the model call's own entry")
	}

	// A model call the Gate denied is not an allowed model call either.
	denied := modelCall
	denied.Decision = "deny"
	if pattern.Match(proxyLogBody(denied)) {
		t.Errorf("the suite's pattern matches a denied model call; only decision allow passes")
	}

	// The late-arrival case: the check polls, so an empty log followed by
	// the entry is the pass route; an empty log alone never matches.
	if pattern.Match(proxyLogBody()) {
		t.Errorf("the suite's pattern matches an empty proxy log")
	}
}
