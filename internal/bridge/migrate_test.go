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
	"context"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"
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

// TestMigrateAgainstPreviousReleaseState runs the new code's Migrate
// against a database that scripts/check-migration-upgrade.sh brought to
// the latest release tag's migration state, the shape every real deploy
// has: the old pod made the schema, the new one must move it forward.
// Skipped unless MIGRATION_COMPAT_DSN points at that database; the CI
// check job sets it up on every pull request and queue branch, and
// scripts/check-migration-backcompat.sh reuses the same setup before
// starting the last release's bridge against the migrated schema.
func TestMigrateAgainstPreviousReleaseState(t *testing.T) {
	dsn := os.Getenv("MIGRATION_COMPAT_DSN")
	if dsn == "" {
		t.Skip("MIGRATION_COMPAT_DSN not set; run via scripts/check-migration-upgrade.sh")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	defer pool.Close()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate against the previous release state: %v", err)
	}

	// The final state must hold exactly HEAD's migration set: every
	// embedded migration applied, and nothing the new set does not name
	// (a version the tag had but HEAD dropped would also fail here).
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatalf("reading embedded migrations: %v", err)
	}
	want := map[int]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		v, err := parseVersion(entry.Name())
		if err != nil {
			t.Fatalf("parsing %s: %v", entry.Name(), err)
		}
		want[v] = true
	}

	rows, err := pool.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		t.Fatalf("reading schema_migrations: %v", err)
	}
	defer rows.Close()
	got := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scanning version: %v", err)
		}
		got[v] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterating versions: %v", err)
	}

	for v := range want {
		if !got[v] {
			t.Errorf("migration %d is in HEAD's set but not applied", v)
		}
	}
	for v := range got {
		if !want[v] {
			t.Errorf("schema_migrations holds version %d, which HEAD's set does not name", v)
		}
	}

	// A second run must be a clean no-op: the deploy shape also has the
	// new pod restart while it is the newest thing running.
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second Migrate run: %v", err)
	}
}
