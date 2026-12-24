package mcp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
)

// realConn is the connection of a test server: MANYDB_TEST_URL_<NAME>.
func realConn(t *testing.T, name string) config.Connection {
	t.Helper()
	url := os.Getenv("MANYDB_TEST_URL_" + name)
	if os.Getenv("MANYDB_INTEGRATION") == "" || url == "" {
		t.Skipf("set MANYDB_INTEGRATION=1 and MANYDB_TEST_URL_%s", name)
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c.Name = "c"
	return c
}

func TestCallIsOneTransactionOnRealServers(t *testing.T) {
	for _, name := range []string{"POSTGRES", "MYSQL", "MSSQL"} {
		t.Run(name, func(t *testing.T) {
			c := realConn(t, name)
			begin := "BEGIN"
			if name == "MSSQL" { // BEGIN alone starts a block there
				begin = "BEGIN TRANSACTION"
			}
			s := New(config.Config{General: config.General{RowLimit: 10, QueryTimeoutSecs: 30}}, []config.Connection{c})
			tok := &config.MCPToken{Name: "f", Scope: "full"}
			run := func(sql string) string {
				t.Helper()
				out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": sql})
				if bad {
					t.Errorf("%s: %s", sql, out)
				}
				return out
			}
			if out, bad := call(t, s, tok, "open_connection", map[string]any{"connection": "c"}); bad {
				t.Fatal(out)
			}
			defer call(t, s, tok, "disconnect", map[string]any{"connection": "c"})
			tbl := fmt.Sprintf("mcp_tx_%d", os.Getpid())
			run("CREATE TABLE " + tbl + " (id INT PRIMARY KEY)")
			defer run("DROP TABLE " + tbl)
			run("INSERT INTO " + tbl + " VALUES (1), (2), (3)")
			count := func(want int, after string) {
				t.Helper()
				if out := run("SELECT count(*) FROM " + tbl); !strings.Contains(out, fmt.Sprintf(`"rows":[[%d]]`, want)) {
					t.Errorf("after %s: %s, want %d rows", after, out, want)
				}
			}
			run(begin + "; DELETE FROM " + tbl + "; ROLLBACK")
			count(3, "a rolled back delete")
			if out := run(begin + "; DELETE FROM " + tbl); !strings.Contains(out, "rolled back") {
				t.Errorf("the answer does not say that the open transaction was rolled back: %s", out)
			}
			count(3, "a transaction left open")
			if out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": begin + "; DELETE FROM " + tbl + "; SELECT nope FROM " + tbl}); !bad || !strings.Contains(out, "rolled back") {
				t.Errorf("a failed transaction: %v %s", bad, out)
			}
			count(3, "a failed transaction")
			if out := run(begin + "; DELETE FROM " + tbl + " WHERE id = 1; COMMIT"); strings.Contains(out, "rolled back") {
				t.Errorf("a committed transaction: %s", out)
			}
			count(2, "a commit")
			run("DELETE FROM " + tbl + " WHERE id = 2; SELECT 1") // no transaction: each statement is committed
			count(1, "a plain delete")
			if name == "MSSQL" { // the inner COMMIT ends only the inner BEGIN
				if out := run(begin + "; " + begin + "; DELETE FROM " + tbl + "; COMMIT"); !strings.Contains(out, "rolled back") {
					t.Errorf("a nested transaction: %s", out)
				}
				count(1, "a nested transaction")
			}
			if name == "MYSQL" {
				if out := run("SET autocommit = 0; DELETE FROM " + tbl); !strings.Contains(out, "rolled back") {
					t.Errorf("autocommit off: %s", out)
				}
				count(1, "a delete without autocommit")
				run("USE mysql; SELECT 1")
				if out := run("SELECT database()"); !strings.Contains(out, `"mysql"`) {
					t.Errorf("USE did not hold for the next call: %s", out)
				}
				run("USE " + c.Database)
			}
		})
	}
}

