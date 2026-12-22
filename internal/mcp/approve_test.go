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

// catalogSess answers the function lookup and refuses, in a read-only transaction, what reads the view "writes".
type catalogSess struct {
	fakeSess
	volatile string // the function of the user that the catalog calls volatile
	lookup   error
}

type catalogPin struct {
	*catalogSess
	ro bool
}

type roError struct{}

func (roError) Error() string    { return "cannot execute INSERT in a read-only transaction" }
func (roError) SQLState() string { return "25006" }

func (c *catalogSess) Pin(context.Context) (db.Session, error) {
	return &catalogPin{catalogSess: c}, nil
}
func (c *catalogSess) Exec(ctx context.Context, stmt string, n int) (*db.Result, error) {
	if strings.Contains(stmt, "pg_proc") {
		if c.lookup != nil {
			return nil, c.lookup
		}
		res := &db.Result{HasRows: true}
		if strings.Contains(stmt, "'random'") {
			res.Rows = append(res.Rows, []any{"random", "pg_catalog"})
		}
		if strings.Contains(stmt, "'"+c.volatile+"'") {
			res.Rows = append(res.Rows, []any{c.volatile, "public"})
		}
		return res, nil
	}
	return c.fakeSess.Exec(ctx, stmt, n)
}
func (p *catalogPin) Close() error { return nil }
func (p *catalogPin) Exec(ctx context.Context, stmt string, n int) (*db.Result, error) {
	if stmt == "BEGIN READ ONLY" {
		p.ro = true
	}
	if p.ro && strings.Contains(stmt, "writes") {
		return nil, roError{}
	}
	return p.catalogSess.Exec(ctx, stmt, n)
}

func TestApprovalOfSelectsThatMayWrite(t *testing.T) {
	for _, c := range []struct {
		name, sql string
		lookup    error
		asked     []string
	}{
		{"plain", "SELECT count(*), random() FROM t", nil, nil},
		{"known by name", "SELECT setval('s', 5)", nil, []string{"SELECT setval('s', 5)"}},
		{"volatile", "SELECT app.touch(1)", nil, []string{"SELECT app.touch(1)"}},
		{"cannot be looked up", "SELECT count(*) FROM t", errors.New("no catalog"), []string{"SELECT count(*) FROM t"}},
		{"found by the server", "SELECT 1; SELECT * FROM writes", nil, []string{"SELECT 1", "SELECT * FROM writes"}},
		{"beside a write", "DELETE FROM t; SELECT * FROM t", nil, []string{"DELETE FROM t", "SELECT * FROM t"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &catalogSess{volatile: "touch", lookup: c.lookup}
			s := New(config.Config{MCP: config.MCP{ApprovalForUnsafe: true}, General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
			s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return f, func() {}, nil }
			tok := &config.MCPToken{Name: "f", Scope: "full"}
			call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
			args := map[string]any{"connection": "c", "sql": c.sql}

			// no one to ask, as over stdio
			if out, bad := call(t, s, tok, "execute_query", args); bad != (c.asked != nil) || bad && !strings.Contains(out, "needs approval") {
				t.Errorf("without an approver: %v %s", bad, out)
			}
			var asked []string
			s.Approver = func(_ context.Context, a Approval) (bool, error) { asked = append(asked, a.SQL); return true, nil }
			if out, bad := call(t, s, tok, "execute_query", args); bad {
				t.Errorf("approved: %s", out)
			}
			if !slices.Equal(asked, c.asked) {
				t.Errorf("asked for %q, want %q", asked, c.asked)
			}
			s.Approver = func(context.Context, Approval) (bool, error) { return false, nil }
			before := len(f.log())
			if _, bad := call(t, s, tok, "execute_query", args); bad != (c.asked != nil) {
				t.Errorf("denied: %v", bad)
			}
			if c.asked != nil {
				for _, q := range f.log()[before:] {
					if q == c.asked[len(c.asked)-1] {
						t.Errorf("%q ran although it was denied", q)
					}
				}
			}
		})
	}
}
