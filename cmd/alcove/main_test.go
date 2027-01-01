package main

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestPrintTeamContext(t *testing.T) {
	// Create a test command with proper flags
	createTestCommand := func() *cobra.Command {
		cmd := &cobra.Command{}
		cmd.PersistentFlags().String("team", "", "")
		cmd.PersistentFlags().String("profile", "", "")
		cmd.PersistentFlags().String("output", "", "")
		return cmd
	}

	t.Run("team from flag", func(t *testing.T) {
		cmd := createTestCommand()
		cmd.ParseFlags([]string{"--team", "test-team"})

		// The printTeamContext function should execute without error
		printTeamContext(cmd)

		// For this test, we just verify that resolveTeamName returns the expected value
		teamName := resolveTeamName(cmd)
		if teamName != "test-team" {
			t.Errorf("resolveTeamName() = %q, expected %q", teamName, "test-team")
		}
	})

	t.Run("no team configured", func(t *testing.T) {
		// Setup isolated config environment
		setupConfigDir(t)
		t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

		cmd := createTestCommand()

		printTeamContext(cmd)

		// Verify that no team is resolved
		teamName := resolveTeamName(cmd)
		if teamName != "" {
			t.Errorf("resolveTeamName() = %q, expected empty string", teamName)
		}
	})

	t.Run("json output skips context", func(t *testing.T) {
		cmd := createTestCommand()
		cmd.ParseFlags([]string{"--team", "test-team", "--output", "json"})

		printTeamContext(cmd)

		// Verify that isJSONOutput returns true
		if !isJSONOutput(cmd) {
			t.Error("isJSONOutput() should return true for --output json")
		}
	})
}

func TestValidateProxyURL(t *testing.T) {
	tests := []struct {
		name      string
		proxyURL  string
		expectErr bool
	}{
		{"valid http proxy", "http://proxy.example.com:8080", false},
		{"valid https proxy", "https://proxy.example.com:8080", false},
		{"valid proxy with auth", "http://user:pass@proxy.example.com:8080", false},
		{"invalid scheme", "ftp://proxy.example.com:8080", true},
		{"missing host", "http://", true},
		{"invalid URL", "not-a-url", true},
		{"no scheme", "proxy.example.com:8080", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProxyURL(tt.proxyURL)
			if (err != nil) != tt.expectErr {
				t.Errorf("validateProxyURL(%q) error = %v, expectErr %v", tt.proxyURL, err, tt.expectErr)
			}
		})
	}
}

func TestParseNoProxy(t *testing.T) {
	tests := []struct {
		name     string
		noProxy  string
		expected []string
	}{
		{"empty string", "", []string{}},
		{"single host", "example.com", []string{"example.com"}},
		{"multiple hosts", "example.com,localhost,192.168.1.1", []string{"example.com", "localhost", "192.168.1.1"}},
		{"with spaces", "example.com, localhost , 192.168.1.1 ", []string{"example.com", "localhost", "192.168.1.1"}},
		{"with empty entries", "example.com,,localhost", []string{"example.com", "localhost"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseNoProxy(tt.noProxy)
			if len(result) != len(tt.expected) {
				t.Errorf("parseNoProxy(%q) length = %d, expected %d", tt.noProxy, len(result), len(tt.expected))
				return
			}
			for i, v := range result {
				if v != tt.expected[i] {
					t.Errorf("parseNoProxy(%q)[%d] = %q, expected %q", tt.noProxy, i, v, tt.expected[i])
				}
			}
		})
	}
}

func TestShouldUseProxy(t *testing.T) {
	tests := []struct {
		name      string
		targetURL string
		noProxy   []string
		expected  bool
	}{
		{"no exclusions", "https://api.example.com", []string{}, true},
		{"exact host match", "https://example.com", []string{"example.com"}, false},
		{"exact host:port match", "https://example.com:8080", []string{"example.com:8080"}, false},
		{"domain suffix match", "https://api.example.com", []string{".example.com"}, false},
		{"wildcard domain match", "https://api.example.com", []string{"*.example.com"}, false},
		{"no match", "https://other.com", []string{"example.com"}, true},
		{"IP match", "https://192.168.1.1", []string{"192.168.1.1"}, false},
		{"CIDR match", "https://192.168.1.1", []string{"192.168.1.0/24"}, false},
		{"port-only match", "https://example.com:8080", []string{"8080"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shouldUseProxy(tt.targetURL, tt.noProxy)
			if result != tt.expected {
				t.Errorf("shouldUseProxy(%q, %v) = %t, expected %t", tt.targetURL, tt.noProxy, result, tt.expected)
			}
		})
	}
}

