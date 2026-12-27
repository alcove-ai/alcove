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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
)

func TestSchedulesList(t *testing.T) {
	var gotPath, gotMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		switch r.URL.Path {
		case "/api/v1/schedules":
			fmt.Fprint(w, `{"schedules":[{"id":"s1","name":"nightly","cron":"0 3 * * *","enabled":true,"source_key":"repo/agent","last_run":"2026-12-27T03:00:00Z","next_run":"2026-12-28T03:00:00Z"},{"id":"s2","name":"broken","cron":"*/5 * * * *","enabled":false}],"count":2}`)
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("ALCOVE_SERVER", server.URL)
	t.Setenv("ALCOVE_OUTPUT", "json")

	cmd := newSchedulesListCmd()
	cmd.Flags().String("team", "", "") // apiRequest resolves the team header
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatal(err)
	}

	if gotPath != "/api/v1/schedules" || gotMethod != http.MethodGet {
		t.Errorf("want GET /api/v1/schedules, got %s %s", gotMethod, gotPath)
	}
}
