package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webtuidb/internal/config"
	"webtuidb/internal/db"
	"webtuidb/internal/guard"
	"webtuidb/internal/ui"
)

func TestPrintAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	sec := config.Security{Audit: true, AuditFile: path}
	var out bytes.Buffer
	if err := printAudit(&out, sec, "", 0); err != nil || out.Len() != 0 {
		t.Fatalf("an empty log prints nothing: %q %v", out.String(), err)
	}
	log := guard.Open(path)
	log.Write(guard.Entry{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), UI: "tui", User: "ann", Connection: "prod", Database: "shop", Statement: "UPDATE t\n\tSET a = 1", OK: true, Millis: 12})
	log.Write(guard.Entry{UI: "web", User: "bob", Connection: "stage", Statement: "DROP TABLE x", Error: "permission\ndenied", Millis: 3})
	log.Write(guard.Entry{UI: "mcp", User: "bot", Connection: "prod", Statement: "SELECT 1", OK: true})
	if err := printAudit(&out, sec, "", 0); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines:\n%s", len(lines), out.String())
	}
	f := strings.Split(lines[0], "\t")
	if len(f) != 8 || f[1] != "tui" || f[2] != "ann" || f[3] != "prod" || f[4] != "shop" || f[5] != "ok" || f[6] != "12ms" || f[7] != "UPDATE t SET a = 1" {
		t.Errorf("one statement is one line with eight fields: %q", f)
	}
	if !strings.Contains(lines[1], "ERROR permission denied") {
		t.Errorf("a failed statement: %q", lines[1])
	}
	out.Reset()
	printAudit(&out, sec, "STAGE", 0)
	if got := strings.Count(out.String(), "\n"); got != 1 {
		t.Errorf("filter: %d lines", got)
	}
	out.Reset()
	printAudit(&out, sec, "", 1)
	if !strings.Contains(out.String(), "SELECT 1") || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("-audit-last keeps the newest: %q", out.String())
	}
	if err := printAudit(&out, config.Security{AuditFile: filepath.Join(path, "is-a-file", "x")}, "", 0); err == nil {
		t.Error("an unreadable log was not reported")
	}
}

type nbSession struct {
	db.Session
	ran    []string
	closed bool
}

func (s *nbSession) Caps() db.Capabilities   { return db.Capabilities{Dialect: "postgres"} }
func (s *nbSession) CurrentDatabase() string { return "shop" }
func (s *nbSession) ServerInfo() string      { return "PostgreSQL 16" }
func (s *nbSession) Close() error            { s.closed = true; return nil }
func (s *nbSession) Exec(_ context.Context, stmt string, _ int) (*db.Result, error) {
	s.ran = append(s.ran, stmt)
	return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "email"}, {Name: "n"}}, Rows: [][]any{{"ann@x.io", int64(2)}}}, nil
}

func TestRunNotebook(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "weekly report.sql")
	os.WriteFile(file, []byte("-- signups\nSELECT email, n FROM signups;\nDELETE FROM signups;\n"), 0o644)
	sess := &nbSession{}
	old := notebookConnect
	defer func() { notebookConnect = old }()
	var opened []string
	notebookConnect = func(_ context.Context, c config.Connection) (*ui.Opened, error) {
		opened = append(opened, c.Name)
		return &ui.Opened{Sess: sess}, nil
	}
	audit := filepath.Join(dir, "audit.log")
	cfg := config.Defaults()
	cfg.Security.Audit, cfg.Security.AuditFile = true, audit
	conns := []config.Connection{{Name: "prod", Driver: config.Postgres, Mask: []string{"email"}}, {Name: "old", Driver: "db2", Unusable: "its driver was removed"}}
	if err := runNotebook(cfg, conns, file, "prod", ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "weekly report.html"))
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	if !strings.Contains(html, "<title>weekly report</title>") || !strings.Contains(html, "signups") || !strings.Contains(html, "this statement changes data") {
		t.Errorf("report:\n%s", html)
	}
	if strings.Contains(html, "ann@x.io") || !strings.Contains(html, guard.Masked) {
		t.Error("the connection's mask does not hold for a notebook run from the command line")
	}
	if len(sess.ran) != 1 || !sess.closed || len(opened) != 1 {
		t.Errorf("ran %v, closed %v, opened %v", sess.ran, sess.closed, opened)
	}
	if es, _ := guard.Read(audit, "", 0); len(es) != 1 || es[0].UI != "notebook" || es[0].Connection != "prod" {
		t.Errorf("the notebook's statement is in the audit log: %+v", es)
	}
	md := filepath.Join(dir, "out.MD")
	if err := runNotebook(cfg, conns, file, "prod", md); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(md); !strings.HasPrefix(string(raw), "# weekly report\n") {
		t.Errorf("a .md output is Markdown: %q", raw)
	}
	empty := filepath.Join(dir, "empty.sql")
	os.WriteFile(empty, []byte(" \n"), 0o644)
	for name, f := range map[string]func() error{
		"missing file":  func() error { return runNotebook(cfg, conns, filepath.Join(dir, "nope.sql"), "prod", "") },
		"empty file":    func() error { return runNotebook(cfg, conns, empty, "prod", "") },
		"no connection": func() error { return runNotebook(cfg, conns, file, "", "") },
		"unknown":       func() error { return runNotebook(cfg, conns, file, "ghost", "") },
		"unusable":      func() error { return runNotebook(cfg, conns, file, "old", "") },
		"unwritable output": func() error {
			return runNotebook(cfg, conns, file, "prod", filepath.Join(dir, "no", "such", "dir", "o.html"))
		},
	} {
		if err := f(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestNewFlagsAreExclusiveModes(t *testing.T) {
	if err := checkModes(map[string]bool{"audit": true, "frontend": true}, 0); err == nil || !strings.Contains(err.Error(), "--audit and --frontend") {
		t.Errorf("%v", err)
	}
	if err := checkModes(map[string]bool{"notebook": true}, 1); err == nil {
		t.Error("-notebook took a positional connection")
	}
	if err := checkModes(map[string]bool{"notebook": true}, 0); err != nil {
		t.Errorf("%v", err)
	}
}
