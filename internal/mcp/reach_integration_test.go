package mcp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/db"
)

// A write through a connection of its own (dblink), one step away from the statement, on a real server: every tool that
// reads refuses it, execute_query asks, and a read_only connection refuses it for every front end.
func TestReadsThatWriteInsideOnPostgres(t *testing.T) {
	c := realConn(t, "POSTGRES")
	ctx := context.Background()
	admin, closer, err := dial(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer closer()
	defer admin.Close()
	do := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql, 0); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	sc := fmt.Sprintf("mcp_reach_%d", os.Getpid())
	do("CREATE EXTENSION IF NOT EXISTS dblink")
	do("CREATE SCHEMA " + sc)
	defer admin.Exec(ctx, "DROP SCHEMA "+sc+" CASCADE", 0)
	do("CREATE TABLE " + sc + ".log (id int)")
	// inside the server its own socket is trusted
	write := fmt.Sprintf("dblink_exec('dbname=%s user=%s', 'INSERT INTO %s.log VALUES (1)')", c.Database, c.User, sc)
	quoted := "'" + strings.ReplaceAll("SELECT "+write, "'", "''") + "'"
	do("CREATE VIEW " + sc + ".v AS SELECT " + write + " AS r")
	do("CREATE VIEW " + sc + `."V 2" AS SELECT * FROM ` + sc + ".v")
	do("CREATE FUNCTION " + sc + ".f() RETURNS text LANGUAGE sql STABLE AS $$ SELECT " + write + " $$")
	do("CREATE FUNCTION " + sc + ".g(a text DEFAULT " + sc + ".f()) RETURNS text LANGUAGE sql STABLE AS $$ SELECT a $$")
	do("CREATE FUNCTION " + sc + ".atomic() RETURNS text LANGUAGE sql STABLE RETURN " + write)
	do("CREATE FUNCTION " + sc + ".dyn() RETURNS text LANGUAGE plpgsql STABLE AS $$ DECLARE r text; BEGIN EXECUTE " + quoted + " INTO r; RETURN r; END $$")
	do("CREATE FUNCTION " + sc + ".step(a text, b int) RETURNS text LANGUAGE sql STABLE AS $$ SELECT " + sc + ".f() $$")
	do("CREATE AGGREGATE " + sc + ".agg(int) (SFUNC = " + sc + ".step, STYPE = text)")
	do("CREATE OPERATOR " + sc + ".@#@ (FUNCTION = " + sc + ".step, LEFTARG = text, RIGHTARG = int)")
	for _, op := range []string{sc + ".`", sc + ".`@", sc + ".@`", sc + ".``", sc + ".|`", sc + ".<>", "public.~~"} { // the last two are written != and LIKE below
		do("CREATE OPERATOR " + op + " (FUNCTION = " + sc + ".step, LEFTARG = text, RIGHTARG = int)")
	}
	do("CREATE VIEW " + sc + ".ticks AS SELECT 'a'::text OPERATOR(" + sc + ".`) 1 AS r")
	do("CREATE DOMAIN " + sc + ".a$E AS text")
	do("CREATE TABLE " + sc + ".one AS SELECT 'a'::text AS t")
	do("CREATE VIEW " + sc + ".good AS SELECT 7 AS n, 'dblink_exec(1)' AS note")
	do("CREATE FUNCTION " + sc + ".fine() RETURNS int LANGUAGE sql STABLE AS $$ SELECT 7 $$")

	ro := c
	ro.Name, ro.ReadOnly = "ro", true
	s := New(config.Config{General: config.General{RowLimit: 10, QueryTimeoutSecs: 30}, MCP: config.MCP{ApprovalForUnsafe: true}}, []config.Connection{c, ro})
	tok := &config.MCPToken{Name: "f", Scope: "full"}
	for _, n := range []string{"c", "ro"} {
		if out, bad := call(t, s, tok, "open_connection", map[string]any{"connection": n}); bad {
			t.Fatal(out)
		}
		defer call(t, s, tok, "disconnect", map[string]any{"connection": n})
	}
	written := func(what string) {
		t.Helper()
		res, err := admin.Exec(ctx, "SELECT count(*)::text FROM "+sc+".log", 0)
		if err != nil {
			t.Fatal(err)
		}
		if n := res.Rows[0][0]; n != "0" {
			t.Errorf("%s wrote %v rows", what, n)
			do("TRUNCATE " + sc + ".log")
		}
	}
	for _, q := range []string{
		"SELECT * FROM " + sc + ".v",
		"SELECT * FROM " + sc + `."V 2"`,
		"SELECT " + sc + ".f()",
		"SELECT " + sc + ".g()",
		"SELECT " + sc + ".atomic()",
		"SELECT " + sc + ".dyn()",
		"SELECT " + sc + ".agg(1)",
		"SELECT 'a'::text OPERATOR(" + sc + ".@#@) 1",
		"SELECT table_to_xml('" + sc + ".v', true, true, '')",
		"SELECT * FROM " + sc + ".ticks",
		"SELECT 'a'::text OPERATOR(" + sc + ".`) 1",
		"SELECT 'a'::text OPERATOR(" + sc + ".`) 1, 'b'::text OPERATOR(" + sc + ".`) 2",
		"SELECT 'a'::text OPERATOR(" + sc + ".`@) 1",
		"SELECT 'a'::text OPERATOR(" + sc + ".@`) 1",
		"SELECT 'a'::text OPERATOR(" + sc + ".``) 1",
		"SELECT 'a'::text OPERATOR(" + sc + ".|`) 1",
		"SELECT 'a'::text OPERATOR(" + sc + ".!=) 1",
		"SELECT 'a'::text LIKE 1",
		// the call is in the text, beside something that could be taken for a string
		"SELECT 1 AS a$$b$, " + write,
		"SELECT E'a'\n'\\' ' || " + write + " || ' '",
		"SELECT " + sc + ".a$E'x\\', " + write + " -- '",
		"SELECT $é$ ' $é$, " + write + " -- '",
		"SELECT query_to_xml('SELECT dblink_'\n'" + strings.ReplaceAll(strings.TrimPrefix(write, "dblink_"), "'", "''") + "', true, true, '')",
	} {
		for _, tool := range []string{"execute_read_query", "execute_query"} {
			for _, conn := range []string{"c", "ro"} {
				out, bad := call(t, s, tok, tool, map[string]any{"connection": conn, "sql": q})
				if !bad {
					t.Errorf("%s on %s ran %s: %s", tool, conn, q, out)
				}
				written(tool + " on " + conn + ": " + q)
			}
		}
	}
	for _, q := range []string{"SELECT n FROM " + sc + ".good", "SELECT " + sc + ".fine()"} {
		for _, conn := range []string{"c", "ro"} {
			if out, bad := call(t, s, tok, "execute_read_query", map[string]any{"connection": conn, "sql": q}); bad || !strings.Contains(out, "[[7]]") {
				t.Errorf("a harmless read on %s: %s", conn, out)
			}
		}
	}

	// the grid of both UIs reads a view through Rows and Count
	sess, closeRO, err := s.guarded(ctx, ro)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRO()
	defer sess.Close()
	view := db.RowQuery{ObjRef: db.ObjRef{Schema: sc, Name: "v", Kind: db.KindView}, Limit: 10}
	if _, err := sess.Rows(ctx, view); err == nil {
		t.Error("a browse of the view ran")
	}
	if _, err := sess.Count(ctx, view, false); err == nil {
		t.Error("a count of the view ran")
	}
	view.Name = "ticks"
	if _, err := sess.Rows(ctx, view); err == nil {
		t.Error("a browse of a view with an operator ran")
	}
	view.Name = "one"
	view.Filters = db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Value: "t OPERATOR(" + sc + ".`) 1 = ''", Enabled: true}}}
	if _, err := sess.Rows(ctx, view); err == nil {
		t.Error("a filter with an operator ran")
	}
	if _, err := sess.Count(ctx, view, false); err == nil {
		t.Error("a count with an operator in the filter ran")
	}
	view.Filters = db.FilterSet{}
	written("browsing on read_only")
	view.Name = "good"
	if res, err := sess.Rows(ctx, view); err != nil || len(res.Rows) != 1 {
		t.Errorf("a browse of a harmless view: %v", err)
	}

	// a view replaced through the same session is looked at again
	do("CREATE VIEW " + sc + ".later AS SELECT 7 AS n")
	later := map[string]any{"connection": "c", "sql": "SELECT * FROM " + sc + ".later"}
	if out, bad := call(t, s, tok, "execute_read_query", later); bad {
		t.Error(out)
	}
	s.Approver = func(context.Context, Approval) (bool, error) { return true, nil }
	if out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": "CREATE OR REPLACE VIEW " + sc + ".later AS SELECT 7 AS n, " + write + " AS r"}); bad {
		t.Fatal(out)
	}
	if out, bad := call(t, s, tok, "execute_read_query", later); !bad {
		t.Errorf("the definition from before the DDL was believed: %s", out)
	}
	written("a replaced view")

	// a board, and one whose variable names the view
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	s.Boards = true
	for _, b := range []board.Board{
		{Name: "plain", Connection: "c", Panels: []board.Panel{{Title: "p", Kind: "table", Query: "SELECT * FROM " + sc + ".v"}}},
		{Name: "var", Connection: "c", Vars: []board.Var{{Name: "rel", Default: "x"}}, Panels: []board.Panel{{Title: "p", Kind: "table", Query: "SELECT table_to_xml($rel, true, true, '')"}}},
	} {
		if err := board.Save(b); err != nil {
			t.Fatal(err)
		}
		if out, _ := call(t, s, tok, "run_board", map[string]any{"name": b.Name, "vars": map[string]string{"rel": sc + ".v"}}); !strings.Contains(out, "is not allowed in a read-only query") {
			t.Errorf("board %s: %s", b.Name, out)
		}
		written("board " + b.Name)
	}
}
