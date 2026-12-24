package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/store"
)

// #1060: a page found by its key stays with its rows when rows come and go before it, whatever reads it again.
func TestPagesByKeyInTheTable(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.General.RowLimit = 100
	km, _ := cfg.Keymap()
	state, _ := store.LoadState(filepath.Join(dir, "state.json"))
	h := &harness{t: t, wait: 20 * time.Second, a: NewApp(&Deps{Cfg: cfg, Keys: km, Conns: []config.Connection{{Name: "t", Driver: config.SQLite, Database: filepath.Join(dir, "t.db")}}, ConnPath: filepath.Join(dir, "c.toml"), State: state,
		Hist: &store.History{Dir: filepath.Join(dir, "h")}, Queries: &store.Queries{Root: filepath.Join(dir, "q")}, NoTimers: true, Connect: DefaultConnect})}
	h.a.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	h.press("enter")
	w := h.a.ws()
	if w == nil {
		t.Fatalf("no connection:\n%s", h.screen())
	}
	t.Cleanup(func() { w.sess.Close() })
	exec := func(q string) *db.Result {
		t.Helper()
		res, err := w.sess.Exec(context.Background(), q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return res
	}
	exec("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT, secret TEXT)")
	exec("INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 5000) SELECT i * 10, 'v' || i, 's' || i FROM c")
	h.pump(w.sb.load())
	h.pump(w.openObject(db.ObjRef{Name: "t", Kind: db.KindTable}, true))
	tt := w.tab().(*tableTab)
	tt.hidden["secret"] = true
	h.run("reload_tab")
	page := func(what string, first, offset int64, byKey bool) {
		t.Helper()
		if len(tt.grid.Rows) != 100 || tt.grid.Rows[0].Orig[0] != first || int64(tt.offset) != offset || (tt.at != nil) != byKey {
			t.Fatalf("%s: %d rows from %v at offset %d, by key %v; want %d at %d, %v\n%s", what, len(tt.grid.Rows), tt.grid.Rows[0].Orig[0], tt.offset, tt.at != nil, first, offset, byKey, h.screen())
		}
	}
	page("first page", 10, 0, false)
	for range 36 {
		h.run("next_page")
	}
	page("page 37", 36010, 3600, true)
	h.want("rows 3601–3700 of 5000")

	exec("INSERT INTO t VALUES (1, 'new', ''), (2, 'new', ''), (3, 'new', '')")
	exec("DELETE FROM t WHERE id BETWEEN 1000 AND 1090")
	h.run("reload_tab")
	page("reload", 36010, 3600, true)

	tt.grid.GoRow(2, false)
	h.run("duplicate_rows") // reads the hidden column
	h.want("duplicated 1 row(s), with the hidden secret")
	h.run("commit")
	if r := exec("SELECT v, secret FROM t WHERE id > 50000"); len(r.Rows) != 1 || r.Rows[0][0] != "v3603" || r.Rows[0][1] != "s3603" {
		t.Fatalf("the copy is %v\n%s", r.Rows, h.screen())
	}
	page("after a commit", 36010, 3600, true)
	tt.grid.GoRow(0, false)
	h.run("delete_rows")
	h.run("commit")
	if r := exec("SELECT id FROM t WHERE id IN (36000, 36010, 36020)"); fmt.Sprint(r.Rows) != "[[36000] [36020]]" {
		t.Fatalf("left are %v", r.Rows)
	}
	page("after a delete", 36020, 3600, true)

	h.run("next_page")
	page("page 38", 37020, 3700, true)
	h.run("prev_page")
	page("back", 36020, 3600, true)

	// a load that is cancelled goes back to the page that is shown
	seq := tt.guard(func() tea.Cmd { tt.toPage(tt.offset+tt.limit, tt.next); return tt.load() })
	if seq == nil || tt.next != nil {
		t.Fatal("the page beside one that is on its way is not known")
	}
	h.pump(tt.CancelWork())
	page("cancelled", 36020, 3600, true)
	h.run("next_page")
	page("page 38 after the cancel", 37020, 3700, true)

	// a sort has another order, a page number is an offset
	h.pump(tt.sortBy("v"))
	h.run("next_page")
	if tt.at != nil || tt.offset != 100 {
		t.Fatalf("sorted by v: offset %d, by key %v", tt.offset, tt.at)
	}
	h.pump(tt.sortBy("id"))
	h.run("next_page")
	page("sorted by the key", 980, 100, true) // three rows more, ten less
	h.run("prev_page")
	page("the first page again", 1, 0, false)
}

// The rows after a page of a walk are counted by nobody: Next must not end where the count and a stale offset say so.
func TestNextPageGoesByTheWalk(t *testing.T) {
	tt := &tableTab{limit: 100, offset: 400, loadedRows: 100, counted: true, count: db.Count{N: 450, Exact: true}}
	if tt.hasNextPage() {
		t.Error("the count says that this is the last page")
	}
	tt.walked = &db.Walked{Offset: 400, More: true}
	if !tt.hasNextPage() {
		t.Error("the server had rows after it")
	}
}
