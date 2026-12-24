package ui

import (
	"errors"
	"manydb/internal/config"
	"manydb/internal/db"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func feed(o Overlay, msgs ...tea.Msg) (Overlay, []tea.Cmd) {
	var cmds []tea.Cmd
	for _, m := range msgs {
		var c tea.Cmd
		o, c = o.Update(m)
		cmds = append(cmds, c)
		if o == nil {
			break
		}
	}
	return o, cmds
}

func txt(s string) []tea.Msg {
	var out []tea.Msg
	for _, c := range s {
		out = append(out, tea.KeyPressMsg{Code: c, Text: string(c)})
	}
	return out
}

func TestConfirm(t *testing.T) {
	ran := 0
	mk := func() *confirmDlg {
		return &confirmDlg{title: "t", lines: []string{"DELETE FROM x"}, onYes: func() tea.Cmd { ran++; return nil }}
	}
	o, _ := feed(mk(), tea.KeyPressMsg{Code: 'y', Text: "y"})
	if o != nil || ran != 1 {
		t.Errorf("y: %v %d", o, ran)
	}
	o, _ = feed(mk(), tea.KeyPressMsg{Code: tea.KeyEscape})
	if o != nil || ran != 1 {
		t.Error("esc must not run")
	}
	o, _ = feed(mk(), tea.KeyPressMsg{Code: 'x', Text: "x"})
	if o == nil {
		t.Error("other keys keep the dialog open")
	}
}

func TestFormFlow(t *testing.T) {
	var got map[string]string
	f := newForm("New", []formField{
		{Key: "name", Label: "Name", Kind: fText},
		{Key: "pw", Label: "Password", Kind: fSecret},
		{Key: "ssl", Label: "SSL", Kind: fChoice, Value: "prefer", Options: []string{"prefer", "require", "disable"}},
		{Key: "on", Label: "On", Kind: fBool, Value: "false"},
		{Key: "adv", Label: "Adv", Kind: fText, Show: func(v map[string]string) bool { return v["on"] == "true" }},
	}, func(v map[string]string) tea.Cmd { got = v; return nil })
	f.validate = func(v map[string]string) error {
		if v["name"] == "" {
			return errors.New("name required")
		}
		return nil
	}
	var o Overlay = f
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyEnter})
	if o == nil || f.err != "name required" {
		t.Fatalf("validation: %v %q", o, f.err)
	}
	o, _ = feed(o, txt("acme")...)
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyTab})
	o, _ = feed(o, txt("s3cret")...)
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyTab}, tea.KeyPressMsg{Code: tea.KeyRight})
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyTab}, tea.KeyPressMsg{Code: ' ', Text: " "})
	if f.idx != 3 || f.fields[3].Value != "true" {
		t.Fatalf("bool toggle: idx %d %q", f.idx, f.fields[3].Value)
	}
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyTab}) // the dependent field is now visible
	if f.idx != 4 {
		t.Errorf("conditional field should be reachable, idx %d", f.idx)
	}
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyEnter})
	if o != nil || got["name"] != "acme" || got["pw"] != "s3cret" || got["ssl"] != "require" || got["on"] != "true" {
		t.Errorf("submit: %v %+v", o, got)
	}
	view := newForm("x", []formField{{Key: "p", Label: "P", Kind: fSecret, Value: "hunter2"}}, nil).View(NewTheme(configTheme()), 80, 24)
	if strings.Contains(view, "hunter2") {
		t.Error("secret leaked into the rendered form")
	}
}

