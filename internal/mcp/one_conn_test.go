package mcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// lender is a pool that tells its own statements from those of the connections it lends.
type lender struct {
	fakeSess
	lent   []*lent
	cancel context.CancelFunc // called by a statement SLEEP
}

type lent struct {
	fakeSess
	pool   *lender
	closed bool
}

func (l *lender) Pin(context.Context) (db.Session, error) {
	p := &lent{fakeSess: fakeSess{dialect: l.dialect}, pool: l}
	l.lent = append(l.lent, p)
	return p, nil
}

func (p *lent) Close() error { p.closed = true; return nil }

// sent is what ran on it, but for the question whether MySQL took all of a transaction back.
func (p *lent) sent() []string {
	return slices.DeleteFunc(p.log(), func(s string) bool { return s == "SHOW WARNINGS" })
}
func (p *lent) Exec(ctx context.Context, stmt string, n int) (*db.Result, error) {
	if stmt == "SLEEP" {
		p.pool.cancel()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if strings.Contains(stmt, "nope") {
		p.record(stmt)
		return nil, errors.New("no such column")
	}
	return p.fakeSess.Exec(ctx, stmt, n)
}

func TestStatementsOfACallShareOneConnection(t *testing.T) {
	for _, c := range []struct {
		name, dialect, sql string
		pool, pin          []string // what ran where
		notice             bool
	}{
		{"rolled back by the call", "mysql", "BEGIN; DELETE FROM t; ROLLBACK", nil, []string{"BEGIN", "DELETE FROM t", "ROLLBACK"}, false},
		{"left open", "mysql", "BEGIN; DELETE FROM t", nil, []string{"BEGIN", "DELETE FROM t", "ROLLBACK"}, true},
		{"a lone BEGIN", "postgres", "BEGIN", nil, []string{"BEGIN", "ROLLBACK"}, true},
		{"autocommit off, a change after the commit", "mysql", "SET autocommit=0; DELETE FROM t; COMMIT; DELETE FROM u", nil,
			[]string{"SET autocommit=0", "DELETE FROM t", "COMMIT", "DELETE FROM u", "ROLLBACK"}, true},
		{"DDL commits on MySQL", "mysql", "BEGIN; DELETE FROM t; DROP TABLE t", nil, []string{"BEGIN", "DELETE FROM t", "DROP TABLE t"}, false},
		{"a savepoint opens one on SQLite", "sqlite", "SAVEPOINT a; DELETE FROM t", nil, []string{"SAVEPOINT a", "DELETE FROM t", "ROLLBACK"}, true},
		{"no transaction", "postgres", "INSERT INTO t VALUES (1); SELECT lastval()", nil, []string{"INSERT INTO t VALUES (1)", "SELECT lastval()"}, false},
		{"one statement", "postgres", "DELETE FROM t", []string{"DELETE FROM t"}, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := &lender{fakeSess: fakeSess{dialect: c.dialect}}
			s := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
			s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return l, func() {}, nil }
			tok := &config.MCPToken{Name: "f", Scope: "full"}
			call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
			out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": c.sql})
			if bad {
				t.Fatal(out)
			}
			if got := l.log(); !slices.Equal(got, c.pool) {
				t.Errorf("ran on the pool: %q, want %q", got, c.pool)
			}
			var pin []string
			for _, p := range l.lent {
				pin = append(pin, p.sent()...)
				if !p.closed {
					t.Error("the connection was not given back")
				}
			}
			if !slices.Equal(pin, c.pin) || len(l.lent) > 1 {
				t.Errorf("ran on %d lent connections: %q, want %q", len(l.lent), pin, c.pin)
			}
			if strings.Contains(out, "rolled back") != c.notice {
				t.Errorf("notice: %s, want one: %v", out, c.notice)
			}
		})
	}
}

func TestOpenTransactionEndsWithAFailedOrCancelledCall(t *testing.T) {
	for _, bad := range []string{"SELECT nope", "SLEEP"} {
		ctx, cancel := context.WithCancel(context.Background())
		l := &lender{fakeSess: fakeSess{dialect: "mysql"}, cancel: cancel}
		_, _, err := runStatements(ctx, l, "mysql", []db.Stmt{{Text: "BEGIN"}, {Text: "DELETE FROM t"}, {Text: bad}}, 10)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "rolled back") {
			t.Errorf("%s: %v", bad, err)
		}
		if got := l.lent[0].sent(); got[len(got)-1] != "ROLLBACK" || !l.lent[0].closed {
			t.Errorf("%s: %q, closed %v", bad, got, l.lent[0].closed)
		}
	}
}

// Without a connection to keep, BEGIN would answer success and protect nothing.
func TestTransactionRefusedWithoutAPin(t *testing.T) {
	fs := &fakeSess{}
	s := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) {
		return plainSess{f: fs}, func() {}, nil
	}
	tok := &config.MCPToken{Name: "f", Scope: "full"}
	call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
	if out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": "BEGIN; DELETE FROM t; ROLLBACK"}); !bad || !strings.Contains(out, "nothing was run") {
		t.Errorf("%v %s", bad, out)
	}
	if got := fs.log(); len(got) != 0 {
		t.Errorf("ran %q", got)
	}
}

// The server's read-only mode is a setting of its connection. A function can turn it off, so on a read_only connection
// no statement gets the connection of the one before.
func TestReadOnlyConnectionLendsNone(t *testing.T) {
	for _, approval := range []bool{true, false} {
		l := &lender{}
		s := New(config.Config{MCP: config.MCP{ApprovalForUnsafe: approval}, General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake", ReadOnly: true}})
		s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return l, func() {}, nil }
		s.Approver = func(context.Context, Approval) (bool, error) { return true, nil }
		tok := &config.MCPToken{Name: "f", Scope: "full"}
		call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
		out, bad := call(t, s, tok, "execute_query", map[string]any{"connection": "c", "sql": "SELECT mode_off(); SELECT writes()"})
		if bad || len(l.lent) != 0 || !slices.Contains(l.log(), "SELECT writes()") {
			t.Errorf("approval %v: %d connections lent, the pool ran %v: %s", approval, len(l.lent), l.log(), out)
		}
	}
}
