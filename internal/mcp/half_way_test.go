package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"manydb/internal/config"
	"manydb/internal/db"
)

// failing fails on a statement with "nope", on a pool or on a connection it lends.
type failing struct {
	plainSess
	err  error
	warn string // the code SHOW WARNINGS answers with
}

func (f failing) Exec(ctx context.Context, stmt string, n int) (*db.Result, error) {
	if stmt == "SHOW WARNINGS" {
		return &db.Result{Rows: [][]any{{"Warning", f.warn, "x"}}}, nil
	}
	if strings.Contains(stmt, "nope") {
		return nil, f.err
	}
	return f.f.Exec(ctx, stmt, n)
}

type failingPin struct{ failing }

func (f failingPin) Pin(context.Context) (db.Session, error) { return f.failing, nil }

func TestFailedCallSaysWhatIsSaved(t *testing.T) {
	refused := errors.New("no 'such' column")
	for _, c := range []struct {
		name, dialect, sql, warn string
		err                      error
		failed                   int
		fields                   map[string]string // the others are ""
		says                     string
	}{
		{"each by itself", "postgres", "INSERT INTO t VALUES (1); INSERT INTO t VALUES (2); INSERT nope; INSERT INTO t VALUES (4)", "", refused, 3,
			map[string]string{"saved": "1-2", "not_run": "4"}, "Statements 1-2 are saved: do not send them again. Statement 4 was not run."},
		{"the first", "postgres", "INSERT nope; INSERT INTO t VALUES (2)", "", refused, 1, map[string]string{"not_run": "2"}, "Nothing was saved. Statement 2 was not run."},
		{"a setting and a read", "mysql", "SET @a = 1; SELECT 1; DELETE FROM t; SELECT nope", "", refused, 4,
			map[string]string{"saved": "3"}, "Statement 3 is saved: do not send it again. Statements 1-2 ran, and by their words they save nothing. What the call set"},
		{"an open transaction", "postgres", "INSERT INTO t VALUES (1); BEGIN; DELETE FROM t; SELECT nope; COMMIT", "", refused, 4,
			map[string]string{"saved": "1", "rolled_back": "2-3", "not_run": "5"}, "Statement 1 is saved: do not send it again. Statements 2-3 were in a transaction that was rolled back."},
		{"all in one transaction", "postgres", "BEGIN; DELETE FROM t; SELECT nope", "", refused, 3, map[string]string{"rolled_back": "1-2"}, "Nothing was saved."},
		{"a finished transaction", "postgres", "BEGIN; DELETE FROM t; COMMIT; SELECT nope", "", refused, 4, map[string]string{"saved": "1-3"}, "Statements 1-3 are saved"},
		{"the client's own ROLLBACK", "postgres", "BEGIN; DELETE FROM t; ROLLBACK; SELECT nope", "", refused, 4, map[string]string{"rolled_back": "1-3"}, "Nothing was saved."},
		{"DDL saves on MySQL", "mysql", "BEGIN; DELETE FROM t; DROP TABLE t; SELECT nope", "", refused, 4, map[string]string{"saved": "1-3"}, "Statements 1-3 are saved"},
		{"MyISAM", "mysql", "BEGIN; DELETE FROM t; SELECT nope", "1196", refused, 3, map[string]string{"not_confirmed": "1-3"}, "that stays"},
		{"a COMMIT without an answer", "postgres", "BEGIN; DELETE FROM t; COMMIT -- nope", "", db.Unconfirmed(errors.New("EOF")), 3,
			map[string]string{"not_confirmed": "1-3"}, "Statements 1-3 may or may not be saved: look before you send them again."},
		{"a write without an answer", "postgres", "DELETE FROM t; DELETE nope", "", context.DeadlineExceeded, 2,
			map[string]string{"saved": "1", "not_confirmed": "2"}, "Statement 2 may or may not be saved"},
		{"no transactions", "clickhouse", "INSERT INTO t VALUES (1); INSERT nope", "", refused, 2, map[string]string{"saved": "1"}, "If statement 2 changed something before it failed, that stays."},
		{"SET of Redis is a write", "redis", "SET a 1\nGET a\nLPUSH nope 3", "", refused, 3, map[string]string{"saved": "1"}, "Statement 1 is saved: do not send it again. Statement 2 ran"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := failing{plainSess: plainSess{f: &fakeSess{dialect: c.dialect}}, err: c.err, warn: c.warn}
			var sess db.Session = failingPin{f}
			if c.dialect == "clickhouse" || c.dialect == "redis" {
				sess = f
			}
			s := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
			s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return sess, func() {}, nil }
			tok := &config.MCPToken{Name: "f", Scope: "full"}
			call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
			out, got := failedCall(t, s, tok, "execute_query", c.sql)
			n := len(db.Split(c.dialect, c.sql))
			if want := fmt.Sprintf("statement %d of %d failed (", c.failed, n); !strings.Contains(out, want) || !strings.Contains(out, c.err.Error()) || !strings.Contains(out, c.says) {
				t.Errorf("%s\nwant %q and %q", out, want, c.says)
			}
			if got["failed_statement"] != float64(c.failed) || got["statements"] != float64(n) || got["ran"] != float64(c.failed-1) || got["error"] != c.err.Error() {
				t.Errorf("%v", got)
			}
			for _, k := range []string{"saved", "rolled_back", "not_confirmed", "not_run"} {
				if got[k] != c.fields[k] {
					t.Errorf("%s: %q, want %q", k, got[k], c.fields[k])
				}
			}
			if l := s.Log(); strings.Contains(l[len(l)-1].Err, "such") || !strings.Contains(l[len(l)-1].Err, fmt.Sprintf("statement %d of %d failed: ", c.failed, n)) && c.err == refused {
				t.Errorf("the activity log: %q", l[len(l)-1].Err)
			}
		})
	}
}

// failedCall is call for one that fails, with its fields.
func failedCall(t *testing.T, s *Server, tok *config.MCPToken, tool, sql string) (string, map[string]any) {
	t.Helper()
	ctx := context.Background()
	ct, st := sdk.NewInMemoryTransports()
	if _, err := s.build(tok).Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	r, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: map[string]any{"connection": "c", "sql": sql}})
	if err != nil {
		t.Fatal(err)
	}
	fields, _ := r.StructuredContent.(map[string]any)
	if !r.IsError || fields == nil {
		t.Fatalf("an error with fields was expected: %+v", r)
	}
	return r.Content[0].(*sdk.TextContent).Text, fields
}

func TestFailedReadSaysWhichStatement(t *testing.T) {
	err := failedRead([]db.Stmt{{Text: "SELECT 1"}, {Text: "SELECT\n nope"}, {Text: "SELECT 3"}}, 1, errors.New("no such column"))
	if want := "statement 2 of 3 failed (SELECT nope): no such column\nNothing was saved. Statement 1 ran before it. Statement 3 was not run."; err.Error() != want {
		t.Errorf("%q, want %q", err, want)
	}
	if err := failedRead([]db.Stmt{{Text: "SELECT nope"}}, 0, errors.New("no such column")); err.Error() != "no such column" {
		t.Errorf("a call of one statement: %q", err)
	}
}
