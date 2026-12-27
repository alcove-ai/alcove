// Copyright 2026 Brian Bouterse
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package internal contains shared types for Alcove components.
package internal

import "time"

// DefaultModel is the fallback model ID used when no model is set via an
// agent definition's `model:` field, a request override, or a provider
// env var (VERTEX_MODEL / ANTHROPIC_MODEL). It is a bare current-generation
// ID: valid on both api.anthropic.com and Vertex AI (Vertex addresses
// current-gen models by the bare ID; only dated snapshots use the "@date"
// form). Keep every fallback pointing here so the default cannot drift
// across call sites.
const DefaultModel = "claude-sonnet-4-6"

// RepoSpec declares a repository for multi-repo agent sessions.
type RepoSpec struct {
	Name string `json:"name,omitempty" yaml:"name,omitempty"`
	URL  string `json:"url" yaml:"url"`
	Ref  string `json:"ref,omitempty" yaml:"ref,omitempty"`
}

// Task represents a unit of work dispatched to a Skiff pod.
type Task struct {
	ID       string            `json:"id"`
	Prompt   string            `json:"prompt"`
	Repos    []RepoSpec        `json:"repos,omitempty"`
	Provider string            `json:"provider"`
	Scope    Scope             `json:"scope"`
	Timeout  time.Duration     `json:"timeout"`
	Budget   float64           `json:"budget_usd,omitempty"`
	Model    string            `json:"model,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
}

// Scope defines what external operations a Skiff pod is authorized to perform.
type Scope struct {
	Services map[string]ServiceScope `json:"services"`
}

// ServiceScope defines the authorized operations for a specific service.
type ServiceScope struct {
	Repos      []string `json:"repos,omitempty"`
	Operations []string `json:"operations"`
}

// Session represents a completed or in-progress task execution record.
type Session struct {
	ID             string     `json:"id"`
	TaskID         string     `json:"task_id"`
	Submitter      string     `json:"submitter"`
	Prompt         string     `json:"prompt"`
	Repos          []RepoSpec `json:"repos,omitempty"`
	Provider       string     `json:"provider"`
	Scope          Scope      `json:"scope"`
	Status         string     `json:"status"` // running, completed, timeout, cancelled, error
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	Duration       string     `json:"duration,omitempty"`
	Artifacts      []Artifact `json:"artifacts,omitempty"`
	ParentID       string     `json:"parent_id,omitempty"`
	TaskName       string     `json:"task_name,omitempty"`
	TriggerContext string     `json:"trigger_context,omitempty"` // keep for backward compat
	TriggerType       string     `json:"trigger_type,omitempty"`
	TriggerRef        string     `json:"trigger_ref,omitempty"`
	TeamID            string     `json:"team_id,omitempty"`
	WorkflowRunID     string     `json:"workflow_run_id,omitempty"`
	WorkflowRunStepID string     `json:"workflow_run_step_id,omitempty"`
	TranscriptEventCount int     `json:"transcript_event_count"`
	ProxyEventCount      int     `json:"proxy_event_count"`
	// Workflow metadata (enriched from joins, not stored in sessions table)
	WorkflowName      string     `json:"workflow_name,omitempty"`
	WorkflowRunStatus string     `json:"workflow_run_status,omitempty"`
	StepPosition      string     `json:"step_position,omitempty"` // e.g., "2 of 8"
}

// Artifact represents an output produced by a task (PR, commit, etc.).
type Artifact struct {
	Type string `json:"type"` // pr, commit, file
	URL  string `json:"url,omitempty"`
	Ref  string `json:"ref,omitempty"`
}

// TranscriptEvent is a single event from Claude Code's stream-json output.
type TranscriptEvent struct {
	Type      string    `json:"type"`
	Content   any       `json:"content,omitempty"`
	Tool      string    `json:"tool,omitempty"`
	Input     any       `json:"input,omitempty"`
	Output    any       `json:"output,omitempty"`
	Timestamp time.Time `json:"ts"`
}

// ProxyLogEntry records a single Gate request/response.
type ProxyLogEntry struct {
	Timestamp  time.Time `json:"timestamp"`
	Method     string    `json:"method"`
	URL        string    `json:"url"`
	Service    string    `json:"service,omitempty"`
	Operation  string    `json:"operation,omitempty"`
	Decision   string    `json:"decision"` // allow, deny
	StatusCode int       `json:"status_code,omitempty"`
	// UpstreamStatusCode carries the response status the upstream service
	// returned, when Gate saw it. Empty for requests Gate rejected or
	// failed to forward itself, so upstream answers stay distinguishable
	// from Gate's own statuses in the proxy log.
	UpstreamStatusCode int    `json:"upstream_status_code,omitempty"`
	SessionID          string `json:"session_id"`
}

// ExecutableSpec defines a pre-compiled executable agent to run instead of Claude Code.
type ExecutableSpec struct {
	URL  string            `json:"url" yaml:"url"`             // Download URL for the binary
	Args []string          `json:"args,omitempty" yaml:"args"` // Command-line arguments
	Env  map[string]string `json:"env,omitempty" yaml:"env"`   // Additional environment variables
}

// HTTPRule defines a single HTTP-primitive policy rule.
type HTTPRule struct {
	Method string `json:"method" yaml:"method"` // HTTP method or "*" for any
	Host   string `json:"host" yaml:"host"`     // Hostname (exact, case-insensitive)
	Path   string `json:"path" yaml:"path"`     // Glob: * = single segment, ** = multi-segment
}

// PolicyRule wraps an HTTPRule as an allow directive.
type PolicyRule struct {
	Allow HTTPRule `json:"allow" yaml:"allow"`
}

// Provider holds LLM provider configuration.
type Provider struct {
	Name         string  `json:"name"`
	Type         string  `json:"type"` // google-vertex, anthropic, claude-pro
	Model        string  `json:"model,omitempty"`
	MaxBudgetUSD float64 `json:"max_budget_usd,omitempty"`
}
