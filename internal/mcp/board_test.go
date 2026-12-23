package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/db"
)

// abortSess behaves like PostgreSQL: after an error every statement fails until the transaction ends.
type abortSess struct {
	*fakeSess
	aborted bool
}

func (a *abortSess) Pin(context.Context) (db.Session, error) { return a, nil }
func (a *abortSess) Exec(ctx context.Context, stmt string, n int) (*db.Result, error) {
	switch {
	case stmt == "ROLLBACK":
		a.aborted = false
	case a.aborted:
		return nil, errors.New("current transaction is aborted")
	case strings.Contains(stmt, "nope"):
		a.aborted = true
		return nil, errors.New("relation nope does not exist")
	}
	return a.fakeSess.Exec(ctx, stmt, n)
}

// A panel that fails says so and the next panels still run; the query timeout covers the call.
func TestRunBoardPanelsFailAlone(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := board.Save(board.Board{Name: "b", Connection: "c", Panels: []board.Panel{
		{Title: "bad", Kind: "table", Query: "SELECT * FROM nope"}, {Title: "good", Kind: "number", Query: "SELECT 1"}}}); err != nil {
		t.Fatal(err)
	}
	as := &abortSess{fakeSess: &fakeSess{}}
	s := New(config.Config{General: config.General{RowLimit: 10, QueryTimeoutSecs: 5}}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return as, func() {}, nil }
	s.Boards = true
	call(t, s, nil, "open_connection", map[string]any{"connection": "c"})
	out, bad := call(t, s, nil, "run_board", map[string]any{"name": "b"})
	if bad || !strings.Contains(out, "nope does not exist") || strings.Contains(out, "aborted") || !strings.Contains(out, `"number":"1"`) {
		t.Error(out)
	}
	last := as.fakeSess.log()
	if len(last) == 0 || last[len(last)-1] != "ROLLBACK" {
		t.Errorf("ran %v", last)
	}
	slow := &slowPanel{fakeSess: &fakeSess{}}
	s.cfg.General.QueryTimeoutSecs = 1
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return slow, func() {}, nil }
	call(t, s, nil, "disconnect", map[string]any{"connection": "c"})
	call(t, s, nil, "open_connection", map[string]any{"connection": "c"})
	if out, _ := call(t, s, nil, "run_board", map[string]any{"name": "b"}); !strings.Contains(out, "deadline exceeded") {
		t.Errorf("no timeout: %s", out)
	}
}

type slowPanel struct{ *fakeSess }

func (p *slowPanel) Pin(context.Context) (db.Session, error) { return p, nil }
func (p *slowPanel) Exec(ctx context.Context, stmt string, n int) (*db.Result, error) {
	if !strings.HasPrefix(stmt, "SELECT") {
		return p.fakeSess.Exec(ctx, stmt, n)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return p.fakeSess.Exec(ctx, stmt, n)
	}
}