func TestResolveProxyConfig(t *testing.T) {
	// Helper function to create a command with proper flags
	createTestCommand := func() *cobra.Command {
		cmd := &cobra.Command{}
		cmd.PersistentFlags().String("proxy-url", "", "")
		cmd.PersistentFlags().String("no-proxy", "", "")
		cmd.PersistentFlags().String("profile", "", "")
		return cmd
	}

	// Test with flags
	t.Run("flags override environment", func(t *testing.T) {
		// Clean up environment first
		for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			t.Setenv(env, "")
		}

		t.Setenv("HTTP_PROXY", "http://env.proxy:8080")
		t.Setenv("NO_PROXY", "env.example.com")

		cmd := createTestCommand()
		cmd.SetArgs([]string{"--proxy-url", "http://flag.proxy:8080", "--no-proxy", "flag.example.com"})
		cmd.ParseFlags([]string{"--proxy-url", "http://flag.proxy:8080", "--no-proxy", "flag.example.com"})

		config, err := resolveProxyConfig(cmd)
		if err != nil {
			t.Fatalf("resolveProxyConfig() error = %v", err)
		}
		if config.ProxyURL != "http://flag.proxy:8080" {
			t.Errorf("ProxyURL = %q, expected %q", config.ProxyURL, "http://flag.proxy:8080")
		}
		if len(config.NoProxy) != 1 || config.NoProxy[0] != "flag.example.com" {
			t.Errorf("NoProxy = %v, expected [%q]", config.NoProxy, "flag.example.com")
		}
	})

	// Test with environment variables
	t.Run("environment variables", func(t *testing.T) {
		// Clean up environment first
		for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			t.Setenv(env, "")
		}

		t.Setenv("HTTP_PROXY", "http://env.proxy:8080")
		t.Setenv("NO_PROXY", "env.example.com")

		cmd := createTestCommand()

		config, err := resolveProxyConfig(cmd)
		if err != nil {
			t.Fatalf("resolveProxyConfig() error = %v", err)
		}
		if config.ProxyURL != "http://env.proxy:8080" {
			t.Errorf("ProxyURL = %q, expected %q", config.ProxyURL, "http://env.proxy:8080")
		}
		if len(config.NoProxy) != 1 || config.NoProxy[0] != "env.example.com" {
			t.Errorf("NoProxy = %v, expected [%q]", config.NoProxy, "env.example.com")
		}
	})

	// Test HTTPS_PROXY precedence
	t.Run("HTTPS_PROXY precedence over HTTP_PROXY", func(t *testing.T) {
		// Clean up environment first
		for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			t.Setenv(env, "")
		}

		t.Setenv("HTTP_PROXY", "http://http.proxy:8080")
		t.Setenv("HTTPS_PROXY", "https://https.proxy:8080")

		cmd := createTestCommand()

		config, err := resolveProxyConfig(cmd)
		if err != nil {
			t.Fatalf("resolveProxyConfig() error = %v", err)
		}
		if config.ProxyURL != "https://https.proxy:8080" {
			t.Errorf("ProxyURL = %q, expected %q", config.ProxyURL, "https://https.proxy:8080")
		}
	})

	// Test invalid proxy URL from flag
	t.Run("invalid proxy URL from flag", func(t *testing.T) {
		// Clean up environment first
		for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			t.Setenv(env, "")
		}

		cmd := createTestCommand()
		cmd.ParseFlags([]string{"--proxy-url", "invalid-url"})

		_, err := resolveProxyConfig(cmd)
		if err == nil {
			t.Error("Expected error for invalid proxy URL, got nil")
		}
	})

	// Test invalid proxy URL from environment
	t.Run("invalid proxy URL from environment", func(t *testing.T) {
		// Clean up environment first
		for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			t.Setenv(env, "")
		}

		t.Setenv("HTTP_PROXY", "invalid-url")

		cmd := createTestCommand()

		_, err := resolveProxyConfig(cmd)
		if err == nil {
			t.Error("Expected error for invalid proxy URL from environment, got nil")
		}
	})

	// Test no configuration
	t.Run("no proxy configuration", func(t *testing.T) {
		// Clean up environment first
		for _, env := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			t.Setenv(env, "")
		}
		// Isolate from user config file
		tmpDir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", tmpDir)
		t.Setenv("HOME", filepath.Join(tmpDir, "fakehome"))

		cmd := createTestCommand()

		config, err := resolveProxyConfig(cmd)
		if err != nil {
			t.Fatalf("resolveProxyConfig() error = %v", err)
		}
		if config.ProxyURL != "" {
			t.Errorf("ProxyURL = %q, expected empty string", config.ProxyURL)
		}
		if len(config.NoProxy) != 0 {
			t.Errorf("NoProxy = %v, expected empty slice", config.NoProxy)
		}
	})
}
func setupConfigDir(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	alcoveDir := filepath.Join(tmpDir, "alcove")
	if err := os.MkdirAll(alcoveDir, 0700); err != nil {
		t.Fatalf("creating alcove config dir: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", tmpDir)
	return alcoveDir
}

func TestLoadConfigWithDefaults(t *testing.T) {
	alcoveDir := setupConfigDir(t)

	configYAML := `server: https://alcove.example.com
output: table
username: myuser
password: mypass
proxy_url: http://proxy:3128
no_proxy: localhost,127.0.0.1
defaults:
  repo: https://github.com/org/repo.git
  provider: google-vertex
  model: claude-sonnet-4-20250514
  timeout: 30m
  budget: 5.00
`
	if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
		t.Fatalf("writing config file: %v", err)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	if cfg.Server != "https://alcove.example.com" {
		t.Errorf("expected server %q, got %q", "https://alcove.example.com", cfg.Server)
	}
	if cfg.Output != "table" {
		t.Errorf("expected output %q, got %q", "table", cfg.Output)
	}
	if cfg.Username != "myuser" {
		t.Errorf("expected username %q, got %q", "myuser", cfg.Username)
	}
	if cfg.Password != "mypass" {
		t.Errorf("expected password %q, got %q", "mypass", cfg.Password)
	}
	if cfg.ProxyURL != "http://proxy:3128" {
		t.Errorf("expected proxy_url %q, got %q", "http://proxy:3128", cfg.ProxyURL)
	}
	if cfg.NoProxy != "localhost,127.0.0.1" {
		t.Errorf("expected no_proxy %q, got %q", "localhost,127.0.0.1", cfg.NoProxy)
	}
	if cfg.Defaults.Repo != "https://github.com/org/repo.git" {
		t.Errorf("expected defaults.repo %q, got %q", "https://github.com/org/repo.git", cfg.Defaults.Repo)
	}
	if cfg.Defaults.Provider != "google-vertex" {
		t.Errorf("expected defaults.provider %q, got %q", "google-vertex", cfg.Defaults.Provider)
	}
	if cfg.Defaults.Model != "claude-sonnet-4-20250514" {
		t.Errorf("expected defaults.model %q, got %q", "claude-sonnet-4-20250514", cfg.Defaults.Model)
	}
	if cfg.Defaults.Timeout != "30m" {
		t.Errorf("expected defaults.timeout %q, got %q", "30m", cfg.Defaults.Timeout)
	}
	if cfg.Defaults.Budget != 5.00 {
		t.Errorf("expected defaults.budget %v, got %v", 5.00, cfg.Defaults.Budget)
	}
}

func TestLoadConfigPartial(t *testing.T) {
	alcoveDir := setupConfigDir(t)

	configYAML := `server: https://partial.example.com
defaults:
  repo: https://github.com/org/repo.git
`
	if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
		t.Fatalf("writing config file: %v", err)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	if cfg.Server != "https://partial.example.com" {
		t.Errorf("expected server %q, got %q", "https://partial.example.com", cfg.Server)
	}
	if cfg.Defaults.Repo != "https://github.com/org/repo.git" {
		t.Errorf("expected defaults.repo %q, got %q", "https://github.com/org/repo.git", cfg.Defaults.Repo)
	}

	// All other fields should be zero values
	if cfg.Output != "" {
		t.Errorf("expected output to be empty, got %q", cfg.Output)
	}
	if cfg.Username != "" {
		t.Errorf("expected username to be empty, got %q", cfg.Username)
	}
	if cfg.Password != "" {
		t.Errorf("expected password to be empty, got %q", cfg.Password)
	}
	if cfg.ProxyURL != "" {
		t.Errorf("expected proxy_url to be empty, got %q", cfg.ProxyURL)
	}
	if cfg.NoProxy != "" {
		t.Errorf("expected no_proxy to be empty, got %q", cfg.NoProxy)
	}
	if cfg.Defaults.Provider != "" {
		t.Errorf("expected defaults.provider to be empty, got %q", cfg.Defaults.Provider)
	}
	if cfg.Defaults.Model != "" {
		t.Errorf("expected defaults.model to be empty, got %q", cfg.Defaults.Model)
	}
	if cfg.Defaults.Timeout != "" {
		t.Errorf("expected defaults.timeout to be empty, got %q", cfg.Defaults.Timeout)
	}
	if cfg.Defaults.Budget != 0 {
		t.Errorf("expected defaults.budget to be 0, got %v", cfg.Defaults.Budget)
	}
}

func TestLoadConfigEmpty(t *testing.T) {
	alcoveDir := setupConfigDir(t)

	if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(""), 0600); err != nil {
		t.Fatalf("writing config file: %v", err)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	if cfg.Server != "" {
		t.Errorf("expected server to be empty, got %q", cfg.Server)
	}
	if cfg.Output != "" {
		t.Errorf("expected output to be empty, got %q", cfg.Output)
	}
	if cfg.Username != "" {
		t.Errorf("expected username to be empty, got %q", cfg.Username)
	}
	if cfg.Password != "" {
		t.Errorf("expected password to be empty, got %q", cfg.Password)
	}
	if cfg.ProxyURL != "" {
		t.Errorf("expected proxy_url to be empty, got %q", cfg.ProxyURL)
	}
	if cfg.NoProxy != "" {
		t.Errorf("expected no_proxy to be empty, got %q", cfg.NoProxy)
	}
	if cfg.Defaults.Repo != "" {
		t.Errorf("expected defaults.repo to be empty, got %q", cfg.Defaults.Repo)
	}
	if cfg.Defaults.Provider != "" {
		t.Errorf("expected defaults.provider to be empty, got %q", cfg.Defaults.Provider)
	}
	if cfg.Defaults.Model != "" {
		t.Errorf("expected defaults.model to be empty, got %q", cfg.Defaults.Model)
	}
	if cfg.Defaults.Timeout != "" {
		t.Errorf("expected defaults.timeout to be empty, got %q", cfg.Defaults.Timeout)
	}
	if cfg.Defaults.Budget != 0 {
		t.Errorf("expected defaults.budget to be 0, got %v", cfg.Defaults.Budget)
	}
}

func TestSaveAndLoadConfig(t *testing.T) {
	setupConfigDir(t)

	original := &CLIConfig{
		CLIProfile: CLIProfile{
			Server:   "https://save-test.example.com",
			Output:   "json",
			Username: "testuser",
			Password: "testpass",
			ProxyURL: "http://proxy:8080",
			NoProxy:  "localhost,10.0.0.0/8",
		},
	}
	original.Defaults.Repo = "https://github.com/test/repo.git"
	original.Defaults.Provider = "google-vertex"
	original.Defaults.Model = "claude-sonnet-4-20250514"
	original.Defaults.Timeout = "1h"
	original.Defaults.Budget = 10.50

	if err := saveConfig(original); err != nil {
		t.Fatalf("saveConfig error: %v", err)
	}

	loaded, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig error: %v", err)
	}

	if loaded.Server != original.Server {
		t.Errorf("server: got %q, want %q", loaded.Server, original.Server)
	}
	if loaded.Output != original.Output {
		t.Errorf("output: got %q, want %q", loaded.Output, original.Output)
	}
	if loaded.Username != original.Username {
		t.Errorf("username: got %q, want %q", loaded.Username, original.Username)
	}
	if loaded.Password != original.Password {
		t.Errorf("password: got %q, want %q", loaded.Password, original.Password)
	}
	if loaded.ProxyURL != original.ProxyURL {
		t.Errorf("proxy_url: got %q, want %q", loaded.ProxyURL, original.ProxyURL)
	}
	if loaded.NoProxy != original.NoProxy {
		t.Errorf("no_proxy: got %q, want %q", loaded.NoProxy, original.NoProxy)
	}
	if loaded.Defaults.Repo != original.Defaults.Repo {
		t.Errorf("defaults.repo: got %q, want %q", loaded.Defaults.Repo, original.Defaults.Repo)
	}
	if loaded.Defaults.Provider != original.Defaults.Provider {
		t.Errorf("defaults.provider: got %q, want %q", loaded.Defaults.Provider, original.Defaults.Provider)
	}
	if loaded.Defaults.Model != original.Defaults.Model {
		t.Errorf("defaults.model: got %q, want %q", loaded.Defaults.Model, original.Defaults.Model)
	}
	if loaded.Defaults.Timeout != original.Defaults.Timeout {
		t.Errorf("defaults.timeout: got %q, want %q", loaded.Defaults.Timeout, original.Defaults.Timeout)
	}
	if loaded.Defaults.Budget != original.Defaults.Budget {
		t.Errorf("defaults.budget: got %v, want %v", loaded.Defaults.Budget, original.Defaults.Budget)
	}
}

