package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/db"
)

func TestBoardQueuesARunAndSurvivesNarrowPanes(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	v := &boardView{w: h.a.ws(), b: board.Board{Name: "b"}, running: true}
	if v.run() != nil || v.queued == nil {
		t.Fatal("a run during a run must be queued, not dropped")
	}
	for _, w := range []int{0, 1, 2, 3} {
		tile(h.a.th, &board.PanelResult{Panel: board.Panel{Title: "t", Kind: "table"}}, w, false)
	}
}

func TestBoardEmptyTablePanel(t *testing.T) {
	r := &board.PanelResult{Panel: board.Panel{Title: "t", Kind: "table"}, Result: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}}}}
	if s := ansi.Strip(strings.Join(tile(NewTheme(config.Theme{}), r, 30, false), "\n")); !strings.Contains(s, "no rows") {
		t.Errorf("an empty panel must say so:\n%s", s)
	}
}

func TestM3BoardRunsItsPanels(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	writeTo(t, filepath.Join(config.DataDir(), "boards", "sales.toml"), `name = "Sales"
[[var]]
name = "who"
default = "x"
[[panel]]
title = "People"
kind = "table"
query = "select * from customers"
[[panel]]
title = "Total"
kind = "number"
query = "select 1"
`, 0o644)
	h := newHarness(t, nil)
	h.connect()
	h.prefix("m")
	h.want("Sales")
	h.press("enter")
	v := topView(h)
	for _, s := range []string{"Board Sales", "People", "ann@x.io", "Total", "who=x"} {
		if !strings.Contains(v, s) {
			t.Fatalf("board lacks %q:\n%s", s, v)
		}
	}
	h.press("esc")
	if len(h.a.overlays) != 0 {
		t.Fatal("Esc should close the board")
	}
}

func TestM3AddChartToBoard(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	h := newHarness(t, nil)
	h.connect()
	queryResult(h, "select * from customers")
	h.prefix("g")
	h.press("b")
	h.want("Add to Metrics Board")
	setField(t, h, "name", "cust")
	h.press("enter")
	if b, err := os.ReadFile(filepath.Join(config.DataDir(), "boards", "cust.toml")); err != nil || !strings.Contains(string(b), "select * from customers") {
		t.Fatalf("board file %q: %v", b, err)
	}
}

func TestM5BoardConnectionAndDuplicate(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	writeTo(t, filepath.Join(config.DataDir(), "boards", "sales.toml"), `name = "Sales"
connection = "elsewhere"
[[panel]]
title = "Total"
kind = "number"
query = "select 1"
`, 0o644)
	h := newHarness(t, nil)
	h.connect()
	h.prefix("m")
	h.press("enter")
	h.want("not open")
	h.press("esc")
	h.prefix("m")
	h.press("d")
	if _, err := os.Stat(filepath.Join(config.DataDir(), "boards", "Sales copy.toml")); err != nil {
		t.Fatalf("duplicate not saved: %v", err)
	}
}

