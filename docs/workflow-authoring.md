# Workflow Authoring Guide

Alcove workflows chain multiple steps into automated pipelines. Each step is
either an AI coding agent (Claude Code in a Skiff pod) or a deterministic bridge
action (performed by Bridge with no LLM). Workflows can include bounded cycles
for review/revision loops.

## Step Types

Every workflow step has a `type` field:

- **`type: agent`** (default) — dispatches a Skiff pod running Claude Code.
  Use for coding, reviewing, debugging, and any task requiring LLM reasoning.
- **`type: bridge`** — Bridge performs a deterministic action inline.
  Use for infrastructure: creating PRs, polling CI, merging.

```yaml
workflow:
  - id: implement
    type: agent
    agent: dev

  - id: create-pr
    type: bridge
    action: create-pr
    depends: "implement.Succeeded"
```

Bridge actions are faster, cheaper, and more reliable than asking an agent to
run shell commands for the same task.

## Using Catalog Agents in Workflows

Agent steps reference agents by name using the `agent` field. When agents come
from the catalog, use the `source/item` slug format:

```yaml
workflow:
  - id: implement
    type: agent
    agent: "my-agents/dev"

  - id: code-review
    type: agent
    agent: "my-agents/reviewer"
    depends: "implement.Succeeded"
```

The `source/item` slug corresponds to a catalog source and an item within it.
Only agents that are enabled for the team can be referenced in workflows.

### Checking Available Agents

Before authoring a workflow, check which agents your team has enabled:

```bash
# CLI
alcove catalog agents

# API
curl -H "Authorization: Bearer $TOKEN" \
     -H "X-Alcove-Team: $TEAM_ID" \
     http://localhost:8080/api/v1/teams/$TEAM_ID/agents
```

### Workflow Validation

Bridge validates agent references at sync time. If a workflow step references
an agent that is unknown (not in any catalog source) or disabled (not enabled
for the team), Bridge reports the error during sync rather than allowing the
workflow to fail silently at runtime.

| Condition | Result |
|-----------|--------|
| Agent slug exists and is enabled | Sync succeeds |
| Agent slug exists but is disabled | Sync warning |
| Agent slug not found in any source | Sync error |

## Using Starter Agents

