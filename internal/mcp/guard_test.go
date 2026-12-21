package mcp

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"webtuidb/internal/config"
	"webtuidb/internal/db"
	"webtuidb/internal/guard"
)

func (f *fakeSess) CurrentDatabase() string { return "shop" }
func (p pinned) CurrentDatabase() string    { return "shop" }

// An agent gets the same protections as a person: masked columns stay masked and its statements are logged.
func TestAgentSessionsAreMaskedAndAudited(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	fs := &fakeSess{}
	cfg := config.Config{General: config.General{RowLimit: 10}, Security: config.Security{Audit: true, AuditFile: path}}
	s := New(cfg, []config.Connection{{Name: "c", Driver: "fake", Mask: []string{"a"}}, {Name: "bad", Driver: "fake", Mask: []string{"x.y.z.w"}}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return fs, func() {}, nil }
	tok := &config.MCPToken{Name: "agent", Scope: "full"}
	if _, bad := call(t, s, tok, "open_connection", map[string]any{"connection": "c"}); bad {
		t.Fatal("open failed")
	}
	out, bad := call(t, s, tok, "execute_read_query", map[string]any{"connection": "c", "sql": "SELECT a FROM t"})
	if bad || !strings.Contains(out, guard.Masked) || strings.Contains(out, `"rows":[[1]]`) {
		t.Errorf("the masked column reached the agent: %s", out)
	}
	es, err := guard.Read(path, "", 0)
	if err != nil || len(es) == 0 {
		t.Fatalf("nothing was logged: %v %v", es, err)
	}
	found := false
	for _, e := range es {
		if e.UI != "mcp" || e.Connection != "c" {
			t.Errorf("entry %+v", e)
		}
		found = found || e.Statement == "SELECT a FROM t" && e.OK
	}
	if !found {
		t.Errorf("the agent's statement is not in the audit log: %+v", es)
	}
	// a connection whose mask list is invalid is refused, not opened unmasked
	if out, bad := call(t, s, tok, "open_connection", map[string]any{"connection": "bad"}); !bad || !strings.Contains(out, "mask") {
		t.Errorf("an invalid mask list opened the connection: %s", out)
	}
	// with auditing off nothing is written
	quiet := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
	quiet.connect = s.connect
	call(t, quiet, tok, "open_connection", map[string]any{"connection": "c"})
	before := len(es)
	call(t, quiet, tok, "execute_read_query", map[string]any{"connection": "c", "sql": "SELECT 2"})
	if es, _ := guard.Read(path, "", 0); len(es) != before {
		t.Error("a server with auditing off wrote to the log")
	}
}
