package ui

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
)

// fits checks that every line of the screen is exactly as wide as the terminal and that there are no more than its rows.
func (h *harness) fits(what string) {
	h.t.Helper()
	lines := strings.Split(h.screen(), "\n")
	if len(lines) > h.a.h {
		h.t.Errorf("%s: %d lines on a terminal of %d", what, len(lines), h.a.h)
	}
	for i, l := range lines {
		if width(l) != h.a.w {
			h.t.Errorf("%s: line %d is %d cells wide, not %d: %q", what, i, width(l), h.a.w, l)
		}
	}
}

func (h *harness) size(w, ht int) { h.a.Update(tea.WindowSizeMsg{Width: w, Height: ht}) }

// #129: the active tab is always in the bar, and a click still opens the tab under the pointer.
func TestActiveTabInView(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	for i := 0; i < 8; i++ {
		h.prefix("e")
	}
	w := h.a.ws()
	for i := range w.tabs {
		w.selectTab(i)
		bar := []rune(strings.Split(h.screen(), "\n")[1])
		label := fmt.Sprintf(" %d ≡ %s ", i+1, w.tabs[i].Title())
		if !strings.Contains(string(bar), label) {
			t.Fatalf("tab %d is not in the bar: %s", i+1, string(bar))
		}
		sbW, _, _, _, _ := w.layout(h.a.w, h.a.bodyH())
		x := strings.Index(string(bar), label)
		x = len([]rune(string(bar)[:x])) - sbW - 1
		if got := w.tabAt(x+2, 0); got != i {
			t.Errorf("a click on tab %d opens %d", i+1, got+1)
		}
	}
}

func TestActiveResultTabInView(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	h.prefix("e")
	h.typeText(strings.Repeat("select 1; ", 13))
	h.press("esc")
	h.prefix("alt+enter")
	q := h.queryTab()
	if len(q.res) != 13 {
		t.Fatalf("%d results", len(q.res))
	}
	for _, i := range []int{0, 6, 12} {
		q.rc = i
		h.want(" " + q.res[i].title + " ")
		h.fits("results")
	}
	x := 2 // the bar starts with "‹ "
	if q.clickResults(x, 0, false); q.rc >= 12 || q.rc == 0 {
		t.Errorf("a click on the first tab shown opened result %d", q.rc+1)
	}
}

// #130: with room for one side pane the details replace the sidebar; with none, a message says so.
func TestRowDetailsInANarrowTerminal(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.size(74, 20)
	h.a.ws().showDetail = false
	h.press("space")
	h.want("Row details")
	h.pump(h.a.run("focus_left"))
	h.want("Objects")
	h.size(45, 20)
	h.pump(h.a.run("toggle_row_detail"))
	if !strings.Contains(h.a.toast, "too narrow") || h.a.ws().showDetail {
		t.Errorf("toast %q", h.a.toast)
	}
}

// #131, #132: control characters show as marks and take the cells they are counted for.
func TestControlCharactersAreDrawn(t *testing.T) {
	for in, want := range map[string]string{"a\x1b]0;x\x07b": "a␛]0;x␇b", "\x1b[31mred": "␛[31mred", "a\r\nb\tc\x7f": "a⏎b→c␡", "a\u009bb": "a<U+009B>b", "é日": "é日"} {
		if got := cellText(in); got != want {
			t.Errorf("%q is drawn as %q, want %q", in, got, want)
		}
	}
	l := newLine("one\ntwo\t\x1b")
	if got := stripANSI(l.View(20, NewTheme(config.Defaults().Theme), true)); !strings.HasPrefix(got, "one⏎two→␛") || width(got) != 20 {
		t.Errorf("field %q", got)
	}
	if got := strings.Join(errorLines(NewTheme(config.Defaults().Theme), "bad \x1b[2J value", 60), ""); strings.Contains(got, "\x1b[2J") {
		t.Errorf("error %q", got)
	}
}

// #133: the jobs list follows the selection.
func TestJobsListScrolls(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	w := h.a.ws()
	for i := 1; i <= 30; i++ {
		w.jobs = append(w.jobs, &jobEntry{kind: "export", title: fmt.Sprintf("job-%02d.csv", i), done: true, file: "/tmp/x"})
	}
	w.jobsAction()
	for i := 0; i < 29; i++ {
		h.press("down")
	}
	h.want("job-30.csv")
	h.want("dismiss")
	h.fits("jobs")
}

// #135: the host stays readable at every width.
func TestHostColumnIsReadable(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.Host, c.Port = "10.11.12.13", 5432 })
	for _, w := range []int{80, 100, 117, 118, 130, 140, 141, 160} {
		h.size(w, 30)
		if s := h.screen(); !strings.Contains(s, "10.11.") || strings.Contains(s, "HOSTLAST") {
			t.Errorf("%d columns:\n%s", w, s)
		}
	}
	h.size(150, 30)
	h.want("Quick start")
}

