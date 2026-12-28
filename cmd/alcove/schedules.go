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

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// scheduleEntry is one schedule from GET /api/v1/schedules. Schedules are
// defined via schedule: in .alcove/agents/*.yml and synced into the Bridge;
// the API (and this command) is read-only.
type scheduleEntry struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Cron         string     `json:"cron"`
	Prompt       string     `json:"prompt"`
	Provider     string     `json:"provider,omitempty"`
	ScopePreset  string     `json:"scope_preset,omitempty"`
	Timeout      int        `json:"timeout,omitempty"`
	Enabled      bool       `json:"enabled"`
	LastRun      *time.Time `json:"last_run,omitempty"`
	NextRun      *time.Time `json:"next_run,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	TeamID       string     `json:"team_id,omitempty"`
	Debug        bool       `json:"debug,omitempty"`
	Source       string     `json:"source,omitempty"`
	SourceKey    string     `json:"source_key,omitempty"`
	TriggerType  string     `json:"trigger_type,omitempty"`
	RepoDisabled bool       `json:"repo_disabled"`
}

// schedulesListResponse is the response from GET /api/v1/schedules.
type schedulesListResponse struct {
	Schedules []scheduleEntry `json:"schedules"`
	Count     int             `json:"count"`
}

func newSchedulesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedules",
		Short: "Show schedules (read-only; they are managed via YAML)",
	}
	cmd.AddCommand(newSchedulesListCmd())
	return cmd
}

func newSchedulesListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the team's schedules",
		Long: "List the schedules of the active team. Schedules are defined " +
			"via schedule: in .alcove/agents/*.yml and synced into the " +
			"Bridge; there is no create, update or delete here.",
		RunE: runSchedulesList,
	}
}

func runSchedulesList(cmd *cobra.Command, _ []string) error {
	printTeamContext(cmd)

	resp, err := apiRequest(cmd, http.MethodGet, "/api/v1/schedules", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return formatAPIError("listing schedules", resp.StatusCode, body)
	}

	var result schedulesListResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}

	if isJSONOutput(cmd) {
		return outputJSON(result)
	}

	if len(result.Schedules) == 0 {
		fmt.Fprintln(os.Stderr, "No schedules found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "  NAME\tCRON\tENABLED\tLAST RUN\tNEXT RUN\tTRIGGER\tSOURCE KEY")
	for _, s := range result.Schedules {
		enabled := "yes"
		if !s.Enabled {
			enabled = "no"
		}
		lastRun := "never"
		if s.LastRun != nil {
			lastRun = s.LastRun.Format(time.RFC3339)
		}
		nextRun := "-"
		if s.NextRun != nil {
			nextRun = s.NextRun.Format(time.RFC3339)
		}
		trigger := s.TriggerType
		if trigger == "" {
			trigger = "cron"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			s.Name, s.Cron, enabled, lastRun, nextRun, trigger, s.SourceKey)
	}
	return w.Flush()
}