func TestConfigPriorityFlagsOverrideConfig(t *testing.T) {
	alcoveDir := setupConfigDir(t)

	// Write config with a server value
	configYAML := `server: https://config-server.example.com
`
	if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
		t.Fatalf("writing config file: %v", err)
	}

	// Clear env to avoid interference
	t.Setenv("ALCOVE_SERVER", "")

	// Create a command with the server flag set
	cmd := &cobra.Command{}
	cmd.PersistentFlags().String("server", "", "")
	cmd.PersistentFlags().String("output", "", "")
	cmd.PersistentFlags().StringP("username", "u", "", "")
	cmd.PersistentFlags().StringP("password", "p", "", "")
	cmd.PersistentFlags().String("proxy-url", "", "")
	cmd.PersistentFlags().String("no-proxy", "", "")
	cmd.PersistentFlags().String("profile", "", "")
	cmd.ParseFlags([]string{"--server", "https://flag-server.example.com"})

	// resolveServer should pick up the flag value, not the config file value
	server, err := resolveServer(cmd)
	if err != nil {
		t.Fatalf("resolveServer error: %v", err)
	}
	if server != "https://flag-server.example.com" {
		t.Errorf("expected flag server %q, got %q", "https://flag-server.example.com", server)
	}
}

func TestConfigPriorityEnvOverrideConfig(t *testing.T) {
	alcoveDir := setupConfigDir(t)

	// Write config with a server value
	configYAML := `server: https://config-server.example.com
`
	if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
		t.Fatalf("writing config file: %v", err)
	}

	// Set env var to override
	t.Setenv("ALCOVE_SERVER", "https://env-server.example.com")

	// Create a command with no flags set
	cmd := &cobra.Command{}
	cmd.PersistentFlags().String("server", "", "")
	cmd.PersistentFlags().String("output", "", "")
	cmd.PersistentFlags().StringP("username", "u", "", "")
	cmd.PersistentFlags().StringP("password", "p", "", "")
	cmd.PersistentFlags().String("proxy-url", "", "")
	cmd.PersistentFlags().String("no-proxy", "", "")
	cmd.PersistentFlags().String("profile", "", "")

	// resolveServer should pick up the env var, not the config file value
	server, err := resolveServer(cmd)
	if err != nil {
		t.Fatalf("resolveServer error: %v", err)
	}
	if server != "https://env-server.example.com" {
		t.Errorf("expected env server %q, got %q", "https://env-server.example.com", server)
	}
}



