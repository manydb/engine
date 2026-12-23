package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// viewSess is a server whose view "v" calls dblink and whose view "broken" cannot be looked at.
type viewSess struct{ *fakeSess }

func (viewSess) Definitions(_ context.Context, n db.Names) (defs []*db.Definition, ok bool, err error) {
	if slices.Contains(n.Relations, "v") {
		defs = append(defs, db.NewDefinition("postgres", "1", "view public.v", "SELECT dblink_exec('x', 'DELETE FROM t')", db.LangQuery))
	}
	if slices.Contains(n.Relations, "broken") {
		defs = append(defs, &db.Definition{ID: "2", Object: "view public.broken", Unreadable: "permission denied"})
	}
	return defs, true, nil
}

func (v viewSess) Pin(ctx context.Context) (db.Session, error) { return v.fakeSess.Pin(ctx) }

func TestReadsOfAViewThatWrites(t *testing.T) {
	f := &fakeSess{}
	s := New(config.Config{MCP: config.MCP{ApprovalForUnsafe: true}, General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) {
		return viewSess{f}, func() {}, nil
	}
	tok := &config.MCPToken{Name: "f", Scope: "full"}
	call(t, s, tok, "open_connection", map[string]any{"connection": "c"})
	for _, c := range []struct{ sql, says string }{
		{"SELECT * FROM v", "dblink_exec (called in view public.v)"},
		{"SELECT * FROM broken", "view public.broken could not be read"},
	} {
		args := map[string]any{"connection": "c", "sql": c.sql}
		if out, bad := call(t, s, tok, "execute_read_query", args); !bad || !strings.Contains(out, c.says) {
			t.Errorf("execute_read_query %s: %v %s", c.sql, bad, out)
		}
		if out, bad := call(t, s, tok, "execute_query", args); !bad || !strings.Contains(out, "needs approval") || !strings.Contains(out, c.says) {
			t.Errorf("execute_query %s: %v %s", c.sql, bad, out)
		}
		if err := PluginSideEffect(context.Background(), viewSess{f}, c.sql); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("a plugin, %s: %v", c.sql, err)
		}
	}
	for _, q := range f.log() {
		if strings.Contains(q, "FROM v") || strings.Contains(q, "FROM broken") {
			t.Errorf("ran %s", q)
		}
	}
	if out, bad := call(t, s, tok, "execute_read_query", map[string]any{"connection": "c", "sql": "SELECT * FROM t"}); bad {
		t.Errorf("a harmless read: %s", out)
	}
}
