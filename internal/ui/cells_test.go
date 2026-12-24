package ui

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// chars are characters of every kind, one string each: Latin, wide, accents made of two code points, a family joined
// from three, a flag, a skin tone, a keycap, Arabic with a vowel mark, Thai, Hangul from parts.
var chars = []string{"a", "é", "日", "本", "e\u0301", "👨\u200d👩\u200d👧", "🇩🇪", "👍🏽", "1\ufe0f\u20e3", "ب\u064e", "ש", "ก\u0e33", "\u1112\u1161\u11ab", " ", "'", ";"}

func TestCharactersAreFoundFromBothEnds(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for range 2000 {
		var r []rune
		at := []int{0}
		n := rnd.Intn(12)
		cells := 0
		for i, last := 0, ""; i < n; i++ {
			c := chars[rnd.Intn(len(chars))]
			if c == last && c == "🇩🇪" { // flags pair up from the left: as written
				continue
			}
			last = c
			r = append(r, []rune(c)...)
			at = append(at, len(r))
			cells += width(c)
		}
		if got := cellsOf(r); got != cells || got != width(string(r)) {
			t.Fatalf("%q takes %d cells, counted %d", string(r), cells, got)
		}
		for k := 1; k < len(at); k++ {
			if got := prevChar(r, at[k], 1); got != at[k-1] {
				t.Fatalf("%q: before %d comes %d, not %d", string(r), at[k], at[k-1], got)
			}
			if got := nextChar(r, at[k-1], 1); got != at[k] {
				t.Fatalf("%q: after %d comes %d, not %d", string(r), at[k-1], at[k], got)
			}
			for i := at[k-1]; i < at[k]; i++ {
				if got := snap(r, i); got != at[k-1] {
					t.Fatalf("%q: %d is in the character at %d, not %d", string(r), i, at[k-1], got)
				}
			}
		}
	}
	if got := snap([]rune("ab"), 9); got != 2 {
		t.Errorf("an index past the end: %d", got)
	}
	long := []rune("e" + strings.Repeat("\u0301", 500)) // accents without end: every function comes to one
	for i := len(long); i > 0; i = prevChar(long, i, 1) {
	}
	rows(long, 5)
}

// marked is the text that is drawn in reverse video or in the cursor's colours, and the cell it starts at.
func marked(line, open string) (string, int) {
	i := strings.Index(line, open)
	if i < 0 {
		return "", -1
	}
	rest := line[i+len(open):]
	return rest[:strings.Index(rest, "\x1b[")], width(line[:i])
}

func cursorOpen(th Theme) string {
	s := th.SelCell.Render("X")
	return s[:strings.Index(s, "X")]
}

// The cursor of the editor stays in view and lies on one whole character, and a click on it comes back to it.
func TestEditorCursorOnWideText(t *testing.T) {
	th := NewTheme(configTheme())
	open := cursorOpen(th)
	line := strings.Repeat("日本語👨\u200d👩\u200d👧e\u0301ب\u064e x", 9)
	for _, wrap := range []bool{false, true} {
		e := NewEditor("postgres", EditorOpts{Wrap: wrap})
		e.SetText("select 1\n" + line + "\nselect 2")
		e.W, e.H = 30, 12
		e.move(1, 0, false)
		r := e.runes(1)
		for {
			out := strings.Split(e.View(th, true), "\n")
			y, found := -1, ""
			var x int
			for i, l := range out {
				if width(l) != e.W {
					t.Fatalf("wrap %v, cursor at %d: line %d is %d cells wide", wrap, e.cur.col, i, width(l))
				}
				if s, at := marked(l, open); at >= 0 {
					y, x, found = i, at, s
				}
			}
			want := " "
			if e.cur.col < len(r) {
				want = string(r[e.cur.col:nextChar(r, e.cur.col, 1)])
			}
			if found != want {
				t.Fatalf("wrap %v, cursor at %d: it lies on %q, not %q\n%s", wrap, e.cur.col, found, want, ansi.Strip(strings.Join(out, "\n")))
			}
			was := e.cur
			e.ClickAt(x, y)
			if e.cur != was {
				t.Fatalf("wrap %v: a click on the cursor at %v moved it to %v", wrap, was, e.cur)
			}
			if e.cur.col >= len(r) {
				break
			}
			before := e.cur.col
			e.Handle(press1("right"))
			if e.cur.col <= before {
				t.Fatal("the cursor does not move on")
			}
		}
		for e.cur.col > 0 { // and back
			e.Handle(press1("left"))
			if s := snap(r, e.cur.col); s != e.cur.col {
				t.Fatalf("the cursor stands inside the character at %d", s)
			}
			if !strings.Contains(e.View(th, true), open) {
				t.Fatalf("wrap %v: no cursor on screen at %d", wrap, e.cur.col)
			}
		}
	}
}