func TestLoadConfigNoFile(t *testing.T) {
	setupConfigDir(t)
	// Also isolate HOME so fallback paths don't find real user config
	t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

	// Don't create any config file
	_, err := loadConfig()
	if err == nil {
		t.Error("expected error when config file does not exist, got nil")
	}
}

func TestSaveConfigCreatesDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	// Point to a subdir that doesn't exist yet (alcove dir not pre-created)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "nested", "dir"))

	cfg := &CLIConfig{CLIProfile: CLIProfile{Server: "https://test.example.com"}}
	if err := saveConfig(cfg); err != nil {
		t.Fatalf("saveConfig error: %v", err)
	}

	loaded, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig error after save: %v", err)
	}
	if loaded.Server != "https://test.example.com" {
		t.Errorf("server: got %q, want %q", loaded.Server, "https://test.example.com")
	}
}

func TestListCmdFlags(t *testing.T) {
	cmd := newListCmd()

	// Test that all expected flags are present
	flags := []string{"status", "repo", "agent", "since"}

	for _, flag := range flags {
		if f := cmd.Flags().Lookup(flag); f == nil {
			t.Errorf("expected flag %q to exist on list command", flag)
		}
	}

	// Test that the agent flag has the correct usage
	agentFlag := cmd.Flags().Lookup("agent")
	if agentFlag == nil {
		t.Fatal("agent flag should exist")
	}

	expectedUsage := "Filter by agent definition name"
	if agentFlag.Usage != expectedUsage {
		t.Errorf("agent flag usage = %q, expected %q", agentFlag.Usage, expectedUsage)
	}
}