func TestPicker(t *testing.T) {
	var picked string
	p := &pickerDlg{title: "x", filter: true, items: []pickItem{{Label: "customers"}, {Label: "orders"}, {Label: "order_items"}},
		onPick: func(it pickItem, ctrl bool) tea.Cmd { picked = it.Label; return nil }}
	var o Overlay = p
	o, _ = feed(o, txt("ord")...)
	if len(p.shown()) != 2 {
		t.Fatalf("filter: %+v", p.shown())
	}
	o, _ = feed(o, tea.KeyPressMsg{Code: tea.KeyEnter})
	if o != nil || picked != "orders" {
		t.Errorf("best match first: %q", picked)
	}
	dyn := &pickerDlg{title: "d", filter: true, onPick: func(pickItem, bool) tea.Cmd { return nil }}
	dyn.dynamic = func(q string) []pickItem { return []pickItem{{Label: "r:" + q}} }
	dyn.items = dyn.dynamic("")
	feed(dyn, txt("ab")...)
	if dyn.shown()[0].Label != "r:ab" {
		t.Errorf("dynamic: %+v", dyn.shown())
	}
	empty := &pickerDlg{title: "e", onPick: func(pickItem, bool) tea.Cmd { t.Error("nothing to pick"); return nil }}
	feed(empty, tea.KeyPressMsg{Code: tea.KeyEnter})
	_ = empty.View(NewTheme(configTheme()), 80, 24)
}

func TestTextViewAndComposite(t *testing.T) {
	ran := false
	tv := &textViewDlg{title: "Preview", lines: []string{strings.Repeat("x", 300)}, actions: []viewAction{{Key: "enter", Label: "Enter: commit", Do: func() tea.Cmd { ran = true; return nil }}}}
	if v := tv.View(NewTheme(configTheme()), 60, 20); width(strings.Split(v, "\n")[0]) > 60 {
		t.Errorf("view wider than max: %d", width(strings.Split(v, "\n")[0]))
	}
	o, _ := feed(tv, tea.KeyPressMsg{Code: tea.KeyEnter})
	if o != nil || !ran {
		t.Error("action")
	}
	base := strings.Repeat(strings.Repeat(".", 30)+"\n", 9) + strings.Repeat(".", 30)
	out := composite(base, "AB\nCD", 30, 10)
	lines := strings.Split(out, "\n")
	if len(lines) != 10 || width(lines[0]) != 30 || !strings.Contains(out, "AB") {
		t.Errorf("composite shape: %d lines", len(lines))
	}
	for _, l := range lines {
		if width(l) != 30 {
			t.Errorf("width %d: %q", width(l), l)
		}
	}
}

// The wrapped lines are kept between frames, but not past a change of the lines or the width.
func TestTextViewShowsReplacedLines(t *testing.T) {
	th := NewTheme(configTheme())
	tv := &textViewDlg{title: "Preview", lines: []string{"first one", strings.Repeat("wide ", 12)}}
	shows := func(w int, want string, not string) {
		t.Helper()
		if v := stripANSI(tv.View(th, w, 20)); !strings.Contains(v, want) || not != "" && strings.Contains(v, not) {
			t.Errorf("want %q and not %q in:\n%s", want, not, v)
		}
	}
	shows(90, strings.TrimSpace(strings.Repeat("wide ", 12)), "")
	tv.lines = []string{"other one", "short"} // the same number of lines
	shows(90, "other one", "first one")
	tv.lines = append(tv.lines, "third "+strings.Repeat("x", 40)+" end")
	shows(90, "third "+strings.Repeat("x", 40)+" end", "")
	shows(40, "end", strings.Repeat("x", 40)) // narrower: wrapped again
}

func TestChecklistRemembersTickOrder(t *testing.T) {
	c := &checklistDlg{items: []checkItem{{Label: "a"}, {Label: "b"}, {Label: "c"}}}
	c.sel = 2
	c.Update(keyMsg("space"))
	c.sel = 0
	c.Update(keyMsg("space"))
	if c.items[2].Seq >= c.items[0].Seq || c.items[2].Seq == 0 {
		t.Fatalf("tick order lost: %+v", c.items)
	}
}

