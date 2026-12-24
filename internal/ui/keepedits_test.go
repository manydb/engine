package ui

import (
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/safemode"
)

// editName opens customers and leaves the unsent edit "XX" on row 1's name.
func editName(h *harness) *tableTab {
	h.t.Helper()
	h.connect()
	h.openCustomers()
	h.press("right", "e")
	h.typeText("XX")
	h.press("enter")
	t := h.a.ws().tab().(*tableTab)
	if !t.grid.HasPending() {
		h.t.Fatal("no pending edit")
	}
	return t
}

// #118: the open cell editor saves into its own cell when the mouse moves the cursor.
func TestClickWhileEditingKeepsTheCell(t *testing.T) {
	for name, act := range map[string]func(h *harness, x, y int){
		"click": func(h *harness, x, y int) { h.click(x, y) },
		"right click": func(h *harness, x, y int) {
			_, c := h.a.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
			h.pump(c)
			h.press("esc")
		},
	} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.press("right", "e")
		h.typeText("XX")
		x, y := h.at("cy@x.io")
		act(h, x, y)
		h.press("esc")
		g := h.a.ws().tab().(*tableTab).grid
		if got := g.Rows[0].Cur[1]; got != "AnnXX" || g.Rows[2].Cur[2] != "cy@x.io" || len(g.Rows[2].Dirty) > 0 || g.row != 2 {
			t.Errorf("%s: row 1 name %v, row 3 %v dirty %v, cursor row %d", name, got, g.Rows[2].Cur, g.Rows[2].Dirty, g.row)
		}
	}
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.press("right", "e")
	h.typeText("XX")
	x, y := h.at("email")
	h.click(x, y)
	h.want("Discard pending changes?") // sorting reloads: the typed text is an edit now, so it is asked about
}

// #119: what is copied from a grid is pasted cell for cell; other text splits at tabs only.
func TestPasteKeepsPlaces(t *testing.T) {
	grid := func(vals ...any) *Grid {
		g := &Grid{Editable: true}
		var rows [][]any
		for _, v := range vals {
			rows = append(rows, []any{v, "-"})
		}
		g.SetData([]gridCol{{Name: "a"}, {Name: "b"}}, rows)
		return g
	}
	in := []any{"Smith, John", "", "two\nlines", "tab\there", `"q"`, ""}
	src, dst := grid(in...), grid("1", "2", "3", "4", "5", "6")
	dst.PasteCells(ParseClip(strings.ReplaceAll(src.CopyColumn(), "\n", "\r\n"), true))
	for i, want := range in {
		if got := dst.Rows[i].Cur; got[0] != want || got[1] != "-" {
			t.Errorf("row %d: %q, want %q", i+1, got, want)
		}
	}
	for _, c := range []struct {
		text  string
		cells bool
		want  [][]any
	}{
		{"Doe, Jane\n\nx\n", true, [][]any{{"Doe, Jane"}, {""}, {"x"}}},
		{"a\tb\n\t\nc\t", false, [][]any{{"a", "b"}, {"", ""}, {"c", ""}}},
		{"\"two\nlines\"\t\"say \"\"hi\"\"\"\n\"a\" b\t\"open", true, [][]any{{"two\nlines", `say "hi"`}, {`"a" b`, `"open`}}},
		{"7,\"Doe, Jane\"", false, [][]any{{"7", "Doe, Jane"}}},
	} {
		if got := ParseClip(c.text, c.cells); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q, want %q", c.text, got, c.want)
		}
	}
	g := grid("x", "", "")
	if got := g.FormatRect(0, 0, 2, 0, FmtPlain, "t"); got != "x\n\n" {
		t.Errorf("empty rows at the end are part of the copy: %q", got)
	}
}