func TestRunListBuildsAgentFilter(t *testing.T) {
	// Test that the agent flag is properly included in query parameters
	// This is a unit test that validates the query building logic without making HTTP calls

	cmd := newListCmd()
	cmd.SetArgs([]string{"--agent", "test-agent"})
	err := cmd.ParseFlags([]string{"--agent", "test-agent"})
	if err != nil {
		t.Fatalf("Failed to parse flags: %v", err)
	}

	// Verify the flag value is correctly parsed
	agent, err := cmd.Flags().GetString("agent")
	if err != nil {
		t.Fatalf("Failed to get agent flag: %v", err)
	}
	if agent != "test-agent" {
		t.Errorf("agent flag value = %q, expected %q", agent, "test-agent")
	}
}

func TestListQueryParamsEncodesSpacedAgentName(t *testing.T) {
	// An agent name with spaces ("Pulp Task Monitor") is one query value,
	// percent-encoded as a whole. The query used to be joined into the
	// path by hand, so the name was cut at the first space and the API
	// answered 400 Bad Request.
	cmd := newListCmd()
	err := cmd.ParseFlags([]string{
		"--agent", "Pulp Task Monitor", "--status", "completed"})
	if err != nil {
		t.Fatalf("Failed to parse flags: %v", err)
	}
	params, sinceCutoff := listQueryParams(cmd)

	encoded := params.Encode()
	parsed, err := url.ParseQuery(encoded)
	if err != nil {
		t.Fatalf("encoded query %q does not parse: %v", encoded, err)
	}
	if got := parsed.Get("agent"); got != "Pulp Task Monitor" {
		t.Errorf("agent = %q after a round trip, expected the full name", got)
	}
	if strings.Contains(encoded, " ") {
		t.Errorf("encoded query %q contains a raw space", encoded)
	}
	if got := parsed.Get("status"); got != "completed" {
		t.Errorf("status = %q after a round trip, expected completed", got)
	}
	if !sinceCutoff.IsZero() {
		t.Errorf("since cutoff = %v, expected unset without --since", sinceCutoff)
	}
}

func TestListQueryParamsEncodesSince(t *testing.T) {
	cmd := newListCmd()
	err := cmd.ParseFlags([]string{"--since", "26h"})
	if err != nil {
		t.Fatalf("Failed to parse flags: %v", err)
	}
	params, sinceCutoff := listQueryParams(cmd)
	if sinceCutoff.IsZero() {
		t.Fatal("since cutoff should be set with --since")
	}
	parsed, err := url.ParseQuery(params.Encode())
	if err != nil {
		t.Fatalf("encoded query does not parse: %v", err)
	}
	got, err := time.Parse(time.RFC3339, parsed.Get("since"))
	if err != nil {
		t.Fatalf("since = %q is not RFC3339 after a round trip: %v", parsed.Get("since"), err)
	}
	if !got.Equal(sinceCutoff) {
		t.Errorf("since = %v after a round trip, expected %v", got, sinceCutoff)
	}
}

func TestSessionSummaryHasTaskNameField(t *testing.T) {
	// Test that sessionSummary decodes the task_name the Bridge sends for
	// a scheduled run (the API has no "agent" field).
	raw := `{"id":"test-id","prompt":"test prompt","status":"completed",
	         "started_at":"2026-04-22T19:15:00Z","task_name":"test-agent"}`
	var session sessionSummary
	if err := json.Unmarshal([]byte(raw), &session); err != nil {
		t.Fatalf("decoding sessionSummary: %v", err)
	}
	if session.TaskName != "test-agent" {
		t.Errorf("sessionSummary.TaskName = %q, expected %q", session.TaskName, "test-agent")
	}
}

func TestAgentsReposJsonFlag(t *testing.T) {
	// Test that the agents repos command has a --json flag
	cmd := newAgentsReposCmd()

	// Check that the --json flag exists
	jsonFlag := cmd.Flags().Lookup("json")
	if jsonFlag == nil {
		t.Fatal("--json flag should exist on agents repos command")
	}

	// Check flag type and default value
	if jsonFlag.Value.Type() != "bool" {
		t.Errorf("--json flag type = %q, expected %q", jsonFlag.Value.Type(), "bool")
	}

	if jsonFlag.DefValue != "false" {
		t.Errorf("--json flag default value = %q, expected %q", jsonFlag.DefValue, "false")
	}

	// Check flag usage
	expectedUsage := "Output JSON instead of table format"
	if jsonFlag.Usage != expectedUsage {
		t.Errorf("--json flag usage = %q, expected %q", jsonFlag.Usage, expectedUsage)
	}
}

func TestPrintTeamContext_JSONMode(t *testing.T) {
	// Test that team context is skipped in JSON mode
	configYAML := `
active_team: test-team
`
	cleanup := setupTestConfig(t, configYAML)
	defer cleanup()

	cmd := newTestCmd()
	cmd.ParseFlags([]string{"--output", "json"})

	// Capture stderr (where team context would go)
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() {
		os.Stderr = origStderr
	}()

	printTeamContext(cmd)

	w.Close()
	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	output := string(buf[:n])

	if output != "" {
		t.Errorf("Expected no output in JSON mode, got: %q", output)
	}
}