// press1 is keyMsg with the keys an editor has besides.
func press1(s string) tea.KeyPressMsg {
	codes := map[string]rune{"left": tea.KeyLeft, "right": tea.KeyRight, "up": tea.KeyUp, "down": tea.KeyDown, "home": tea.KeyHome, "end": tea.KeyEnd,
		"pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown, "backspace": tea.KeyBackspace, "delete": tea.KeyDelete, "enter": tea.KeyEnter, "tab": tea.KeyTab, "esc": tea.KeyEsc}
	mod, k, ok := strings.Cut(s, "+")
	if !ok {
		mod, k = "", s
	}
	if c := codes[k]; c != 0 {
		return tea.KeyPressMsg{Code: c, Mod: map[string]tea.KeyMod{"shift": tea.ModShift, "alt": tea.ModAlt}[mod]}
	}
	return keyMsg(s)
}

func TestEditorEditsWholeCharacters(t *testing.T) {
	for _, c := range chars {
		if c == "'" { // its pair goes with it
			continue
		}
		e := NewEditor("postgres", EditorOpts{})
		e.SetText("a" + c + "b")
		e.cur.col = 1 + runeLen(c)
		e.Handle(press1("backspace"))
		if e.Text() != "ab" || e.cur.col != 1 {
			t.Errorf("backspace after %q leaves %q, cursor %d", c, e.Text(), e.cur.col)
		}
		e.SetText("a" + c + "b")
		e.cur.col = 1
		e.Handle(press1("delete"))
		if e.Text() != "ab" {
			t.Errorf("delete before %q leaves %q", c, e.Text())
		}
		e.extra("vim_mode")
		e.SetText("a" + c + "b")
		for _, k := range []string{"l", "x"} {
			e.Handle(press1(k))
		}
		if e.Text() != "ab" {
			t.Errorf("vim x on %q leaves %q", c, e.Text())
		}
		e.SetText("a" + c + "b")
		for _, k := range []string{"$", "h", "v", "y"} {
			e.Handle(press1(k))
		}
		if e.vim.reg != c {
			t.Errorf("vim v y on %q copies %q", c, e.vim.reg)
		}
		l := newLine("a" + c + "b")
		l.Handle(press1("left"))
		l.Handle(press1("left"))
		if l.pos != 1 {
			t.Errorf("field: two steps back over %q end at %d", c, l.pos)
		}
		l.Handle(press1("delete"))
		if l.Value() != "ab" {
			t.Errorf("field: delete before %q leaves %q", c, l.Value())
		}
		l.insert(c)
		l.Handle(press1("backspace"))
		if l.Value() != "ab" {
			t.Errorf("field: backspace after %q leaves %q", c, l.Value())
		}
	}
}

// Up and down keep the cell, not the count of characters.
func TestEditorKeepsTheCellBetweenLines(t *testing.T) {
	e := NewEditor("postgres", EditorOpts{})
	e.SetText("日本語日本語\nabcdefghijkl\nab")
	e.W, e.H = 60, 5
	e.move(0, 3, false)
	e.Handle(press1("down"))
	if e.cur != (pos{1, 6}) {
		t.Errorf("below the fourth wide character: %v", e.cur)
	}
	e.Handle(press1("up"))
	if e.cur != (pos{0, 3}) {
		t.Errorf("and back: %v", e.cur)
	}
}

func TestFieldShowsCursorOnWideText(t *testing.T) {
	th := NewTheme(configTheme())
	open := cursorOpen(th)
	l := newLine(strings.Repeat("日👨\u200d👩\u200d👧e\u0301 x🇩🇪", 5))
	for w := 4; w < 30; w += 5 {
		for l.pos = len(l.r); ; l.pos = prevChar(l.r, l.pos, 1) {
			v := l.View(w, th, true)
			if width(v) != w {
				t.Fatalf("%d cells wide, not %d: %q", width(v), w, ansi.Strip(v))
			}
			want := " "
			if l.pos < len(l.r) {
				want = string(l.r[l.pos:nextChar(l.r, l.pos, 1)])
			}
			if s, _ := marked(v, open); s != want {
				t.Fatalf("w %d, pos %d: the cursor lies on %q, not %q", w, l.pos, s, want)
			}
			if l.pos == 0 {
				break
			}
		}
	}
}

// What would act on the terminal, or hide and turn the text around it, is one mark each; the text itself keeps it.
func TestEditorShowsHiddenCharacters(t *testing.T) {
	e := NewEditor("postgres", EditorOpts{})
	e.W, e.H = 60, 3
	const text = "a\x1b[31mb\u200bc\u202ed\u009be\x00f"
	e.Insert(text)
	if e.Text() != text {
		t.Errorf("the text changed: %q", e.Text())
	}
	if got := ansi.Strip(e.View(NewTheme(configTheme()), false)); !strings.Contains(got, "a␛[31mb·c·d·e␀f") {
		t.Errorf("drawn as %q", got)
	}
}

func TestCompletionStandsUnderWideText(t *testing.T) {
	e := NewEditor("postgres", EditorOpts{Autocomplete: true})
	e.Complete = func(string) []Candidate {
		return []Candidate{{Text: "customers", Kind: "table"}, {Text: "custom", Kind: "table"}}
	}
	e.W, e.H = 60, 8
	e.SetText("")
	e.Insert("select '日本語日本語' from cu")
	e.Handle(press1("s"))
	ls := strings.Split(ansi.Strip(e.View(NewTheme(configTheme()), true)), "\n")
	at := func(l, s string) int { return width(l[:strings.Index(l, s)]) }
	if a, b := at(ls[0], "cus"), at(ls[1], "customers"); a != b {
		t.Errorf("the word is at cell %d, its completion at %d:\n%s", a, b, strings.Join(ls, "\n"))
	}
}

// Names and values of every script keep the columns in line, and a click finds the cell it is on.
func TestGridColumnsOfWideText(t *testing.T) {
	g := &Grid{W: 78, H: 8}
	cols := []gridCol{{Name: "日本語の名前"}, {Name: "e\u0301e\u0301e\u0301"}, {Name: "שלום"}, {Name: "👨\u200d👩\u200d👧"}, {Name: "last"}}
	g.SetData(cols, [][]any{{"値", "e\u0301", "عَرَبِي", "👍🏽", "x"}, {strings.Repeat("長", 30), "a", "b", "c", "y"}})
	if w := g.Cols[0].Width; w != 40 {
		t.Errorf("width of the first column %d", w)
	}
	if w := g.Cols[1].Width; w != 5 {
		t.Errorf("three accented letters make a column of %d cells", w)
	}
	bars := ""
	for i, l := range strings.Split(ansi.Strip(g.View(NewTheme(configTheme()), true)), "\n")[:3] {
		var at []string
		for j := range l {
			if strings.HasPrefix(l[j:], "│") {
				at = append(at, fmt.Sprint(width(l[:j])))
			}
		}
		if got := strings.Join(at, " "); i == 0 {
			bars = got
		} else if got != bars {
			t.Errorf("line %d has its bars at %s, the header at %s", i, got, bars)
		}
	}
	x := g.gutterW()
	for ci, c := range g.Cols {
		x++
		for d := 0; d < c.Width && x+d < g.W; d++ {
			if _, col, ok := g.CellAt(x+d, 1); !ok || col != ci {
				t.Fatalf("cell %d belongs to column %d, not %d", x+d, ci, col)
			}
		}
		x += c.Width
	}
	g.GoRow(0, false)
	g.GoCol(2, false)
	if got := g.CopyCells(FmtPlain, "t"); strings.TrimSpace(got) != "عَرَبِي" {
		t.Errorf("copied %q", got)
	}
}

// Random edits with every kind of character: nothing panics, the text stays valid, the cursor stays on a character.
func TestEditorSurvivesAnyText(t *testing.T) {
	th := NewTheme(configTheme())
	rnd := rand.New(rand.NewSource(2))
	keys := []string{"left", "right", "up", "down", "home", "end", "backspace", "delete", "enter", "shift+left", "shift+right", "shift+down", "alt+left", "alt+right", "ctrl+w", "ctrl+z", "ctrl+y", "tab", "shift+tab", "pgup", "pgdown"}
	vim := []string{"h", "l", "j", "k", "w", "b", "e", "x", "d", "y", "p", "v", "V", "$", "0", "G", "i", "a", "o", "u", "esc", "D"}
	for run := range 60 {
		e := NewEditor("postgres", EditorOpts{Wrap: run%2 == 0, CloseBraces: run%3 == 0, Highlight: true})
		if run%4 == 1 {
			e.extra("vim_mode")
		}
		for step := range 250 {
			switch rnd.Intn(4) {
			case 0:
				e.Handle(tea.PasteMsg{Content: chars[rnd.Intn(len(chars))] + []string{"", "\r\n", "\n", "\t"}[rnd.Intn(4)] + chars[rnd.Intn(len(chars))]})
			case 1:
				if e.vim.on {
					e.Handle(press1(vim[rnd.Intn(len(vim))]))
					break
				}
				e.Handle(tea.KeyPressMsg{Text: chars[rnd.Intn(len(chars))], Code: tea.KeyExtended})
			case 2:
				e.ClickAt(rnd.Intn(50), rnd.Intn(8))
			default:
				e.Handle(press1(keys[rnd.Intn(len(keys))]))
			}
			e.W, e.H = 8+rnd.Intn(40), 1+rnd.Intn(8)
			for i, l := range strings.Split(e.View(th, true), "\n") {
				if width(l) != e.W {
					t.Fatalf("run %d step %d: line %d is %d cells wide, not %d: %q", run, step, i, width(l), e.W, ansi.Strip(l))
				}
			}
			if !utf8.ValidString(e.Text()) || e.cur.row >= len(e.lines) || e.cur.col > runeLen(e.lines[e.cur.row]) {
				t.Fatalf("run %d step %d: cursor %v in %q", run, step, e.cur, e.Text())
			}
		}
	}
}

// #553: a value that the right edge of the grid cuts ends in …, whatever its type: 100000 must not read as 10.
func TestCutValuesSaySo(t *testing.T) {
	g := &Grid{Editable: true, H: 4}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "city"}, {Name: "amount"}, {Name: "ok"}, {Name: "day"}, {Name: "none"}, {Name: "last"}},
		[][]any{{int64(1), "Amsterdam", int64(100000), true, "2024-12-31", nil, 1234.5}, {int64(2), "Ürümqi 日本", int64(-2000000), false, "2024-11-30", nil, int64(7)}})
	for left := range g.Cols {
		for g.W = 8; g.W < 90; g.W++ {
			g.left = left
			lines := strings.Split(ansi.Strip(g.View(Theme{}, false)), "\n")
			for i, line := range lines[:3] {
				if width(line) != g.W {
					t.Fatalf("width %d: a line of %d cells: %q", g.W, width(line), line)
				}
				for k, cell := range strings.Split(line, "│")[1:] {
					c, got := left+k, strings.TrimSpace(cell)
					want := g.Cols[c].Name
					if i > 0 {
						want = cellDisplay(g.Rows[i-1].Cur[c], 99)
					} else {
						got = strings.TrimPrefix(got, "⚷")
					}
					if cell != "" && got != want && (!strings.HasSuffix(got, "…") || !strings.HasPrefix(want, strings.TrimSuffix(got, "…"))) {
						if i == 0 && g.Cols[c].PK && cell == "⚷" {
							continue
						}
						t.Errorf("width %d, from column %d: %q is shown for %q", g.W, left+1, got, want)
					}
				}
			}
		}
	}
	g.W, g.left = 26, 0 // the gutter, id, city, and what is left of amount
	if got := strings.Split(ansi.Strip(g.View(Theme{}, false)), "\n")[1]; !strings.HasSuffix(got, "│10…") {
		t.Errorf("%q", got)
	}
	g.GoCol(2, false) // the cursor brings the column into view as a whole
	if got := g.View(Theme{}, false); !strings.Contains(got, "100000") {
		t.Errorf("%q", got)
	}
}