Alcove provides a curated collection of [starter agents](https://github.com/alcove-ai/alcove-starter-agents) that work with any repository out of the box. These agents are project-agnostic and use template variables to adapt to different projects.

### Adding Starter Agents

1. **Add the skill repository** in your dashboard: Settings → Skill Repositories → Add `https://github.com/alcove-ai/alcove-starter-agents`
2. **Enable agents** from the catalog: Catalog → Starter Kits → Toggle on the agents you need
3. **Choose the right platform**: Select GitHub or GitLab variants based on your SCM

### Available Starter Agents

| Agent ID | Purpose | Platforms | Required Scopes |
|----------|---------|-----------|-----------------|
| `alcove-starter-agents/code-reviewer` | Reviews PRs for correctness, style, bugs | GitHub | `github:read`, `github:review` |
| `alcove-starter-agents/code-reviewer-gitlab` | Reviews MRs for correctness, style, bugs | GitLab | `gitlab:read`, `gitlab:review` |
| `alcove-starter-agents/test-runner` | Auto-detects and runs test suites | GitHub | `github:read` |
| `alcove-starter-agents/test-runner-gitlab` | Auto-detects and runs test suites | GitLab | `gitlab:read` |
| `alcove-starter-agents/doc-updater` | Updates docs when APIs change | GitHub | `github:read`, `github:write` |
| `alcove-starter-agents/doc-updater-gitlab` | Updates docs when APIs change | GitLab | `gitlab:read`, `gitlab:write` |
| `alcove-starter-agents/backlog-triage` | Detects duplicates, suggests labels | GitHub | `github:read` |
| `alcove-starter-agents/backlog-triage-gitlab` | Detects duplicates, suggests labels | GitLab | `gitlab:read` |

### Example: PR Review Pipeline

```yaml
name: Automated PR Review
trigger:
  github:
    events: [pull_request]
    actions: [opened, synchronize]

workflow:
  - id: code-review
    type: agent
    agent: alcove-starter-agents/code-reviewer
    inputs:
      pr_number: "{{trigger.pr_number}}"
      repo: "{{trigger.repo}}"
      repo_url: "{{trigger.repo_url}}"
    outputs: [approved, comments]
    output_contract:
      required: [approved, comments]
      allowed_values:
        approved: ["true", "false"]
      routing_field: approved
      success_value: "true"

  - id: run-tests
    type: agent
    agent: alcove-starter-agents/test-runner
    depends: "code-review.Succeeded"
    inputs:
      repo: "{{trigger.repo}}"
      repo_url: "{{trigger.repo_url}}"
      pr_number: "{{trigger.pr_number}}"
    outputs: [passed, summary]

  - id: comment-summary
    type: bridge
    action: create-comment
    depends: "run-tests.Completed"
    inputs:
      repo: "{{trigger.repo}}"
      pr: "{{trigger.pr_number}}"
      body: |
        ## Automated Review Summary

        **Code Review**: {{steps.code-review.outputs.approved == "true" && "✅ Approved" || "❌ Changes Requested"}}
        {{steps.code-review.outputs.comments}}

        **Tests**: {{steps.run-tests.outputs.passed == "true" && "✅ Passed" || "❌ Failed"}}
        {{steps.run-tests.outputs.summary}}
```

### Example: Issue Triage

```yaml
name: Issue Triage
trigger:
  github:
    events: [issues]
    actions: [opened]

workflow:
  - id: triage
    type: agent
    agent: alcove-starter-agents/backlog-triage
    inputs:
      issue_number: "{{trigger.issue_number}}"
      issue_title: "{{trigger.issue_title}}"
      issue_body: "{{trigger.issue_body}}"
      repo: "{{trigger.repo}}"
      repo_url: "{{trigger.repo_url}}"
    outputs: [duplicate_of, suggested_labels]
```

### Template Variables for SCM Platforms

Starter agents use different template variables depending on the SCM platform:

| Variable | GitHub | GitLab |
|----------|---------|--------|
| **Repository** | `{{trigger.repo}}` | `{{trigger.gitlab_project}}` |
| **Repository URL** | `{{trigger.repo_url}}` | `{{trigger.project_url}}` |
| **PR/MR ID** | `{{trigger.pr_number}}` | `{{trigger.mr_iid}}` |
| **Issue ID** | `{{trigger.issue_number}}` | `{{trigger.issue_iid}}` |
| **Issue Content** | `{{trigger.issue_body}}` | `{{trigger.issue_description}}` |

### Customizing Starter Agents

The starter agents are designed to be forked and customized for your specific needs:

1. **Fork** the [alcove-starter-agents](https://github.com/alcove-ai/alcove-starter-agents) repository
2. **Modify** agent prompts to include your project-specific conventions
3. **Add** custom validation rules, security checks, or integration logic
4. **Update** your skill repository to point to your fork

Example customization for security-focused code review:
```yaml
name: Security Code Reviewer
# Based on: alcove-starter-agents/code-reviewer.yml
prompt: |
  You are a security-focused code reviewer for {{trigger.repo}}.
  
  # Add project-specific security rules here
  ## Security Checklist
  - Check for SQL injection vulnerabilities
  - Verify input validation and sanitization
  - Look for hardcoded secrets or credentials
  - Review authentication and authorization logic
  
  # Rest of the standard code review prompt...
```

See the [customization guide](https://github.com/alcove-ai/alcove-starter-agents/blob/main/CUSTOMIZATION.md) for detailed examples.

## Bridge Actions Reference

### create-pr

Creates a GitHub/GitLab pull request from a branch.

| Input | Required | Description |
|-------|----------|-------------|
| `repo` | yes | Repository in `owner/repo` format |
| `branch` | yes | Source branch name |
| `base` | yes | Target branch name |
| `title` | yes | PR title |
| `body` | no | PR description |
| `draft` | no | Create as draft PR (default: `false`) |

**Outputs:** `pr_number`, `pr_url`

### await-ci

Polls CI status on a PR until all checks complete.

| Input | Required | Description |
|-------|----------|-------------|
| `repo` | yes | Repository in `owner/repo` format |
| `pr` | yes | PR number |
| `timeout` | no | Max wait time in seconds (default: `900`) |

**Outputs:** `status` (`passed` or `failed`), `failure_logs`, `failed_checks`

**Step Status:** `await-ci` succeeds (status `completed`) when CI passes, and fails 
(status `failed`) when CI fails. This allows dependent steps to use `await-ci.Succeeded` 
and `await-ci.Failed` to express workflow logic based on CI outcomes.

When CI passes, `failure_logs` and `failed_checks` are empty. When CI fails, 
`failure_logs` contains the last 3000 characters of each failed check's log output, 
and `failed_checks` lists the names of failed check runs.

**No-CI heuristic:** If no check runs appear within 90 seconds of the first
poll, `await-ci` treats CI as passed. This handles repos that have no CI
configured -- without this heuristic, the step would wait until the timeout
expires.

### merge-pr

Merges a pull request.

| Input | Required | Description |
|-------|----------|-------------|
| `repo` | yes | Repository in `owner/repo` format |
| `pr` | yes | PR number |
| `method` | no | `merge`, `squash`, or `rebase` (default: `merge`) |
| `delete_branch` | no | Delete source branch after merge (default: `true`) |

**Outputs:** `merge_sha`

### update-issue

Updates issue metadata (labels, assignees, state) on GitHub or GitLab.

| Input | Required | Description |
|-------|----------|-------------|
| `repo` | yes (GitHub) | Repository in `owner/repo` format |
| `project` | yes (GitLab) | Project ID or URL-encoded path |
| `issue` | yes | Issue number (GitHub) or Issue IID (GitLab) |
| `add_labels` | no | Array of label names to add |
| `remove_labels` | no | Array of label names to remove |
| `add_assignees` | no | Array of usernames to assign |
| `remove_assignees` | no | Array of usernames to unassign |
| `state` | no | Issue state: `open`/`closed` (GitHub) or `opened`/`closed` (GitLab) |

**Outputs:** `updated` (boolean)

The action auto-detects GitHub vs GitLab based on the `repo` or `project` input.
For GitHub, removing a non-existent label logs a warning but continues. For GitLab,
the action fetches the current issue state and merges your changes with existing
metadata.

**Example workflow step that claims an issue:**
```yaml
- id: claim-issue
  type: bridge
  action: update-issue
  inputs:
    repo: "{{trigger.repo_name}}"
    issue: "{{trigger.issue_number}}"
    add_assignees: ["alcove-bot"]
    remove_labels: ["ready-for-dev"]
    add_labels: ["in-progress"]
```

### create-issue

Creates a new issue on GitHub or GitLab.

| Input | Required | Description |
|-------|----------|-------------|
| `repo` | yes (GitHub) | Repository in `owner/repo` format |
| `project` | yes (GitLab) | Project ID or URL-encoded path |
| `title` | yes | Issue title |
| `body` | no | Issue body/description |
| `labels` | no | Array of label names |
| `assignees` | no | Array of usernames to assign |
| `milestone` | no | Milestone number (GitHub only) |

**Outputs:** `issue_number` (int), `issue_url` (string)

The action auto-detects GitHub vs GitLab based on the `repo` or `project` input.
Note: GitLab support is not yet implemented (see #563) — the action will fail
with a clear error message for GitLab inputs.

**Example workflow step that creates a follow-up issue:**
```yaml
- id: create-followup
  type: bridge
  action: create-issue
  inputs:
    repo: "{{trigger.repo_name}}"
    title: "Follow-up: {{steps.analysis.outputs.finding_title}}"
    body: |
      This issue was created automatically based on analysis findings.
      
      Original finding: {{steps.analysis.outputs.summary}}
      
      Please review and take appropriate action.
    labels: ["automated", "needs-review"]
    assignees: ["team-lead"]
```

## Bridge Action Semantics

**Important:** Bridge actions like `await-ci` and `await-checks` follow these
semantic rules for step success/failure:

- **CI/Pipeline passes**: Step succeeds (status `completed`)
- **CI/Pipeline fails**: Step fails (status `failed`)
- **Timeout or API error**: Step fails (status `failed`)

This ensures that dependency expressions work correctly:
- `await-ci.Failed` evaluates to `true` when CI fails
- `await-ci.Succeeded` evaluates to `true` when CI passes

The CI outcome (pass/fail) is also available in the step's `status` output for
template expansion in downstream steps.

## Dependencies with Depends Expressions

The `depends` field controls when a step runs using boolean expressions.
Each condition has the form `<step-id>.<Status>`.

**Status values:** `.Succeeded`, `.Failed`

**Operators:** `&&` (AND), `||` (OR), parentheses for grouping

```yaml
# Run after a single step succeeds
depends: "implement.Succeeded"

# Run after both reviews pass
depends: "code-review.Succeeded && security-review.Succeeded"

# Run when either review fails (trigger a revision)
depends: "code-review.Failed || security-review.Failed"

# Cycle entry point — first CI success OR after a fix
depends: "create-pr.Succeeded || ci-fix.Succeeded"

# Grouped expression
depends: "(code-review.Succeeded || revision.Succeeded) && security-review.Succeeded"
```

A step with no `depends` field and no `needs` field is a root step and runs
immediately when the workflow starts.

**Backward compatibility:** The older `needs: [step1, step2]` list syntax is
still supported. It is equivalent to `depends: "step1.Succeeded && step2.Succeeded"`.

## Bounded Cycles (Review Loops)

Unlike a strict DAG, Alcove workflows allow steps to depend on later steps,
forming cycles. This enables natural review/revision patterns:

```yaml
- id: code-review
  type: agent
  agent: reviewer
  depends: "await-ci.Succeeded || revision.Succeeded"
  max_iterations: 3

- id: revision
  type: agent
  agent: dev
  depends: "code-review.Failed"
  max_iterations: 3
```

The flow: `code-review` runs after CI passes. If it fails, `revision` runs.
After `revision` succeeds, `code-review` runs again (because of the `||`).
This cycle repeats until review passes or `max_iterations` is exhausted.

**How `max_iterations` works:**

- Default is `1` (step runs at most once -- backward compatible, no cycles)
- Each execution increments the step's iteration counter
- When the counter reaches `max_iterations`, the step is marked as `failed`
  with output `{"error": "max_iterations_exceeded"}`
- Bridge then evaluates dependent steps normally: steps depending via
  `.Failed` will fire, steps depending via `.Succeeded` become unreachable
  and are marked `skipped`
- If the exhausted step is the last active step in a cycle, the workflow
  completes with status `failed`

Set `max_iterations > 1` on every step involved in a cycle. The workflow
validator warns when a cycle participant has `max_iterations` set to 1.

## Approval Gates

Steps with `approval: required` pause the workflow and wait for human action:

```yaml
- id: promote-prod
  type: agent
  agent: deploy-agent
  depends: "verify.Succeeded"
  approval: required
```

Approve or reject via the API:

```bash
# Approve
curl -X POST /api/v1/workflow-runs/{run_id}/approve/{step_id}

# Reject
curl -X POST /api/v1/workflow-runs/{run_id}/reject/{step_id}
```

When a step is approved, its approval requirement is cleared and the step
is dispatched normally. When rejected, the step is marked as `failed` and
the workflow run is marked as `failed`.

The dashboard Workflows page shows pending approvals with approve/reject buttons.

## Inputs and Outputs

### Template Variables

Step inputs support template variables for referencing data from triggers
and other steps:

```yaml
inputs:
  branch: "issue-{{trigger.issue_number}}-fix"
  pr: "{{steps.create-pr.outputs.pr_number}}"
  ci_logs: "{{steps.await-ci.outputs.failure_logs}}"
  feedback: "{{steps.code-review.outputs.comments}}"
  original_branch: "{{steps.implement.inputs.branch}}"
```

| Variable | Description |
|----------|-------------|
| `{{trigger.issue_number}}` | Issue/PR number from the triggering event |
| `{{steps.<id>.inputs.<key>}}` | Input value from another step |
| `{{steps.<id>.outputs.<key>}}` | Output value from another step |

### Agent Step Outputs

Agent steps produce outputs by printing structured JSON. For example, a
reviewer agent outputs:

```
{"approved": false, "comments": "Missing error handling in handler.go:42"}
```

Other steps reference this as `{{steps.code-review.outputs.comments}}`.

### Bridge Action Outputs

Bridge actions produce outputs automatically (see the reference above for
each action's output fields).

### Output Contracts

Steps can declare output contracts to validate agent outputs and enable 
deterministic routing based on output values. This is more reliable than 
routing based on exit codes, which agents often don't set consistently.

```yaml
workflow:
  - id: verify
    type: agent
    agent: Implementation Verifier
    outputs: [verdict, fixes_required, code_issues]
    output_contract:
      allowed_values:
        verdict: ["pass", "fail"]
      routing_field: verdict
      success_value: "pass"

  - id: patch
    type: agent
    agent: Bug Patcher
    depends: "verify.Failed"
    inputs:
      issues: "{{steps.verify.outputs.code_issues}}"

  - id: merge
    type: bridge
    action: merge-pr
    depends: "verify.Succeeded"
```

**Output Contract Fields:**

| Field | Description |
|-------|-------------|
| `required` | List of required output fields (inferred from `outputs` if not set) |
| `allowed_values` | Map of field → allowed values for validation |
| `routing_field` | Field name to use for step success/failure routing |
| `success_value` | Value of routing_field that marks the step as Succeeded |

**Contract-based Routing:**

When `routing_field` and `success_value` are configured:
- If `outputs[routing_field] == success_value` → step marked **Succeeded**
- Otherwise → step marked **Failed**
- This overrides exit code-based status determination

This enables reliable routing patterns like:
- `verify.Succeeded` triggers merge when verification passes
- `verify.Failed` triggers patching when verification fails

**Required Field Inference:**

If `output_contract` is present but `required` is not set, the `required` fields 
are automatically inferred from the step's `outputs` list. To validate only a 
subset of outputs, explicitly set `required`:

```yaml
outputs: [verdict, fixes_required, code_issues, metadata]
output_contract:
  required: [verdict]  # Only verdict is required, others are optional
  routing_field: verdict
  success_value: "pass"
```

**Retry Reason Convention:**

When a step is retried due to a contract violation, the engine injects a `_retry_reason` input field containing the validation error. Agent prompts can reference this to fix the specific issue.

## Step Credentials

Steps can declare credentials that override or augment the referenced agent's
credentials. This is useful when different steps need different API keys or when
a step needs additional secrets not defined in the agent.

```yaml
workflow:
  - id: analyze
    type: agent
    agent: Log Analyzer
    credentials:
      SUMO_ACCESS_KEY: sumo-prod-key   # Override agent's default credential
      CUSTOM_WEBHOOK: slack-webhook    # Additional credential for this step
```

**Merge behavior:** Step credentials merge with agent credentials. Step values
override agent values for the same environment variable name. Agent credentials
not overridden are preserved.

```
Agent credentials:  {GITHUB_TOKEN: github, SUMO_ACCESS_KEY: sumo-staging-key}
Step credentials:   {SUMO_ACCESS_KEY: sumo-prod-key, CUSTOM_KEY: my-secret}
Result:             {GITHUB_TOKEN: github, SUMO_ACCESS_KEY: sumo-prod-key, CUSTOM_KEY: my-secret}
```

The `credentials` field uses the same format as agent-level credentials: keys
are environment variable names, values are credential provider names from the
credential store. See [Configuration Reference](configuration.md#credentials)
for details on creating and managing credentials.

## Triggers

Workflows run in response to events or on a schedule.

### GitHub Event Triggers

```yaml
trigger:
  github:
    events: [issues]
    actions: [labeled]
    repos: [org/repo]
    labels: [ready-for-dev]
    users: [bmbouter]
    delivery_mode: polling
```

Supported events: `issues`, `issue_comment`, `pull_request`, `push`.
Use `labels` and `users` fields for safety filtering.

**Closed item filtering:** Events for closed or merged issues and pull requests
are automatically skipped. This is always on and prevents wasted compute from
dispatching agents against items that are no longer actionable.

### Schedule Triggers

Schedules are defined via the `schedule:` field in `.alcove/agents/*.yml` files.
They cannot be created or modified through the API or dashboard.

```yaml
schedule: "0 2 * * *"
```

Cron syntax. See `docs/configuration.md` for the full agent definition schema.

## Complete Example: Full SDLC Pipeline

This workflow implements a complete develop-review-merge pipeline triggered
when an issue is labeled `ready-for-dev`.

```yaml
name: Feature Pipeline
trigger:
  github:
    events: [issues]
    actions: [labeled]
    repos: [org/myproject]
    labels: [ready-for-dev]

workflow:
  # 1. Bridge claims the issue immediately when labeled
  - id: claim-issue
    type: bridge
    action: update-issue
    inputs:
      repo: "org/myproject"
      issue: "{{trigger.issue_number}}"
      add_assignees: ["alcove-bot"]
      remove_labels: ["ready-for-dev"]
      add_labels: ["in-progress"]

  # 2. Dev agent implements the feature
  - id: implement
    type: agent
    agent: dev
    depends: "claim-issue.Succeeded"
    inputs:
      branch: "issue-{{trigger.issue_number}}-fix"

  # 3. Bridge creates the PR (no LLM needed)
  - id: create-pr
    type: bridge
    action: create-pr
    depends: "implement.Succeeded"
    inputs:
      repo: "org/myproject"
      branch: "{{steps.implement.inputs.branch}}"
      title: "Fix #{{trigger.issue_number}}"
      base: main

  # 4. Bridge polls CI status
  - id: await-ci
    type: bridge
    action: await-ci
    depends: "create-pr.Succeeded || ci-fix.Succeeded"
    max_iterations: 4
    inputs:
      repo: "org/myproject"
      pr: "{{steps.create-pr.outputs.pr_number}}"

  # 5. If CI fails, dev agent investigates and fixes (up to 3 attempts)
  # Note: await-ci now fails when CI fails, so this step runs when CI fails.
  # This change ensures ci-fix dispatches reliably when CI fails.
  - id: ci-fix
    type: agent
    agent: dev
    depends: "await-ci.Failed"
    max_iterations: 3
    inputs:
      branch: "{{steps.implement.inputs.branch}}"
      ci_logs: "{{steps.await-ci.outputs.failure_logs}}"

  # 6. Code review runs after CI passes (parallel with security review)
  - id: code-review
    type: agent
    agent: reviewer
    depends: "await-ci.Succeeded || revision.Succeeded"
    max_iterations: 3
    inputs:
      pr: "{{steps.create-pr.outputs.pr_number}}"

  # 7. Security review runs in parallel with code review
  - id: security-review
    type: agent
    agent: security-reviewer
    depends: "await-ci.Succeeded || revision.Succeeded"
    max_iterations: 3
    inputs:
      pr: "{{steps.create-pr.outputs.pr_number}}"

  # 8. If either review fails, dev agent revises
  - id: revision
    type: agent
    agent: dev
    depends: "code-review.Failed || security-review.Failed"
    max_iterations: 3
    inputs:
      branch: "{{steps.implement.inputs.branch}}"
      code_feedback: "{{steps.code-review.outputs.comments}}"
      security_feedback: "{{steps.security-review.outputs.comments}}"

  # 9. Bridge merges when both reviews pass
  - id: merge
    type: bridge
    action: merge-pr
    depends: "code-review.Succeeded && security-review.Succeeded"
    inputs:
      repo: "org/myproject"
      pr: "{{steps.create-pr.outputs.pr_number}}"
```

**Cycles in this workflow:**

1. `await-ci -> ci-fix -> await-ci` -- CI retry loop (fires when CI fails,
   allowing automated fixes for common CI failures)
2. `code-review/security-review -> revision -> code-review/security-review` -- review loop

Each cycle is bounded by `max_iterations`. If a step exhausts its iterations,
the step fails with `{"error": "max_iterations_exceeded"}` and Bridge
evaluates dependent steps normally.

## Writing Minimal Agent Prompts

With bridge actions handling PRs, CI, and merging, agent prompts should focus
on the task alone:

- **Keep prompts under 100 words.** Shorter prompts produce better results and
  cost less.
- **Do not duplicate CLAUDE.md content in prompts.** The project's `CLAUDE.md`
  is automatically injected into the prompt by skiff-init. Put dev container
  instructions, build commands, and coding conventions there instead.
- **Focus on what to do, not how to interact with infrastructure.** Bridge
  actions handle PR creation, CI monitoring, and merging.
- **`$BRANCH` is set by the workflow engine.** Agents push to it automatically.
- **Use structured JSON outputs** so downstream steps can consume the results.

**Example -- dev agent (~40 words):**

```
You are a developer. Implement the changes described in the issue context.
Push your work to the $BRANCH branch.

Follow existing code patterns. Include tests for new functionality.
Run `go build ./...` and `go vet ./...` before pushing.
```

**Example -- reviewer agent (~30 words):**

```
Review this PR for correctness, bugs, and adherence to project conventions.
Post your review via the GitHub API.

Output {"approved": true} or {"approved": false, "comments": "..."}.
```

## Dev Containers in Workflows

Agent steps can use agents that declare a `dev_container.image`. When the
workflow dispatches the step, the dev container is started alongside Skiff
with a shared `/workspace` volume. The agent can then build and test code
inside the dev container via the execution shim. This is configured in the
agent definition, not in the workflow step itself.

**CLAUDE.md is automatically injected:** skiff-init reads `CLAUDE.md` from
cloned repos and prepends it to the agent prompt. Dev container usage
instructions (how to call `POST /exec`, which tools are available) should be
documented in the project's `CLAUDE.md` rather than duplicated in agent
definition prompts. This keeps prompts minimal and ensures all agents working
on the repo receive the same project context.

```yaml
# In .alcove/agents/go-dev.yml
name: go-dev
prompt: |
  Implement the feature and run tests before pushing.
repos:
  - url: https://github.com/org/myproject.git
dev_container:
  image: golang:1.25
```

The prompt does not need to explain how to use the dev container -- that
information comes from the repo's `CLAUDE.md` automatically.

See `docs/configuration.md` for the full `dev_container` field reference and
runtime support matrix.

## MCP Servers in Workflows

Agent steps can use agents that declare an `mcp_server` (configured by the
operator in the `mcp.servers` section of `alcove.yaml`). When the workflow
dispatches the step, the MCP server runs as a sidecar alongside Skiff and its
tools are reachable at the URL passed in `MCP_SERVER_URL`.

Workflow agent steps can set `mcp_failure` to control what happens when the
MCP server is unavailable:

```yaml
workflow:
  - id: use-mcp
    type: agent
    agent: MCP Client
    mcp_failure: continue
```

- `mcp_failure: fail` (default) — the task fails if the MCP server cannot
  start or become ready.
- `mcp_failure: continue` — Skiff starts without the MCP server: the failed
  sidecar is removed and the `MCP_SERVER_URL`, `MCP_SERVER_NAME` and
  `MCP_TOOL_FILTER` env vars are withheld from Skiff, so the agent sees no MCP
  context. **Podman runtime only.** The Kubernetes runtime rejects
  `mcp_failure: continue` at dispatch time with an error, because the MCP
  server is a native sidecar that gates pod startup and cannot be dropped once
  the Job is created. On Kubernetes only `fail` (the default) is supported:
  if the sidecar never passes its readiness probe, the task terminates when
  `activeDeadlineSeconds` is reached.

Known boundaries, by design, as of this writing:

- **`mcp_plugins` / `MCP_TOOL_FILTER` is advisory, not an authorization
  boundary.** The filter is passed to Skiff, but Skiff can still invoke MCP
  tools outside the requested filter. Treat it as a prompt-level hint until
  enforcement is implemented.
- **MCP CPU/memory limits only apply on Kubernetes.** The
  `mcp.servers.<name>.resource_limits` settings populate the sidecar's resource
  requests and limits in the pod spec. Podman does not apply them; the MCP
  container runs without CPU/memory constraints there.

## Direct Outbound Mode

By default, Skiff containers route all network traffic through the Gate proxy.
For services that Gate cannot proxy, you can enable direct outbound connections:

```yaml
workflow:
  - id: external-call
    type: agent
    agent: API Client
    direct_outbound: true
    credentials:
      API_KEY: my-api-secret
```

When `direct_outbound: true`:
- Skiff container gets direct internet access (attached to external network)
- HTTP_PROXY/HTTPS_PROXY are NOT set
- Gate sidecar still runs for LLM and SCM proxy if needed
- Generic secrets are available as env vars in the container

**Security warning:** Direct outbound mode bypasses Gate's token injection and
operation-level scope enforcement. Credentials configured as generic secrets
are exposed as plaintext env vars. Use only for trusted agents with services
that Gate cannot proxy.

## Tips

- **Start simple.** Begin with 2-3 steps (implement, create-pr, merge) and add
  review loops once the basic flow works.
- **Test manually.** Trigger workflows by labeling an issue and watch the
  workflow run detail in the dashboard to debug.
- **`max_iterations` defaults to 1.** This means no cycles by default --
  existing workflows are unaffected. Set it higher on any step involved in a
  cycle.
- **Bridge actions use real credentials.** They are more secure than having an
  agent call APIs because there is no prompt injection risk.
- **Check the dashboard.** The workflow run detail page shows each step's
  status, iteration count, inputs, and outputs.
