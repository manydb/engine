package ui

import (
	"fmt"
	"path/filepath"
	"testing"

	"manydb/internal/db"
)

// A text that is not UTF-8 is filtered by and followed as its cell shows it, like in the web UI: the saved state is JSON, which has
// U+FFFD in the place of the wrong bytes (engine#1144).
func TestFlowFilterByTextThatIsNotUTF8(t *testing.T) {
	h := newURLHarness(t, "sqlite://"+filepath.Join(t.TempDir(), "t.db"))
	h.press("enter")
	for _, q := range []string{"CREATE TABLE p (k TEXT PRIMARY KEY)", "CREATE TABLE c (id INTEGER PRIMARY KEY, k TEXT REFERENCES p (k))",
		"INSERT INTO p VALUES (CAST(X'61ff62' AS TEXT)), ('a')", "INSERT INTO c VALUES (1, CAST(X'61ff62' AS TEXT)), (2, 'a')"} {
		h.query(q)
	}
	open := func(name string) *tableTab {
		tab := newTableTab(h.a.ws(), h.a.ws().newID(), db.ObjRef{Schema: "main", Name: name, Kind: db.KindTable})
		h.pump(h.a.ws().addTab(tab))
		return tab
	}
	check := func(tab *tableTab, rows int) {
		t.Helper()
		if tab.err != "" || len(tab.grid.Rows) != rows {
			t.Fatalf("%s: %d rows, want %d %s", tab.ref.Name, len(tab.grid.Rows), rows, tab.err)
		}
		if f := tab.applied().Filters; rows == 1 && fmt.Sprint(f[0].Op, f[0].Value) != `=\x61ff62` {
			t.Errorf("filter %+v", f)
		}
	}
	tab := open("c")
	check(tab, 2)
	tab.grid.GoCol(1, false)
	h.pump(tab.quickFilter())
	h.want(`= \x61ff62`)
	h.press("enter")
	check(tab, 1)
	if f := h.a.d.State.Table(tab.stateKey()).Filters.Filters; len(f) != 1 || f[0].Value != `\x61ff62` {
		t.Errorf("saved as %+v", f)
	}
	tab.grid.GoCol(1, false)
	h.pump(tab.followFK())
	if to := h.a.ws().tab().(*tableTab); to.ref.Name != "p" {
		t.Fatalf("followed to %s", to.ref.Name)
	} else {
		check(to, 1)
	}
}
