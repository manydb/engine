package ui

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func wrapEditor(lines int) *Editor {
	e := NewEditor("postgres", EditorOpts{Wrap: true})
	e.W, e.H = 60, 12
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "insert into t values (%d, '%s');\n", i, strings.Repeat("text ", i%12)) // one or two rows each
	}
	e.SetText(b.String())
	return e
}

// A jump over many lines measures the lines of one screen: it allocates as much in 2,000 lines as in 500.
func TestWrappedJumpDoesNotMeasureEveryLine(t *testing.T) {
	jump := func(lines int) float64 {
		e := wrapEditor(lines)
		return testing.AllocsPerRun(1, func() {
			e.top = 0
			e.SelectAll()
		})
	}
	if few, many := jump(500), jump(2000); many > 2*few {
		t.Errorf("a jump to the end allocates %.0f times in 2,000 lines and %.0f times in 500, want about the same", many, few)
	}
}

// scroll finds the top that moving down one line at a time and adding up all lines to the cursor finds.
func TestWrappedScrollTop(t *testing.T) {
	want := func(e *Editor) int {
		hid, _ := e.foldInfo()
		for top := min(e.top, e.cur.row); ; top++ {
			n := e.rowInWrap()
			for r := top; r < e.cur.row; r++ {
				if !hid[r] {
					n += e.chunks(r)
				}
			}
			if n < e.H || top == e.cur.row {
				return top
			}
		}
	}
	rng := rand.New(rand.NewSource(1))
	for run := range 3000 {
		e := NewEditor("postgres", EditorOpts{Wrap: true})
		e.W, e.H = 10+rng.Intn(40), 1+rng.Intn(9)
		var b strings.Builder
		for range 1 + rng.Intn(12) {
			b.WriteString("select 1" + strings.Repeat(",\n"+strings.Repeat([]string{"a", "漢", "\t", "e\u0301"}[rng.Intn(4)], rng.Intn(60)), rng.Intn(4)) + ";\n")
		}
		e.SetText(b.String())
		if run%2 == 0 {
			e.SetFolded([]int{rng.Intn(6), rng.Intn(6), rng.Intn(6)})
		}
		for range 5 {
			e.top, e.cur.row = rng.Intn(len(e.lines)), rng.Intn(len(e.lines)) // hidden lines too: both can stand on one
			e.cur.col = rng.Intn(runeLen(e.lines[e.cur.row]) + 1)
			from, top := e.top, want(e)
			if e.scroll(); e.top != top {
				t.Fatalf("run %d: cursor %v, top %d, %dx%d: scroll moved the top to %d, want %d\n%q", run, e.cur, from, e.W, e.H, e.top, top, e.lines)
			}
		}
	}
}

// After every kind of edit and move, with the pane resized and wrap switched on the way, the frame shows the
// cursor's line where the cursor is.
func TestWrappedCursorStaysOnScreen(t *testing.T) {
	e := wrapEditor(400)
	th := Theme{}
	check := func(step string) {
		t.Helper()
		out := strings.Split(stripANSI(e.View(th, true)), "\n")
		if e.curY < 0 || e.curY >= len(out) {
			t.Fatalf("after %s: the cursor (%v, top %d) is not on screen", step, e.cur, e.top)
		}
		y := e.curY
		for y > 0 && strings.HasPrefix(out[y], "    ") { // up to the row with the line's number
			y--
		}
		if !strings.HasPrefix(strings.TrimSpace(out[y]), fmt.Sprint(e.cur.row+1)+" ") {
			t.Fatalf("after %s: row %d is %q, want line %d", step, y, out[y], e.cur.row+1)
		}
	}
	key := func(ks ...string) {
		t.Helper()
		for _, k := range ks {
			e.Handle(keyMsg(k))
			check(k)
		}
	}
	paste := strings.Repeat("select 'a line that needs two rows of the pane it is shown in', 1;\n", 500)
	e.Handle(tea.PasteMsg{Content: paste})
	check("paste")
	if e.cur.row != 500 {
		t.Fatalf("the cursor is on line %d after the paste, want 501", e.cur.row+1)
	}
	key("x", "enter", "ctrl+z", "ctrl+z", "ctrl+z", "ctrl+y", "ctrl+a", "up", "pgup", "pgdown", "backspace", "delete", "tab", "shift+tab")
	e.H = 5
	check("a smaller pane")
	e.W = 30
	check("a narrower pane")
	e.Opts.Wrap = false
	check("wrap off")
	key("pgup", "ctrl+a")
	e.Opts.Wrap, e.W, e.H = true, 60, 20
	check("wrap on")
	e.ReplaceAll("select", "select distinct")
	check("ReplaceAll")
	e.move(0, 0, false)
	check("a move to the start")
	e.Find("values (399")
	check("Find")
	e.ToggleFold()
	check("ToggleFold")
	e.Replace(paste)
	check("Replace")
	e.vim.on = true
	key("esc", "g", "g", "G", "d", "d", "p", "u", "V", "g", "g", "d", "u", "G", "o", "x", "esc", "k", ">", ">", "J")
}

// One iteration pastes a script and draws the frame.
func BenchmarkPasteLargeScript(b *testing.B) {
	for _, lines := range []int{1000, 4000, 16000} {
		b.Run(fmt.Sprintf("lines=%d", lines), func(b *testing.B) {
			h := largeEditor(b, 1)
			checkJoined = false
			defer func() { checkJoined = true }()
			script := strings.Repeat("insert into t values (1, 'some text here 1');\n", lines)
			for b.Loop() {
				h.queryTab().ed.SetText("")
				h.a.Update(tea.PasteMsg{Content: script})
				_ = h.a.render()
			}
		})
	}
}