func TestM13ChecklistUncheckAll(t *testing.T) {
	c := &checklistDlg{items: []checkItem{{Label: "a", Checked: true}, {Label: "b"}}}
	c.Update(keyMsg("A"))
	if c.items[0].Checked || c.items[1].Checked {
		t.Fatal("A unchecks all")
	}
	c.Update(keyMsg("a"))
	if !c.items[0].Checked || !c.items[1].Checked {
		t.Fatal("a checks all")
	}
}

func TestConfirmIgnoresKeysWhileArming(t *testing.T) {
	ran := 0
	d := &confirmDlg{armed: time.Now().Add(time.Hour), onYes: func() tea.Cmd { ran++; return nil }}
	if o, _ := feed(d, tea.KeyPressMsg{Code: 'y', Text: "y"}); o == nil || ran != 0 {
		t.Fatal("y inside the arming window must not approve")
	}
	d.armed = time.Now().Add(-time.Second)
	if o, _ := feed(d, tea.KeyPressMsg{Code: 'y', Text: "y"}); o != nil || ran != 1 {
		t.Fatal("y after the window approves")
	}
}

// T-P3-04: a validation error keeps the dialog open with what was typed.
func TestFlowDialogsKeepInputOnError(t *testing.T) {
	h := newHarness(t, nil)
	h.press("x") // export connections
	setField(t, h, "pass", "")
	setChoice(t, h, "pw", "true")
	h.press("enter")
	h.want("include passwords needs a passphrase")
	if _, ok := h.a.overlays[len(h.a.overlays)-1].(*formDlg); !ok {
		t.Fatal("the export form closed on the error")
	}
	h.press("esc")
	h.connect()
	h.openCustomers()
	h.prefix("L")
	h.press("ctrl+u")
	h.typeText("0")
	h.press("enter")
	h.want("limit must be 1 or more")
	if f, ok := h.a.overlays[len(h.a.overlays)-1].(*formDlg); !ok || f.values()["limit"] != "0" {
		t.Fatal("the page settings form closed on the error")
	}
	h.press("esc")
	h.pump(h.a.ws().importWizard(db.ObjRef{Name: "customers", Kind: db.KindTable}, false))
	setField(t, h, "path", "/nonexistent/x.csv")
	setField(t, h, "nullas", "NA")
	h.press("enter")
	h.want("cannot read that file")
	h.press("esc")
	h.pump(h.a.ws().importWizard(db.ObjRef{Name: "customers", Kind: db.KindTable}, false))
	if v := h.a.overlays[len(h.a.overlays)-1].(*formDlg).values(); v["path"] != "/nonexistent/x.csv" || v["nullas"] != "NA" {
		t.Fatalf("the import dialog forgot its answers: %v", v)
	}
	if savedQueryName(map[string]string{"name": "reports/ "}) == nil || savedQueryName(map[string]string{"name": "q"}) != nil {
		t.Fatal("savedQueryName")
	}
}