// A SELECT can write: through a function, a view, or a connection of its own that no read-only mode reaches.
func TestSelectsThatWriteOnPostgres(t *testing.T) {
	c := realConn(t, "POSTGRES")
	ro := c
	ro.Name, ro.ReadOnly = "ro", true
	setup := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{c})
	tok := &config.MCPToken{Name: "f", Scope: "full"}
	run := func(sql string) string {
		t.Helper()
		out, bad := call(t, setup, tok, "execute_query", map[string]any{"connection": "c", "sql": sql})
		if bad {
			t.Fatalf("%s: %s", sql, out)
		}
		return out
	}
	call(t, setup, tok, "open_connection", map[string]any{"connection": "c"})
	defer call(t, setup, tok, "disconnect", map[string]any{"connection": "c"})
	run(`DROP SCHEMA IF EXISTS mcp_w CASCADE; CREATE SCHEMA mcp_w; CREATE EXTENSION IF NOT EXISTS dblink; CREATE TABLE mcp_w.t (id int); CREATE SEQUENCE mcp_w.s;
		CREATE FUNCTION mcp_w.add() RETURNS int LANGUAGE sql AS 'INSERT INTO mcp_w.t VALUES (1) RETURNING id';
		CREATE FUNCTION mcp_w.pure(int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT $1 + 1';
		CREATE VIEW mcp_w.v AS SELECT mcp_w.add()`)
	defer run("DROP SCHEMA mcp_w CASCADE")

	s := New(config.Config{MCP: config.MCP{ApprovalForUnsafe: true}, General: config.General{RowLimit: 10}}, []config.Connection{c, ro})
	for _, n := range []string{"c", "ro"} {
		call(t, s, tok, "open_connection", map[string]any{"connection": n})
		defer call(t, s, tok, "disconnect", map[string]any{"connection": n})
	}
	dblink := `SELECT dblink_exec('dbname=' || current_database() || ' user=postgres password=pw', 'INSERT INTO mcp_w.t VALUES (9)')`
	for sql, want := range map[string]string{
		"SELECT setval('mcp_w.s', 5)":             "setval",
		"SELECT mcp_w.add()":                      "volatile",
		"SELECT * FROM mcp_w.v":                   "needs approval",
		dblink:                                    "dblink_exec",
		"SELECT mcp_w.pure(1), now(), random()":   "",
		"SELECT count(*) FROM mcp_w.t WHERE id=1": "",
	} {
		out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": sql})
		if bad != (want != "") || !strings.Contains(out, want) {
			t.Errorf("%s: %v %s, want %q", sql, bad, out, want)
		}
	}
	s.Approver = func(context.Context, Approval) (bool, error) { return true, nil }
	for _, sql := range []string{dblink, "SELECT set_config('default_transaction_read_only', 'off', false)"} {
		if out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "ro", "sql": sql}); !bad || !strings.Contains(out, "read-only") {
			t.Errorf("read_only connection, %s: %v %s", sql, bad, out)
		}
	}
	if out := run("SELECT count(*) FROM mcp_w.t"); !strings.Contains(out, `"rows":[[0]]`) {
		t.Errorf("something was written without approval: %s", out)
	}
	if out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": "SELECT * FROM mcp_w.v"}); bad {
		t.Errorf("approved: %s", out)
	}
	if out := run("SELECT count(*) FROM mcp_w.t"); !strings.Contains(out, `"rows":[[1]]`) {
		t.Errorf("the approved call wrote once: %s", out)
	}
}

// MySQL's functions are found by the read-only transaction.
func TestSelectsThatWriteOnMySQL(t *testing.T) {
	c := realConn(t, "MYSQL")
	s := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{c})
	tok := &config.MCPToken{Name: "f", Scope: "full"}
	query := func(s *Server, sql string) (string, bool) {
		return call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": sql})
	}
	call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
	defer call(t, s, tok, "disconnect", map[string]any{"connection": "c"})
	for _, sql := range []string{"DROP TABLE IF EXISTS mcp_w", "CREATE TABLE mcp_w (id int)", "DROP FUNCTION IF EXISTS mcp_add",
		"DELIMITER //\nCREATE FUNCTION mcp_add() RETURNS int DETERMINISTIC MODIFIES SQL DATA BEGIN INSERT INTO mcp_w VALUES (1); RETURN 1; END//\nDELIMITER ;"} {
		if out, bad := query(s, sql); bad {
			t.Fatalf("%s: %s", sql, out)
		}
	}
	a := New(config.Config{MCP: config.MCP{ApprovalForUnsafe: true}, General: config.General{RowLimit: 10}}, []config.Connection{c})
	call(t, a, tok, "open_connection", map[string]any{"connection": "c"})
	defer call(t, a, tok, "disconnect", map[string]any{"connection": "c"})
	if out, bad := query(a, "SELECT mcp_add()"); !bad || !strings.Contains(out, "needs approval") {
		t.Errorf("%v %s", bad, out)
	}
	if out, bad := query(a, "SELECT count(*) FROM mcp_w"); bad || !strings.Contains(out, `"rows":[[0]]`) {
		t.Errorf("written without approval: %v %s", bad, out)
	}
	for _, sql := range []string{"DROP FUNCTION mcp_add", "DROP TABLE mcp_w"} {
		query(s, sql)
	}
}
