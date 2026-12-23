package ui

import (
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// TestNamesAreDrawnOnOneLine (#467): SQLite and MySQL call a column without an alias after its source text, line breaks
// included, and a table can be called anything. A name is drawn like a value (⏎, →, ␛) and stays what it is for the SQL.
func TestNamesAreDrawnOnOneLine(t *testing.T) {
	old := customerCols
	defer func() { customerCols = old }()
	const col, table = "case when x\n  then 'high'\r\nend", "a\nb\tc\x1b[31m"
	customerCols = []db.Column{old[0], {Name: col, Type: "text", Nullable: true}, {Name: "cr\rX\u009b", Type: "text", Nullable: true}}
	h := newHarness(t, nil)
	h.fake.objs = []db.Object{{ObjRef: db.ObjRef{Schema: "public", Name: table, Kind: db.KindTable}}}
	h.press("enter")
	w := h.a.ws()
	check := func(what string, wants ...string) {
		t.Helper()
		h.fits(what)
		s := h.screen()
		if n := strings.Count(s, "\n") + 1; n != h.a.h {
			t.Errorf("%s: %d lines on a terminal of %d", what, n, h.a.h)
		}
		if strings.ContainsFunc(s, func(r rune) bool { return r != '\n' && isControl(r) }) {
			t.Errorf("%s: a control character reaches the terminal", what)
		}
		for _, want := range wants {
			if !strings.Contains(s, want) {
				t.Errorf("%s: no %q in\n%s", what, want, s)
			}
		}
	}
	const drawn, head = "a⏎b→c␛[31m", "case when x⏎  then 'high'⏎end"
	check("sidebar", drawn)
	h.press("enter")
	check("grid", drawn, head, "cr⏎X<U+009B>")
	x, y := h.at("cy@x.io") // the third row: the header is one line, so a click finds it
	h.click(x, y)
	g := w.tab().(*tableTab).grid
	if g.row != 2 || g.Cols[1].Name != col {
		t.Errorf("a click on the third row selects row %d (column %q)", g.row+1, g.Cols[1].Name)
	}
	h.press("left")
	h.prefix("enter")
	check("quick look", head)
	h.press("esc", "space")
	check("row details", head)
	h.press("space")
	h.run("columns")
	check("columns", head)
	h.press("esc")
	h.run("filters")
	check("filters")
	h.press("esc")
	h.run("show_structure")
	check("structure", head)
	h.run("show_ddl")
	check("ddl")
	h.press("ctrl+h", "m")
	check("menu", drawn)
	h.press("esc")
	h.prefix("delete")
	check("delete", "Delete "+drawn+"?")
	h.press("esc")
	h.run("open_anything")
	check("open anything", drawn)
	h.press("esc")
	if got := w.tab().(*tableTab).ref.Name; got != table {
		t.Errorf("the table is called %q", got)
	}
	h.run("show_data")
	h.press("ctrl+l", "left", "left", "right")
	if out := g.CopyRows(FmtInsert, table); !strings.Contains(out, col) || !strings.Contains(out, table) {
		t.Errorf("the copied SQL does not hold the real names: %q", out)
	}
}

func TestDocumentKeysAreDrawnOnOneLine(t *testing.T) {
	docs := []string{"{\"bad\\nkey\": 1, \"c1\u009b\": 2, \"\\u001b[31mred\": 3}"}
	th := NewTheme(config.Defaults().Theme)
	tree := stripANSI(newDocTree(docs).view(th, 60, 4))
	for _, want := range []string{"bad⏎key: 1", "c1<U+009B>: 2", "␛[31mred: 3"} {
		if !strings.Contains(tree, want) {
			t.Errorf("no %q in the tree:\n%s", want, tree)
		}
	}
	if n := strings.Count(tree, "\n"); n != 3 {
		t.Errorf("the tree is %d lines high, not 4:\n%s", n+1, tree)
	}
	if js := (&tableTab{docs: docs}).jsonView(th, 60, 6); strings.Contains(js, "\u009b") || !strings.Contains(stripANSI(js), "c1<U+009B>") {
		t.Errorf("the Json view:\n%q", js)
	}
}