// An empty text field shows its hint as a placeholder, an empty choice reads "not set", and a hint
// line too long for the bottom edge wraps inside the box instead of ending in "…".
func TestFormPlaceholdersAndWrappedHints(t *testing.T) {
	h := newHarness(t, nil)
	f := newForm("New thing", []formField{
		{Key: "name", Label: "Name", Kind: fText, Hint: "required: how it shows"},
		{Key: "tag", Label: "Tag", Kind: fChoice, Options: []string{"", "production"}},
		{Key: "db", Label: "Database", Kind: fText, Value: "shop", Hint: "empty: the default"},
	}, nil)
	f.hotHint = "Ctrl+t: test the connection   Ctrl+o: password cmd preset   Ctrl+g: something else entirely"
	v := stripANSI(f.View(h.a.th, 70, 40))
	for _, want := range []string{"required: how it shows", "‹ not set ›", "C-t  test the connection", "C-o  password cmd preset", "something else entirely"} {
		if !strings.Contains(v, want) {
			t.Errorf("form lacks %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "empty: the default") {
		t.Error("a field with a value still shows its placeholder")
	}
	if strings.Contains(v, "…") {
		t.Errorf("the hint line was cut:\n%s", v)
	}
}

// The screen under the top dialog is recoloured in one muted colour: same text, no other styling.
func TestBackdropMutesTheScreen(t *testing.T) {
	h := newHarness(t, nil)
	th := h.a.th
	in := th.Accent.Render("bright") + " " + th.Err.Render("red")
	out := th.backdrop(in)
	if stripANSI(out) != "bright red" {
		t.Fatalf("backdrop changed the text: %q", stripANSI(out))
	}
	if strings.Count(out, "\x1b[38;") != 1 {
		t.Errorf("backdrop keeps more than one colour: %q", out)
	}
	h.connect()
	h.prefix("?")
	if !strings.Contains(h.screen(), "Key bindings") {
		t.Fatal("help did not open")
	}
}

// The detail of a picker's row is cut before its name: accounts with many privileges all read "repor…20.0.%".
func TestPickerCutsTheDetailBeforeTheName(t *testing.T) {
	const privs = "SELECT INSERT UPDATE DELETE CREATE DROP INDEX ALTER SHUTDOWN SUPER PROCESS · 0 grant(s)"
	row := func(maxW int, it pickItem, mark string) string {
		t.Helper()
		v := ansi.Strip((&pickerDlg{title: "Users", filter: true, items: []pickItem{it}}).View(NewTheme(config.Theme{}), maxW, 30))
		for _, l := range strings.Split(v, "\n") {
			if strings.Contains(l, mark) {
				return l
			}
		}
		t.Fatalf("no row with %q in\n%s", mark, v)
		return ""
	}
	if l := row(120, pickItem{Label: "reporting_service@10.20.0.%", Detail: privs}, "reporting_service@10.20.0.%"); !strings.Contains(l, "SELECT INSERT UPDATE") || !strings.Contains(l, "…") {
		t.Errorf("the privileges get the rest: %q", l)
	}
	long := strings.Repeat("a_long_name_", 5) // 60 cells: whole, the detail short
	if l := row(120, pickItem{Label: long, Detail: privs}, long); !strings.Contains(l, "SELECT") {
		t.Errorf("%q", l)
	}
	sql := "select " + strings.Repeat("customer_id, ", 10)
	if l := row(120, pickItem{Label: sql, Detail: "shop · 3 minutes ago"}, "select customer_id"); !strings.Contains(l, "shop · 3 minutes ago") {
		t.Errorf("a text leaves room for the detail: %q", l)
	}
	menu := ansi.Strip((&pickerDlg{title: "Shared folders", items: []pickItem{{Label: "team", Detail: "1 published file to push · branch main"}}}).View(NewTheme(config.Theme{}), 120, 30))
	if !strings.Contains(menu, "to push · branch main") {
		t.Errorf("a menu is as wide as its rows:\n%s", menu)
	}
	for _, w := range []int{30, 44, 60} { // never wider than the box
		for _, l := range strings.Split((&pickerDlg{title: "U", filter: true, items: []pickItem{{Label: long, Detail: privs}, {Label: sql, Detail: privs}, {Label: "x", Detail: privs}}}).View(NewTheme(config.Theme{}), w, 30), "\n") {
			if width(l) > w {
				t.Errorf("%d cells in %d: %q", width(l), w, ansi.Strip(l))
			}
		}
	}
}

// A read-only line of a form is a note in the dim style, also when it starts with a word that SQL knows: a help text, a table called "index", a row of a file.
func TestFormNotesAreNotSQL(t *testing.T) {
	th := NewTheme(config.Theme{})
	for _, note := range []string{"or the path of a SQLite or DuckDB file", "index, orders", "as | 1"} {
		f := newForm("t", []formField{{Key: "a", Label: "A", Kind: fText}, {Kind: fLabel, Value: note}}, nil)
		if out := f.View(th, 90, 30); !strings.Contains(out, th.Dim.Render(note)) {
			t.Errorf("%q is not a plain note:\n%q", note, out)
		}
	}
}