// #568: a NULL copied from a grid is pasted as NULL, and the word NULL as that word: from the app's own copy, and, as tab separated
// text, from another terminal or the browser too.
func TestPasteKeepsNull(t *testing.T) {
	cells := []any{nil, "NULL", "", db.Null, db.Default, "x"}
	names := []gridCol{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"}, {Name: "f"}}
	want := []any{nil, "NULL", "", nil, db.Default, "x"}
	for _, f := range []CopyFormat{FmtPlain, FmtCSV, FmtCSVHeader} {
		g := &Grid{Editable: true}
		g.SetData(names, [][]any{cells, {"1", "2", "3", "4", "5", "6"}})
		g.GoRow(1, true)
		text := g.CopyRows(f, "t")
		g.GoRow(1, false)
		g.PasteRows(ParseClip(text, false))
		if got := g.Rows[2]; !reflect.DeepEqual(got.Cur, want) || got.Dirty[4] || !got.Dirty[0] {
			t.Errorf("%s: rows %q, changed %v", f, got.Cur, got.Dirty)
		}
		g.GoRow(1, false)
		g.PasteCells(ParseClip(text, true)[map[bool]int{true: 1}[f == FmtCSVHeader]:])
		if got := g.Rows[1].Cur; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: cells %q", f, got)
		}
	}
	col := &Grid{Editable: true}
	col.SetData([]gridCol{{Name: "a"}}, [][]any{{nil}, {"NULL"}, {""}, {"z"}})
	text := col.CopyColumn()
	for _, own := range []bool{true, false} {
		if !own {
			lastClip = clipCopy{}
		}
		if got := ParseClip(text, true); !reflect.DeepEqual(got, [][]any{{nil}, {"NULL"}, {""}, {"z"}}) {
			t.Errorf("column, own copy %v: %q from %q", own, got, text)
		}
	}
	// what the browser copies for a NULL and the word (web/src/utils/copy.ts, plainText)
	if got := ParseClip("1\tNULL\t\"NULL\"", false); !reflect.DeepEqual(got, [][]any{{"1", nil, "NULL"}}) {
		t.Errorf("from the browser: %q", got)
	}
	one := &Grid{}
	one.SetData([]gridCol{{Name: "a"}}, [][]any{{"NULL"}})
	if got := one.CopyCells(FmtPlain, "t"); got != "NULL" || !reflect.DeepEqual(ParseClip(got, true), [][]any{{"NULL"}}) {
		t.Errorf("one value is copied as it is: %q", got)
	}
}

// #751: tab separated text holds every value in its place for another terminal and the browser too, which do not have the copied cells.
func TestCopiedTextKeepsPlaces(t *testing.T) {
	cells := [][]any{{"x", "y", int64(3)}, {"tab\tin", "line\nbreak", int64(5)}, {`"q" x`, `say "hi"`, nil}, {"=1\n2", "\tt", "NULL"}, {"", "a\n", ""}}
	g := &Grid{Editable: true}
	g.SetData([]gridCol{{Name: "a"}, {Name: "b"}, {Name: "n"}}, cells)
	g.GoRow(4, true)
	text := g.CopyRows(FmtPlain, "t")
	// the text the browser copies for the same cells (web/tests/copy.test.mjs)
	if want := "x\ty\t3\n\"tab\tin\"\t\"line\nbreak\"\t5\n\"\"\"q\"\" x\"\tsay \"hi\"\tNULL\n\"'=1\n2\"\t\"'\tt\"\t\"NULL\"\n\t\"a\n\"\t"; text != want {
		t.Errorf("copied\n%q, want\n%q", text, want)
	}
	want := func(c int) (out []any) {
		for _, r := range cells {
			out = append(out, r[c])
		}
		return out
	}
	lastClip = clipCopy{} // another terminal
	to := &Grid{Editable: true}
	to.SetData(g.Cols, [][]any{{1, 1, 1}, {1, 1, 1}, {1, 1, 1}, {1, 1, 1}, {1, 1, 1}, {1, 1, 1}})
	to.PasteCells(ParseClip(text, true))
	for c := range g.Cols {
		for r, w := range want(c) {
			if got := to.Rows[r].Cur[c]; !sameValue(got, w) {
				t.Errorf("row %d, column %d: %q, want %q", r, c, got, w)
			}
		}
	}
	if to.Rows[5].Cur[0] != 1 {
		t.Errorf("the row below was written: %q", to.Rows[5].Cur)
	}
	g.GoCol(1, false)
	text = g.CopyColumn()
	lastClip = clipCopy{}
	if got := ParseClip(text, true); !reflect.DeepEqual(got, [][]any{{"y"}, {"line\nbreak"}, {`say "hi"`}, {"'\tt"}, {"a\n"}}) {
		t.Errorf("the column: %q from %q", got, text)
	}
}