func TestPrintTeamContext_WithTeam(t *testing.T) {
	// Test that team context is printed when active team is set
	configYAML := `
active_team: test-team
`
	cleanup := setupTestConfig(t, configYAML)
	defer cleanup()

	cmd := newTestCmd()
	// Don't set JSON mode

	// Capture stderr
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w

	printTeamContext(cmd)

	w.Close()
	os.Stderr = origStderr

	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	output := string(buf[:n])

	expected := "Team: test-team (use --team to change)\n"
	if output != expected {
		t.Errorf("Expected %q, got %q", expected, output)
	}
}

func TestPrintTeamContext_NoTeam(t *testing.T) {
	// Test that nothing is printed when no active team is set
	configYAML := `
server: https://test.example.com
`
	cleanup := setupTestConfig(t, configYAML)
	defer cleanup()

	cmd := newTestCmd()

	// Capture stderr
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w

	printTeamContext(cmd)

	w.Close()
	os.Stderr = origStderr

	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	output := string(buf[:n])

	if output != "" {
		t.Errorf("Expected no output when no team is set, got: %q", output)
	}
}

func TestPrintTeamContext_TeamFlag(t *testing.T) {
	// Test that --team flag overrides config
	configYAML := `
active_team: config-team
`
	cleanup := setupTestConfig(t, configYAML)
	defer cleanup()

	cmd := newTestCmd()
	cmd.ParseFlags([]string{"--team", "flag-team"})

	// Capture stderr
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w

	printTeamContext(cmd)

	w.Close()
	os.Stderr = origStderr

	buf := make([]byte, 1024)
	n, _ := r.Read(buf)
	output := string(buf[:n])

	expected := "Team: flag-team (use --team to change)\n"
	if output != expected {
		t.Errorf("Expected %q, got %q", expected, output)
	}
}

func TestFormatAPIError(t *testing.T) {
	tests := []struct {
		name         string
		operation    string
		statusCode   int
		responseBody []byte
		expected     string
	}{
		{
			name:         "401 Unauthorized",
			operation:    "fetching teams",
			statusCode:   401,
			responseBody: []byte(`{"error":"invalid or expired token"}`),
			expected:     "authentication failed — token may be expired. Run 'alcove login' to re-authenticate",
		},
		{
			name:         "404 Not Found",
			operation:    "getting session",
			statusCode:   404,
			responseBody: []byte(`{"error":"session not found"}`),
			expected:     "getting session: bridge returned 404: {\"error\":\"session not found\"}",
		},
		{
			name:         "500 Internal Server Error",
			operation:    "creating session",
			statusCode:   500,
			responseBody: []byte(`{"error":"internal server error"}`),
			expected:     "creating session: bridge returned 500: {\"error\":\"internal server error\"}",
		},
		{
			name:         "401 with empty response body",
			operation:    "listing workflows",
			statusCode:   401,
			responseBody: []byte(""),
			expected:     "authentication failed — token may be expired. Run 'alcove login' to re-authenticate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := formatAPIError(tt.operation, tt.statusCode, tt.responseBody)
			if err.Error() != tt.expected {
				t.Errorf("formatAPIError() = %q, expected %q", err.Error(), tt.expected)
			}
		})
	}
}