// #137: an error too long for the status line is shown whole.
func TestLongErrorIsReadable(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.size(80, 24)
	h.a.fail(errors.New(`ERROR: update or delete on table "customers" violates foreign key constraint "orders_customer_id_fkey" on table "orders" (SQLSTATE 23503)`))
	h.want("(SQLSTATE 23503)")
	h.fits("long error")
	h.a.fail(errors.New("short"))
	h.want("✗ short")
}

// #139: a cut never changes the width.
func TestFitWideCharacters(t *testing.T) {
	for w := 1; w < 11; w++ {
		if got := fit("日本語日本", w); width(got) != w {
			t.Errorf("fit(%d) = %q, %d cells", w, got, width(got))
		}
		if got := splice("日本語日本ab", "xx", w, 2); width(got) != 12 || strings.Index(stripANSI(got), "xx") < 0 {
			t.Errorf("splice(%d) = %q, %d cells", w, got, width(got))
		}
	}
}

// #145: dialogs show their text whole at 80 columns.
func TestDialogsAreWholeAt80Columns(t *testing.T) {
	th := NewTheme(config.Defaults().Theme)
	text := func(o Overlay) string {
		s := stripANSI(o.View(th, 80, 24))
		return strings.Join(strings.Fields(strings.NewReplacer("│", " ", "╭", " ", "─", " ", "╮", " ").Replace(s)), " ")
	}
	f := newForm("Export", []formField{{Key: "path", Label: "File", Kind: fText, Value: "exports/customers-of-the-year-2026.csv"},
		{Key: "all", Label: "All result tabs (one file each: name-1, name-2...)", Kind: fBool}}, func(map[string]string) tea.Cmd { return nil })
	f.err = "the folder /a/rather/long/path/to/some/folder does not exist, and neither does the one that it should be in"
	if s := text(f); !strings.Contains(s, "customers-of-the-year-2026.csv") || !strings.Contains(s, "name-1, name-2...)") || !strings.Contains(s, "it should be in") {
		t.Errorf("form: %s", s)
	}
	long := "/Users/someone/Documents/reports/" + strings.Repeat("deep/", 8) + "the-file.sql"
	if s := strings.ReplaceAll(text(&confirmDlg{title: "Overwrite " + long + "?", yes: "Overwrite", danger: true}), " ", ""); !strings.Contains(s, "the-file.sql?") {
		t.Errorf("confirm: %s", s)
	}
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	h.a.showHelp()
	help := h.a.overlays[len(h.a.overlays)-1]
	if s := text(help); !strings.Contains(s, "or in Settings") || !strings.Contains(s, "-bugreport") {
		t.Errorf("help: %s", s)
	}
	h.fits("help")
	if s := text(&jobsDlg{w: h.a.ws()}); !strings.Contains(s, "diffs show up here") {
		t.Errorf("jobs: %s", s)
	}
	for hint, n := range map[string]int{"↑↓ PgUp/PgDn: scroll": 1, "Esc / Ctrl+c: cancel": 1} {
		if s := stripANSI(th.hintChips(hint)); strings.Contains(s, ":") {
			t.Errorf("%q is not drawn as %d keys: %q", hint, n, s)
		}
	}
	// the descriptions line up, whatever the key is called
	col := -1
	for _, l := range strings.Split(stripANSI(help.View(th, 80, 24)), "\n") {
		for _, d := range []string{"find anything", "open a query tab"} {
			if i := strings.Index(l, d); i >= 0 {
				if c := width(l[:i]); col >= 0 && c != col {
					t.Errorf("%q starts at %d, the others at %d", d, c, col)
				} else {
					col = c
				}
			}
		}
	}
}

func TestClippedDialogSaysSo(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(60, 6)
	h.a.push(&confirmDlg{title: "Run these statements? " + strings.Repeat("They change data. ", 6), lines: []string{"delete from a;", "delete from b;", "delete from c;", "delete from d;"}, yes: "Run", danger: true})
	h.want("of 8 lines") // a question scrolls: nothing of it is taken out
	h.want("Cancel")
	h.fits("confirm")
	h = newHarness(t, nil)
	h.size(40, 10)
	h.press("n")
	h.want("lines do not fit")
	h.fits("form")
}