func TestM7BoardButtonRunsItsTargetAndDependents(t *testing.T) {
	boardsDir(t)
	err := board.Save(board.Board{Name: "ops", Panels: []board.Panel{
		{Title: "Total", Kind: "number", Query: "select 1"},
		{Title: "Refresh", Kind: "button", Target: "Total"},
		{Title: "Detail", Kind: "table", Query: "select * from customers", RefreshOn: "Total"},
		{Title: "Other", Kind: "table", Query: "select 2"},
		{Title: "Load", Kind: "import", Table: "orders"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, nil)
	h.connect()
	h.run("metrics")
	h.press("enter")
	h.want("Board ops")
	h.want("[ ↵ ] run Total")
	before := len(h.fake.execs)
	h.press("tab", "enter") // the Refresh button
	ran := h.fake.execs[before:]
	if len(ran) != 2 || ran[0] != "select 1" || ran[1] != "select * from customers" {
		t.Fatalf("a button runs its target and the panels that refresh on it: %v", ran)
	}
	before = len(h.fake.execs)
	h.press("tab", "tab") // Other: runs alone
	h.press("enter")
	if ran := h.fake.execs[before:]; len(ran) != 1 || ran[0] != "select 2" {
		t.Fatalf("single panel: %v", ran)
	}
	h.press("tab", "enter") // Load: the import wizard aimed at orders
	h.want("Import data")
	if f := h.a.overlays[len(h.a.overlays)-1].(*formDlg); f.values()["table"] != "orders" {
		t.Fatalf("import form %v", f.values())
	}
}

func TestM7BoardsNewRenameDelete(t *testing.T) {
	boardsDir(t)
	h := newHarness(t, nil)
	h.connect()
	h.run("metrics")
	h.press("n")
	setField(t, h, "name", "sales")
	setField(t, h, "title", "Rows")
	setField(t, h, "query", "select 1")
	h.press("enter")
	if _, err := os.Stat(filepath.Join(board.Dir(), "sales.toml")); err != nil {
		t.Fatal(err)
	}
	h.want("sales")
	h.press("e")
	setField(t, h, "name", "revenue")
	h.press("enter")
	if _, err := os.Stat(filepath.Join(board.Dir(), "sales.toml")); err == nil {
		t.Fatal("the old file goes after a rename")
	}
	if b, err := board.Load(filepath.Join(board.Dir(), "revenue.toml")); err != nil || b.Name != "revenue" || len(b.Panels) != 1 {
		t.Fatalf("%+v %v", b, err)
	}
	h.want("revenue")
	h.press("x")
	setField(t, h, "confirm", "nope")
	h.press("enter")
	h.want("type “revenue”")
	setField(t, h, "confirm", "revenue")
	h.press("enter")
	if bs, _ := board.List(); len(bs) != 0 {
		t.Fatalf("boards left: %+v", bs)
	}
}

// TestBoardHighlightStaysOnTheScreen: Tab went to panels below the window without scrolling, and the scroll keys left the
// highlight behind; Enter then ran a panel nobody saw.
func TestBoardHighlightStaysOnTheScreen(t *testing.T) {
	boardsDir(t)
	b := board.Board{Name: "big"}
	for i := range 15 { // an odd number: the last row of two columns has one panel
		b.Panels = append(b.Panels, board.Panel{Title: fmt.Sprintf("P%02d", i), Kind: "number", Query: fmt.Sprintf("select %d", i)})
	}
	if err := board.Save(b); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, nil)
	h.connect()
	h.run("metrics")
	h.press("enter")
	h.want("Board big")
	mark := regexp.MustCompile(`▸(P\d\d)`)
	check := func(when string) string {
		t.Helper()
		m := mark.FindAllStringSubmatch(h.screen(), -1)
		if len(m) != 1 {
			t.Fatalf("%s: %d highlighted panels on the screen:\n%s", when, len(m), h.screen())
		}
		before := len(h.fake.execs)
		h.press("enter")
		if ran, want := h.fake.execs[before:], strings.Replace(m[0][1], "P0", "P", 1); len(ran) != 1 || ran[0] != "select "+want[1:] {
			t.Fatalf("%s: %s is highlighted, Enter ran %v", when, m[0][1], ran)
		}
		return m[0][1]
	}
	is := func(when, want string) {
		t.Helper()
		if got := check(when); got != want {
			t.Fatalf("%s: %s is highlighted, want %s", when, got, want)
		}
	}
	wheel := func(b tea.MouseButton) {
		_, cmd := h.a.Update(tea.MouseWheelMsg{Button: b})
		h.pump(cmd)
	}
	for _, s := range [][2]int{{120, 36}, {80, 24}, {60, 16}, {200, 20}} {
		size := fmt.Sprintf("%dx%d ", s[0], s[1])
		h.size(s[0], s[1])
		h.press("home")
		for h.screen(); check(size+"start") != "P00"; {
			h.press("shift+tab")
		}
		for i := range 15 {
			is(size+"tab", fmt.Sprintf("P%02d", i))
			h.press("tab")
		}
		is(size+"tab past the last", "P00")
		if !strings.Contains(h.screen(), "updated") {
			t.Fatalf("%sthe first panel shows the head too:\n%s", size, h.screen())
		}
		h.press("shift+tab")
		is(size+"shift+tab from the first", "P14")
		h.press("tab")
		for _, k := range []string{"pgdown", "pgdown", "down", "down", "down", "pgdown", "up", "pgup", "end", "up", "home"} {
			h.press(k)
			check(size + k)
		}
		for range 60 {
			wheel(tea.MouseWheelDown)
			check(size + "wheel down")
		}
		if !strings.Contains(h.screen(), "P14") {
			t.Fatalf("%sthe wheel does not reach the last panel:\n%s", size, h.screen())
		}
		for range 60 {
			wheel(tea.MouseWheelUp)
			check(size + "wheel up")
		}
	}
	h.size(200, 50)
	for range 5 {
		h.press("tab")
	}
	at := check("before the resize")
	for _, s := range [][2]int{{80, 24}, {120, 16}, {60, 24}, {200, 50}} {
		h.size(s[0], s[1])
		is(fmt.Sprintf("resized to %dx%d", s[0], s[1]), at)
	}
	// scrolling a little keeps the highlight where it is, and the window where the user put it
	h.size(120, 40)
	for h.screen(); check("back") != "P05"; {
		h.press("tab")
	}
	h.press("home", "down")
	d := h.a.overlays[len(h.a.overlays)-1].(*paneDlg)
	h.screen()
	if d.top != 1 {
		t.Fatalf("one line down shows line %d", d.top)
	}
	is("one line down", "P05")
}

func TestBoardRefusesAPanelThatWrites(t *testing.T) {
	boardsDir(t)
	h := newHarness(t, nil)
	h.connect()
	h.prefix("m")
	h.press("n")
	setField(t, h, "name", "ops")
	setField(t, h, "title", "Bad")
	setField(t, h, "query", "delete from customers")
	h.press("enter")
	h.want("not read-only; boards only run")
	if _, ok := h.a.overlays[len(h.a.overlays)-1].(*formDlg); !ok {
		t.Fatal("the form stays open")
	}
	if l, err := board.List(); len(l) > 0 || err != nil {
		t.Fatalf("saved: %v %v", l, err)
	}
	setField(t, h, "query", "select 1")
	h.press("enter")
	h.want("created board ops")
}

// Closing a board stops its queries on the server, and a board that is still reading says for how long, beside the time of its numbers.
func TestClosingABoardStopsItsQueries(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	v := &boardView{w: h.a.ws(), b: board.Board{Name: "slow", Panels: []board.Panel{{Title: "a", Kind: "number", Query: "select sleep"}}}, vals: map[string]string{}}
	ended, cmd := make(chan struct{}), v.run()
	go func() { cmd(); close(ended) }() // the fake's sleep only ends when it is cancelled
	if head := v.lines(h.a.th, 120)[0]; !strings.Contains(head, "running…") {
		t.Errorf("head: %q", head)
	}
	v.since, v.at = time.Now().Add(-12*time.Second), time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	if head := v.lines(h.a.th, 120)[0]; !strings.Contains(head, "updated 03:04:05 · running for 12 s…") {
		t.Errorf("head: %q", head)
	}
	v.close()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the query goes on")
	}
}