// #120: a reconnect keeps unsent edits and loads the other tabs again.
func TestReconnectKeepsEdits(t *testing.T) {
	h := newHarness(t, nil)
	tt := editName(h)
	h.run("reconnect")
	h.press("y")
	if !tt.grid.HasPending() || !tt.grid.Editable || tt.grid.Rows[0].Cur[1] != "AnnXX" {
		t.Fatalf("pending %v editable %v row %v", tt.grid.HasPending(), tt.grid.Editable, tt.grid.Rows[0].Cur)
	}
	tt.Discard()
	h.fake.rows = [][]any{{int64(9), "New", "n@x.io"}}
	h.run("reconnect")
	h.press("y")
	h.want("New")
}

// #122: renaming a table whose tab has unsent edits asks before the tab closes.
func TestRenameAsksAboutEdits(t *testing.T) {
	h := newHarness(t, nil)
	tt := editName(h)
	rename := func() {
		h.pump(h.a.ws().sb.renameDialog(tt.ref))
		h.typeText("2")
		h.press("enter")
	}
	rename()
	h.want("Discard pending changes in the tab(s) being closed?")
	h.press("esc")
	if len(h.a.ws().tabs) != 1 || !tt.grid.HasPending() {
		t.Fatal("cancel keeps the tab and its edits")
	}
	rename()
	h.press("y")
	if len(h.a.ws().tabs) != 0 {
		t.Fatal("the tab of the old name is still open")
	}
}

// #123, #134: quitting and disconnecting name everything that is lost.
func TestQuitAndDisconnectNameLosses(t *testing.T) {
	h := newHarness(t, nil)
	editName(h)
	h.prefix("e")
	h.queryTab().inTx = true
	h.a.ws().jobCancel = func() {}
	h.a.confirmQuit()
	h.want("has an open transaction. Quit and roll back?")
	h.want("everything since BEGIN is rolled back")
	h.want("The export, import, search or backup in shop is stopped")
	h.want("Pending edits in 1 tab of shop will be lost.")
	h.press("esc")
	h.a.ws().disconnect()
	h.want("All of its tabs are closed.")
	h.want("everything since BEGIN is rolled back")
	h.want("Pending edits in 1 tab of shop will be lost.")
}

// #136: a truncate loads the open tab again, and its form says when edits go with it.
func TestTruncateReloadsTheTab(t *testing.T) {
	h := newHarness(t, nil)
	tt := editName(h)
	h.press("ctrl+h")
	h.fake.rows = nil
	h.pump(h.a.ws().sb.adminOp(db.OpTruncate))
	h.want("Pending edits in 1 tab will be lost.")
	h.typeText("customers")
	h.press("enter")
	if len(tt.grid.Rows) != 0 {
		t.Fatalf("%d rows still shown", len(tt.grid.Rows))
	}
}

// #1123: what a truncate with Cascade empties besides the table is named before it is sent, once.
func TestTruncateNamesWhatCascadeEmpties(t *testing.T) {
	for _, c := range []struct {
		level   safemode.Level
		empties []string
		asks    string
	}{
		{safemode.Silent, []string{"orders (12 rows)", "items (1 row)"}, "Also empty 2 tables?"},
		{safemode.Silent, nil, ""},
		{safemode.Alert1, []string{"orders (12 rows)"}, "Alert Mode 1: send to the server?"},
		{safemode.Safe1, []string{"orders (12 rows)"}, "Also empty 1 table?"}, // the password form cuts the statements off
	} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.press("ctrl+h")
		h.fake.empties, h.a.ws().level = c.empties, c.level
		h.pump(h.a.ws().sb.adminOp(db.OpTruncate))
		h.typeText("customers")
		h.press("enter")
		if c.asks == "" {
			if len(h.fake.applied) != 1 {
				t.Errorf("%s: a truncate of one table was not sent", c.level)
			}
			continue
		}
		h.want(c.asks)
		if len(h.fake.applied) != 0 {
			t.Errorf("%s: sent before it was asked", c.level)
		}
		if c.level != safemode.Alert1 {
			h.want(c.empties[0])
		}
		if c.level == safemode.Silent {
			h.press("enter")
			if len(h.fake.applied) != 0 {
				t.Error("Enter sent it")
			}
			h.pump(h.a.ws().sb.adminOp(db.OpTruncate))
			h.typeText("customers")
			h.press("enter", "y")
			if len(h.fake.applied) != 1 {
				t.Error("y did not send it")
			}
		}
	}
}