func TestBackupSaysTheMissingToolOnce(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	h := newHarness(t, nil)
	h.connect()
	h.a.ws().conn.Tools = map[string]string{"pg_dump": filepath.Join(os.TempDir(), "no-such-tool")}
	h.size(80, 24)
	h.pump(h.a.ws().backupAction(false))
	h.screen()
	s := h.screen() // drawing it does not change it
	if strings.Count(s, "not found") != 1 || !strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(s, "│", " ")), " "), "to set its path") {
		t.Errorf("backup:\n%s", s)
	}
}

// #146: nothing is wider or taller than a small terminal, and the keys of a dialog stay in view.
func TestSmallTerminals(t *testing.T) {
	for _, sz := range [][2]int{{44, 14}, {30, 10}, {20, 6}} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.size(sz[0], sz[1])
		at := fmt.Sprintf("%dx%d", sz[0], sz[1])
		h.fits(at)
		h.prefix("e") // the longest left part of the status line
		h.fits("editor " + at)
		for name, open := range map[string]func() tea.Cmd{
			"help": func() tea.Cmd { h.a.showHelp(); return nil }, "settings": h.a.settingsDialog,
			"backup": func() tea.Cmd { return h.a.ws().backupAction(false) }} {
			h.pump(open())
			h.fits(name + " " + at)
			dlg := h.a.overlays[len(h.a.overlays)-1].View(h.a.th, sz[0], sz[1])
			ls := strings.Split(stripANSI(dlg), "\n")
			if s := h.screen(); !strings.Contains(s, ls[len(ls)-1]) || !strings.Contains(s, ls[len(ls)-3]) { // its last edge and its keys
				t.Errorf("%s %s:\n%s", name, at, s)
			}
			h.a.overlays = nil
		}
	}
}

// An error or a message taller than the results says so, and Enter shows all of it; it breaks between words.
func TestTallResultTextIsReadable(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.size(80, 24)
	h.prefix("e")
	h.typeText("select 1")
	h.prefix("enter")
	rv := h.queryTab().curResult()
	rv.isErr, rv.hasRows, rv.grid = true, false, nil
	rv.msg = "update or delete on table customers violates a foreign key constraint of orders (SQLSTATE 23503)\nDETAIL: still referenced" + strings.Repeat("\nWHERE: line", 8) + "\nHINT: remove the orders first"
	h.want("violates")
	h.want("more lines")
	h.wantNot("remove the orders")
	h.queryTab().focusResults = true
	h.press("enter")
	h.want("HINT: remove the orders first")
	h.press("esc")
	rv.msg = "short"
	h.wantNot("more lines")
}

// On the first run Enter does what the key line says: there is no connection to open, so it makes one.
func TestFirstRunEnter(t *testing.T) {
	h := newHarness(t, nil)
	h.want("connect")
	h.a.d.Conns = nil
	h.want("No connections yet")
	h.wantNot("connect   n")
	h.press("enter")
	if len(h.a.overlays) == 0 {
		t.Fatalf("no form:\n%s", h.screen())
	}
}

func TestGridCellsOfLongAndReorderedText(t *testing.T) {
	if got := gridCellText("x\u202egnp.exe", 40); got != "x<U+202E>gnp.exe" {
		t.Errorf("drawn as %q", got)
	}
	if got := gridCellText("שלום 👩‍👩‍👧", 40); got != "שלום 👩‍👩‍👧" { // text that needs no mark keeps its form
		t.Errorf("drawn as %q", got)
	}
	long := strings.Repeat("é", 1<<20)
	if got := gridCellText(long, 40); len(got) > maxCellBytes || !strings.HasPrefix(long, got) || fit(got, 40) != strings.Repeat("é", 39)+"…" {
		t.Errorf("a long value is drawn with %d bytes", len(got))
	}
	if got := gridCellText(bytes.Repeat([]byte{0xab}, 1<<20), 40); len(got) > maxCellBytes+2 || !strings.HasPrefix(got, `\xabab`) {
		t.Errorf("a long binary value is drawn with %d bytes", len(got))
	}
}

func TestDriverTabsStayOutOfErrorPanes(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.failRows = errors.New("failed to connect:\n\t127.0.0.1:1: refused")
	h.connect()
	h.openCustomers()
	h.prefix("f")
	h.typeText("Ann")
	h.press("enter")
	h.want("Could not load customers")
	if strings.Contains(h.screen(), "\t") {
		t.Errorf("a tab reached the terminal:\n%q", h.screen())
	}
	h.want("127.0.0.1:1: refused")
}

func TestReadOnlyTableSaysWhy(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	tab.hidden = map[string]bool{"id": true}
	h.pump(tab.load())
	h.run("set_value")
	if !strings.Contains(h.a.toast, "the key column id is hidden: show it (C-d ") {
		t.Errorf("toast %q", h.a.toast)
	}
}