func TestSanitizeStepID(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "normal step id",
			input:    "claim-issue",
			expected: "claim-issue",
		},
		{
			name:     "step id with slashes",
			input:    "folder/step-id",
			expected: "folder_step-id",
		},
		{
			name:     "step id with dangerous chars",
			input:    "step/with\\dangerous:chars*and?quotes<>|",
			expected: "step_with_dangerous_chars_and_quotes",
		},
		{
			name:     "step id with dots",
			input:    "step.with.dots",
			expected: "step_with_dots",
		},
		{
			name:     "step id with spaces",
			input:    "step with spaces",
			expected: "step_with_spaces",
		},
		{
			name:     "step id with consecutive dangerous chars",
			input:    "step///with\\\\\\many:::chars",
			expected: "step_with_many_chars",
		},
		{
			name:     "step id with leading/trailing underscores after sanitization",
			input:    "/step/",
			expected: "step",
		},
		{
			name:     "empty step id",
			input:    "",
			expected: "unknown",
		},
		{
			name:     "only dangerous chars",
			input:    "/\\:*?\"<>|",
			expected: "unknown",
		},
		{
			name:     "path traversal attempt",
			input:    "../../../etc/passwd",
			expected: "etc_passwd",
		},
	}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				result := sanitizeStepID(tt.input)
				if result != tt.expected {
					t.Errorf("sanitizeStepID(%q) = %q, expected %q", tt.input, result, tt.expected)
				}
			})
		}
	}

	func TestWhoamiOutput(t *testing.T) {
		// Create a test command with proper flags
		createTestCommand := func() *cobra.Command {
			cmd := &cobra.Command{}
			cmd.PersistentFlags().String("team", "", "")
			cmd.PersistentFlags().String("profile", "", "")
			cmd.PersistentFlags().String("output", "", "")
			cmd.PersistentFlags().String("server", "", "")
			cmd.PersistentFlags().String("username", "", "")
			cmd.PersistentFlags().String("password", "", "")
			return cmd
		}

		t.Run("no config file", func(t *testing.T) {
			// Setup isolated config environment with no config file
			setupConfigDir(t)
			t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

			cmd := createTestCommand()
			whoamiCmd := newWhoamiCmd()
			whoamiCmd.SetArgs([]string{})

			// This should handle the no config case gracefully
			err := runWhoami(cmd, []string{})
			if err != nil {
				t.Errorf("runWhoami() should not error for no config, got: %v", err)
			}
		})

		t.Run("basic auth config", func(t *testing.T) {
			// Setup isolated config environment
			alcoveDir := setupConfigDir(t)
			t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

			// Write config with basic auth
			configYAML := `server: https://test.example.com
	username: testuser
	password: testpass
	active_team: Test Team
	`
			if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
				t.Fatalf("writing config file: %v", err)
			}

			cmd := createTestCommand()

			// Run whoami - should not error even if server is unreachable
			err := runWhoami(cmd, []string{})
			if err != nil {
				t.Errorf("runWhoami() should not error, got: %v", err)
			}
		})

		t.Run("bearer token config", func(t *testing.T) {
			// Setup isolated config environment
			alcoveDir := setupConfigDir(t)
			t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

			// Write config without username/password
			configYAML := `server: https://token-test.example.com
	active_team: Token Team
	`
			if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
				t.Fatalf("writing config file: %v", err)
			}

			// Write credentials file
			if err := os.WriteFile(filepath.Join(alcoveDir, "credentials"), []byte("test-token-123"), 0600); err != nil {
				t.Fatalf("writing credentials file: %v", err)
			}

			cmd := createTestCommand()

			// Run whoami - should not error even if server is unreachable
			err := runWhoami(cmd, []string{})
			if err != nil {
				t.Errorf("runWhoami() should not error, got: %v", err)
			}
		})

		t.Run("json output", func(t *testing.T) {
			// Setup isolated config environment
			alcoveDir := setupConfigDir(t)
			t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

			// Write basic config
			configYAML := `server: https://json-test.example.com
	username: jsonuser
	`
			if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
				t.Fatalf("writing config file: %v", err)
			}

			cmd := createTestCommand()
			cmd.ParseFlags([]string{"--output", "json"})

			// Run whoami with JSON output - should not error
			err := runWhoami(cmd, []string{})
			if err != nil {
				t.Errorf("runWhoami() with JSON output should not error, got: %v", err)
			}
		})

		t.Run("named profile", func(t *testing.T) {
			// Setup isolated config environment
			alcoveDir := setupConfigDir(t)
			t.Setenv("HOME", filepath.Join(t.TempDir(), "fakehome"))

			// Write config with named profiles
			configYAML := `active_profile: production
	profiles:
	  production:
	    server: https://prod.example.com
	    username: produser
	    active_team: Production Team
	  staging:
	    server: https://staging.example.com
	    username: staginguser
	`
			if err := os.WriteFile(filepath.Join(alcoveDir, "config.yaml"), []byte(configYAML), 0600); err != nil {
				t.Fatalf("writing config file: %v", err)
			}

			cmd := createTestCommand()

			// Run whoami - should use the active profile
			err := runWhoami(cmd, []string{})
			if err != nil {
				t.Errorf("runWhoami() with named profile should not error, got: %v", err)
			}
		})
	}

func TestTeamSuffix(t *testing.T) {
	const profileYAML = `
active_profile: staging
profiles:
  staging:
    server: https://staging.example.com
    active_team: Staging Team
`
	const noTeamYAML = `
server: http://localhost:8080
`

	t.Run("team flag", func(t *testing.T) {
		cleanup := setupTestConfig(t, profileYAML)
		defer cleanup()

		cmd := newTestCmd()
		cmd.ParseFlags([]string{"--team", "Hosted Pulp"})

		if got := teamSuffix(cmd); got != " (team: Hosted Pulp)" {
			t.Errorf("teamSuffix() = %q, expected %q", got, " (team: Hosted Pulp)")
		}
	})

	t.Run("active profile fallback", func(t *testing.T) {
		cleanup := setupTestConfig(t, profileYAML)
		defer cleanup()

		cmd := newTestCmd()
		cmd.ParseFlags([]string{})

		if got := teamSuffix(cmd); got != " (team: Staging Team)" {
			t.Errorf("teamSuffix() = %q, expected %q", got, " (team: Staging Team)")
		}
	})

	t.Run("no team", func(t *testing.T) {
		cleanup := setupTestConfig(t, noTeamYAML)
		defer cleanup()

		cmd := newTestCmd()
		cmd.ParseFlags([]string{})

		if got := teamSuffix(cmd); got != "" {
			t.Errorf("teamSuffix() = %q, expected empty string", got)
		}
	})
}

// TestDialMovesToTheNextAddressWhenOneBlackholes reproduces the live incident
// of 2026-12-27: the Bridge host resolved to two router addresses and the
// first was a TCP blackhole, so the CLI's dial sat on it until the whole 30 s
// client timeout expired and the request never left the pod. The dial must
// give up on a silent address within dialAddressTimeout and connect to the
// next one. Without the per-address bound the first dial hangs far past the
// test's budget and the test times out.
func TestDialMovesToTheNextAddressWhenOneBlackholes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	goodHost, goodPort, _ := net.SplitHostPort(ln.Addr().String())

	// 192.0.2.0/24 is TEST-NET-1 (RFC 5737): nothing routes there, so a TCP
	// connect cannot complete and only a dial timeout ends the attempt.
	oldLookup, oldTimeout := lookupHost, dialAddressTimeout
	lookupHost = func(context.Context, string) ([]string, error) {
		return []string{"192.0.2.1", goodHost}, nil
	}
	dialAddressTimeout = 300 * time.Millisecond
	defer func() { lookupHost, dialAddressTimeout = oldLookup, oldTimeout }()

	start := time.Now()
	conn, err := dialAddresses(context.Background(), "tcp", "bridge.example.com:"+goodPort)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("dialAddresses() failed: %v", err)
	}
	defer conn.Close()

	if elapsed > 5*time.Second {
		t.Fatalf("dial took %v; the blackholed address consumed the budget instead of timing out", elapsed)
	}
	// The dial returns as soon as the kernel completes the handshake, which
	// can be before Accept picks the connection up, so wait for it.
	select {
	case c := <-accepted:
		c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("no connection arrived at the working address")
	}
}

