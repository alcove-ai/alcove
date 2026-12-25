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

package bridge

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// entriesFor lists a fake migrations directory the way Migrate reads the
// embedded one.
func entriesFor(t *testing.T, names ...string) []fs.DirEntry {
	t.Helper()
	fsys := fstest.MapFS{}
	for _, name := range names {
		fsys["migrations/"+name] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	}
	entries, err := fsys.ReadDir("migrations")
	if err != nil {
		t.Fatalf("reading fake migrations dir: %v", err)
	}
	return entries
}

func TestValidateMigrationsAccepts(t *testing.T) {
	entries := entriesFor(t, "001_initial_schema.sql", "002_session_token_and_indexes.sql")
	got, err := validateMigrations(entries)
	if err != nil {
		t.Fatalf("validateMigrations failed: %v", err)
	}
	if len(got) != 2 || got[1] != "001_initial_schema.sql" || got[2] != "002_session_token_and_indexes.sql" {
		t.Fatalf("unexpected versions map: %v", got)
	}
}

func TestValidateMigrationsRefusesUnparseableName(t *testing.T) {
	entries := entriesFor(t, "001_initial_schema.sql", "bad_name.sql")
	_, err := validateMigrations(entries)
	if err == nil {
		t.Fatal("validateMigrations accepted an unparseable name")
	}
	if !strings.Contains(err.Error(), "bad_name.sql") {
		t.Fatalf("error does not name the bad file: %v", err)
	}
}

func TestValidateMigrationsRefusesDuplicateNumber(t *testing.T) {
	entries := entriesFor(t, "001_initial_schema.sql", "1_same_number_again.sql")
	_, err := validateMigrations(entries)
	if err == nil {
		t.Fatal("validateMigrations accepted a duplicate number")
	}
	if !strings.Contains(err.Error(), "001_initial_schema.sql") ||
		!strings.Contains(err.Error(), "1_same_number_again.sql") {
		t.Fatalf("error does not name both files: %v", err)
	}
}

func TestParseVersion(t *testing.T) {
	for name, want := range map[string]int{
		"001_initial_schema.sql": 1,
		"045_splunk_to_sumo.sql": 45,
		"007_x.sql":              7,
	} {
		got, err := parseVersion(name)
		if err != nil || got != want {
			t.Errorf("parseVersion(%q) = %d, %v; want %d, nil", name, got, err, want)
		}
	}
	for _, name := range []string{"bad_name.sql", "001.sql", "x.sql", "no_ext"} {
		if _, err := parseVersion(name); err == nil {
			t.Errorf("parseVersion(%q) accepted; want error", name)
		}
	}
}
