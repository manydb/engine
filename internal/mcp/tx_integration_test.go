package mcp

import (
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
				run("USE app")
			}
		})
	}
}