// TestDialAddressTimeoutIsBounded guards the default itself: an unbounded (or
// removed) per-address timeout is what let one dead router IP eat the whole
// request budget, so the default must stay far below the 30 s client timeout.
func TestDialAddressTimeoutIsBounded(t *testing.T) {
	if dialAddressTimeout <= 0 || dialAddressTimeout >= 30*time.Second {
		t.Fatalf("dialAddressTimeout = %v; it must be positive and below the 30 s client timeout", dialAddressTimeout)
	}
}

func TestIsTeamID(t *testing.T) {
	for _, s := range []string{
		"01234567-89ab-cdef-0123-456789abcdef",
		"01234567-89AB-CDEF-0123-456789ABCDEF",
	} {
		if !isTeamID(s) {
			t.Errorf("isTeamID(%q) = false, want true", s)
		}
	}
	for _, s := range []string{
		"", "Alcove Development", "01234567-89ab-cdef-0123-456789abcde",
		"01234567-89ab-cdef-0123-456789abcdefg", "0123456789ab-cdef-0123-456789abcdef",
		"0123456_89ab-cdef-0123-456789abcdef", "g1234567-89ab-cdef-0123-456789abcdef",
	} {
		if isTeamID(s) {
			t.Errorf("isTeamID(%q) = true, want false", s)
		}
	}
}

// ---------- run --agent ----------

func TestRunRequestMarshalsAgentDefinition(t *testing.T) {
	body, err := json.Marshal(runRequest{Prompt: "task text", AgentDefinition: "investigator"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got, ok := decoded["agent_definition"]; !ok || got != "investigator" {
		t.Errorf("agent_definition = %v (present: %v), expected investigator", got, ok)
	}
	if got, ok := decoded["prompt"]; !ok || got != "task text" {
		t.Errorf("prompt = %v (present: %v), expected the task text", got, ok)
	}
}

func TestBuildRunRequestWithoutAgent(t *testing.T) {
	cmd := newRunCmd()
	err := cmd.ParseFlags([]string{
		"--repo", "org/repo", "--model", "claude-sonnet-4-6", "--budget", "5", "--timeout", "30m"})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	reqBody, warning, err := buildRunRequest(cmd, "do the thing")
	if err != nil {
		t.Fatalf("buildRunRequest: %v", err)
	}
	if warning != "" {
		t.Errorf("warning = %q, expected none without --agent", warning)
	}
	if reqBody.AgentDefinition != "" {
		t.Errorf("agent_definition = %q, expected empty without --agent", reqBody.AgentDefinition)
	}
	if reqBody.Prompt != "do the thing" {
		t.Errorf("prompt = %q", reqBody.Prompt)
	}
	if reqBody.Repo != "org/repo" || reqBody.Model != "claude-sonnet-4-6" {
		t.Errorf("repo = %q, model = %q", reqBody.Repo, reqBody.Model)
	}
	if reqBody.Budget != 5 || reqBody.Timeout != 1800 {
		t.Errorf("budget = %v, timeout = %d", reqBody.Budget, reqBody.Timeout)
	}
}

func TestBuildRunRequestWithAgent(t *testing.T) {
	cmd := newRunCmd()
	err := cmd.ParseFlags([]string{
		"--agent", "investigator", "--model", "other-model", "--timeout", "10m"})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	reqBody, warning, err := buildRunRequest(cmd, "find out why the release failed")
	if err != nil {
		t.Fatalf("buildRunRequest: %v", err)
	}

	if reqBody.AgentDefinition != "investigator" {
		t.Errorf("agent_definition = %q, expected investigator", reqBody.AgentDefinition)
	}
	if reqBody.Prompt != "find out why the release failed" {
		t.Errorf("prompt = %q, expected the task text", reqBody.Prompt)
	}
	// The definition owns these; the request must not carry overrides.
	if reqBody.Model != "" || reqBody.Timeout != 0 {
		t.Errorf("model = %q, timeout = %d, expected both unset", reqBody.Model, reqBody.Timeout)
	}
	for _, missing := range []string{"--model", "--timeout"} {
		if !strings.Contains(warning, missing) {
			t.Errorf("warning %q does not name %s", warning, missing)
		}
	}
}

func TestBuildRunRequestWithAgentNoOverrides(t *testing.T) {
	cmd := newRunCmd()
	err := cmd.ParseFlags([]string{"--agent", "reviewer"})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	reqBody, warning, err := buildRunRequest(cmd, "read pull request 12")
	if err != nil {
		t.Fatalf("buildRunRequest: %v", err)
	}
	if reqBody.AgentDefinition != "reviewer" {
		t.Errorf("agent_definition = %q", reqBody.AgentDefinition)
	}
	if warning != "" {
		t.Errorf("warning = %q, expected none when no agent-owned flag is set", warning)
	}
}

func TestBuildRunRequestEmptyAgentIsAnError(t *testing.T) {
	cmd := newRunCmd()
	err := cmd.ParseFlags([]string{"--agent", ""})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	_, _, err = buildRunRequest(cmd, "task text")
	if err == nil {
		t.Fatal("an explicitly empty --agent must be an error, not a silent free-form run")
	}
	if !strings.Contains(err.Error(), "--agent cannot be empty") {
		t.Errorf("error = %q, expected it to name the empty --agent", err)
	}
}
