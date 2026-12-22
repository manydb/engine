package mcp

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "manydb/internal/db/sqlite"

	"manydb/internal/config"
)

// execute_read_query works on SQLite files, read_only or not, and cannot change them; writes still work afterwards.
func TestReadQueriesOnSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("CREATE TABLE t(a); INSERT INTO t VALUES (7)"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	s := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{
		{Name: "rw", Driver: config.SQLite, Database: path}, {Name: "ro", Driver: config.SQLite, Database: path, ReadOnly: true}})
	full := &config.MCPToken{Name: "f", Scope: "full"}
	reader := &config.MCPToken{Name: "r", Scope: "read-only"}
	for _, c := range []string{"rw", "ro"} {
		if out, bad := call(t, s, reader, "open_connection", map[string]any{"connection": c}); bad {
			t.Fatal(out)
		}
		t.Cleanup(func() { call(t, s, full, "disconnect", map[string]any{"connection": c}) })
		read := func(q string) (string, bool) {
			return call(t, s, reader, "execute_read_query", map[string]any{"connection": c, "sql": q})
		}
		if out, bad := read("SELECT a FROM t"); bad || !strings.Contains(out, `[[7]]`) {
			t.Errorf("%s: %s", c, out)
		}
		other := filepath.Join(t.TempDir(), "other.db")
		for _, q := range []string{"DELETE FROM t", "WITH d AS (SELECT 1) DELETE FROM t", "PRAGMA query_only = OFF", "ATTACH '" + other + "' AS o",
			"VACUUM INTO '" + other + "'", "SELECT load_extension('x')", "SELECT 1; DELETE FROM t", "/* x */ dElEtE FROM t"} {
			if out, bad := read(q); !bad {
				t.Errorf("%s: %s passed as a read: %s", c, q, out)
			}
		}
		if _, err := os.Stat(other); err == nil {
			t.Errorf("%s: a read query wrote a file", c)
		}
	}
	for i := 0; i < 5; i++ { // the pool has 4 connections: none may stay switched to read-only
		if out, bad := call(t, s, full, "execute_query", map[string]any{"connection": "rw", "sql": "UPDATE t SET a = a + 1"}); bad {
			t.Error(out)
		}
	}
}

// libSQL and D1 have SQLite's dialect but no file that is open read-only and no connection to switch: still refused.
func TestReadQueriesOnRemoteSQLite(t *testing.T) {
	for _, ro := range []bool{true, false} {
		if _, _, err := ReadOnlyTx(context.Background(), plainSess{f: &fakeSess{dialect: "sqlite"}}, "sqlite", ro); err == nil {
			t.Errorf("read_only %v: taken as enforced", ro)
		}
	}
}
