package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCategorize(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{"TASK_ID", "Infrastructure"},
		{"SESSION_ID", "Infrastructure"},
		{"ANTHROPIC_API_KEY", "LLM Provider"},
		{"CLAUDE_MODEL", "LLM Provider"},
		{"GITHUB_TOKEN", "SCM Tokens"},
		{"JIRA_TOKEN", "SCM Tokens"},
		{"GITHUB_API_URL", "SCM Gateway URLs"},
		{"HTTP_PROXY", "Network Proxy"},
		{"ALCOVE_PLUGINS", "Plugins & Catalog"},
		{"GIT_AUTHOR_NAME", "Git Config"},
		{"HOME", "Runtime"},
		{"PATH", "Runtime"},
		{"MY_API_KEY", "Generic Secrets"},
		{"CUSTOM_SECRET", "Generic Secrets"},
		{"DB_PASSWORD", "Generic Secrets"},
		{"SUMO_ACCESS_ID", "Generic Secrets"},
		{"SUMO_ACCESS_KEY", "Generic Secrets"},
		{"SUMO_API_URL", "SCM Gateway URLs"},
		{"SOME_RANDOM_VAR", "Other"},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := categorize(tt.key)
			if got != tt.want {
				t.Errorf("categorize(%q) = %q, want %q", tt.key, got, tt.want)
			}
		})
	}
}

func TestIsDummy(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"alcove-session-abc123", true},
		{"alcove-session-f8a3b2c1-1234-5678-9abc-def012345678", true},
		{"sk-placeholder-routed-through-gate", true},
		{"sk-ant-real-token", false},
		{"ghp_realtoken123", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got := isDummy(tt.value)
			if got != tt.want {
				t.Errorf("isDummy(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestIsGateProxy(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"http://gate-abc123:8443", true},
		{"http://gate-abc123:8443/github", true},
		{"http://localhost:8080", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got := isGateProxy(tt.value)
			if got != tt.want {
				t.Errorf("isGateProxy(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		key, value string
		want       string
	}{
		{"GITHUB_TOKEN", "alcove-session-abc", "dummy"},
		{"ANTHROPIC_API_KEY", "sk-placeholder-routed-through-gate", "dummy"},
		{"ANTHROPIC_BASE_URL", "http://gate-abc:8443", "gate-proxy"},
		{"MY_API_KEY", "sk-real-secret", "sensitive"},
		{"CUSTOM_SECRET", "real-value", "sensitive"},
		{"SESSION_TOKEN", "real-session-token", "sensitive"},
		{"SUMO_ACCESS_ID", "suABCDEF12345678", "sensitive"},
		{"SUMO_ACCESS_KEY", "real-sumo-access-key", "sensitive"},
		{"SUMO_API_URL", "https://api.sumologic.com/api", "safe"},
		{"SUMO_ACCESS_KEY", "alcove-session-abc123", "dummy"},
		{"TASK_ID", "abc-123", "safe"},
		{"HOME", "/home/skiff", "safe"},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := classify(tt.key, tt.value)
			if got != tt.want {
				t.Errorf("classify(%q, %q) = %q, want %q", tt.key, tt.value, got, tt.want)
			}
		})
	}
}

func TestMask(t *testing.T) {
	tests := []struct {
		value string
		want  string
	}{
		{"sk-ant-real-long-token-here", "sk-ant-r..."},
		{"short", "***"},
		{"12345678", "***"},
		{"123456789", "12345678..."},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got := mask(tt.value)
			if got != tt.want {
				t.Errorf("mask(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestCheckInstallationOutsideSkiff(t *testing.T) {
	// Ensure TASK_ID is unset
	t.Setenv("TASK_ID", "")
	os.Unsetenv("TASK_ID")
	report := checkInstallation()
	if report != nil {
		t.Error("expected nil report outside Skiff")
	}
}

func TestCheckInstallationInsideSkiff(t *testing.T) {
	t.Setenv("TASK_ID", "test-123")
	t.Setenv("ALCOVE_PLUGINS", `[{"name":"code-review","source":"claude-plugins-official"}]`)
	t.Setenv("ALCOVE_SKILL_REPOS", `[{"url":"https://github.com/org/skills","name":"my-skills"}]`)
	t.Setenv("ALCOVE_MCP_CONFIG", `{"github":{"command":"npx"}}`)
	// Use a temp dir as HOME so we don't pick up the real ~/.claude.json
	t.Setenv("HOME", t.TempDir())

	report := checkInstallation()
	if report == nil {
		t.Fatal("expected non-nil report inside Skiff")
	}
	if len(report.Plugins) != 1 {
		t.Errorf("expected 1 plugin, got %d", len(report.Plugins))
	}
	if report.Plugins[0].Name != "code-review" {
		t.Errorf("expected plugin name 'code-review', got %q", report.Plugins[0].Name)
	}
	if len(report.SkillRepos) != 1 {
		t.Errorf("expected 1 skill repo, got %d", len(report.SkillRepos))
	}
	if len(report.MCPServers) != 1 {
		t.Errorf("expected 1 MCP server, got %d", len(report.MCPServers))
	}
}

// Every credential variable the staging fixtures map must be classified
// as sensitive. The names are read from the fixtures, so a new one is
// covered when it lands.
func TestStagingFixtureCredentialVarsAreSensitive(t *testing.T) {
	fixtureRoot := filepath.Join("..", "..", "staging-tests", "fixtures", ".alcove")

	// Every credentials: key in every fixture agent definition.
	entries, err := os.ReadDir(filepath.Join(fixtureRoot, "agents"))
	if err != nil {
		t.Fatalf("reading fixture agents: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(fixtureRoot, "agents", e.Name()))
		if err != nil {
			t.Fatalf("reading fixture agent %s: %v", e.Name(), err)
		}
		var def struct {
			Credentials map[string]string `yaml:"credentials"`
		}
		if err := yaml.Unmarshal(data, &def); err != nil {
			t.Fatalf("parsing fixture agent %s: %v", e.Name(), err)
		}
		for name := range def.Credentials {
			if got := classify(name, "sample-value"); got != "sensitive" {
				t.Errorf("fixture agent %s maps credential env %q, but classify says %q: the value would not be masked", e.Name(), name, got)
			}
		}
	}

	// Every credential variable the fixture executable echoes: the
	// receiver prints the values its run received, so each name must
	// classify as sensitive too.
	script, err := os.ReadFile(filepath.Join(fixtureRoot, "executables", "receiver.sh"))
	if err != nil {
		t.Fatalf("reading receiver.sh: %v", err)
	}
	for _, m := range regexp.MustCompile(`ALCOVE_SUITE_[A-Z0-9_]*CREDENTIAL[A-Z0-9_]*`).FindAll(script, -1) {
		if got := classify(string(m), "sample-value"); got != "sensitive" {
			t.Errorf("receiver.sh echoes credential env %q, but classify says %q: the value would not be masked", m, got)
		}
	}
}
