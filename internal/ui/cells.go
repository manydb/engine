// cells.go: Characters as the terminal shows them. A character can be several code points (e + accent, an emoji with
// a skin tone, a flag) and take no, one or two cells. The cursor, a cut and a click go by characters and cells.

package ui

import (
	"fmt"

	"github.com/charmbracelet/x/ansi"
)

// longestChar bounds how many code points one character is looked for in: a run of accents without end is cut there.
const longestChar = 32

// charEnd is where the character that starts at r[i] ends, and the cells it takes.
func charEnd(r []rune, i int) (end, cells int) {
	if r[i] < 0x300 && (i+1 >= len(r) || r[i+1] < 0x300) { // Latin text: one code point, one cell
		return i + 1, 1
	}
	s, w := ansi.FirstGraphemeCluster(string(r[i:min(len(r), i+longestChar)]), ansi.GraphemeWidth)
	return min(len(r), i+max(1, runeLen(s))), w
}

// charStart is the start of the character that r[i-1] belongs to (0 < i <= len(r)).
func charStart(r []rune, i int) int {
	from := max(0, i-1)
	for from > 0 && i-from < 2*longestChar && !(r[from] < 0x300 && r[from-1] < 0x300) {
		from--
	}
	for {
		end, _ := charEnd(r, from)
		if end >= i {
			return from
		}
		from = end
	}
}

// snap moves an index inside a character to the start of that character.
func snap(r []rune, i int) int {
	if i <= 0 || i >= len(r) || r[i] < 0x300 {
		return clamp(i, 0, len(r))
	}
	if st := charStart(r, i+1); st < i {
		return st
	}
	return i
}

// nextChar is the index n characters after i, prevChar the one n characters before it.
func nextChar(r []rune, i, n int) int {
	for ; n > 0 && i < len(r); n-- {
		i, _ = charEnd(r, i)
	}
	return i
}

func prevChar(r []rune, i, n int) int {
	for i = min(i, len(r)); n > 0 && i > 0; n-- {
		i = charStart(r, i)
	}
	return i
}

// cellsOf is how many cells r takes.
func cellsOf(r []rune) int {
	n := 0
	for i := 0; i < len(r); {
		end, w := charEnd(r, i)
		i, n = end, n+w
	}
	return n
}

// charAt is the index of the character drawn over cell x of r, len(r) past its end.
func charAt(r []rune, x int) int {
	for i, n := 0, 0; i < len(r); {
		end, w := charEnd(r, i)
		if n+w > x {
			return i
		}
		i, n = end, n+w
	}
	return len(r)
}

// fitEnd is where the characters from r[i] on stop to fit w cells; one always fits.
func fitEnd(r []rune, i, w int) int {
	end := i
	for n := 0; end < len(r); {
		e, cw := charEnd(r, end)
		if n += cw; n > w && end > i {
			break
		}
		end = e
	}
	return end
}

// rows cuts r into the screen rows of w cells that soft wrap shows it on.
func rows(r []rune, w int) [][2]int {
	out := [][2]int{}
	for i := 0; i < len(r); {
		end := fitEnd(r, i, w)
		out = append(out, [2]int{i, end})
		i = end
	}
	if len(out) == 0 {
		out = append(out, [2]int{0, 0})
	}
	return out
}

// plainRune is the one-cell mark for a code point that the terminal would act on, or that turns or hides the text
// around it; ok is false for every other one.
func plainRune(r rune) (rune, bool) {
	switch {
	case r == '\n' || r == '\r':
		return '⏎', true
	case isControl(r):
		if m := []rune(mark(r)); len(m) == 1 {
			return m[0], true
		}
		return '·', true
	case r == 0x61c, r == 0x200b, r == 0x200e, r == 0x200f, r >= 0x2028 && r <= 0x202e, r >= 0x2060 && r <= 0x2069, r == 0xfeff:
		return '·', true
	}
	return r, false
}

// drawn is r with plainRune applied, one code point for one, so every index stays what it is.
func drawn(r []rune) []rune {
	var out []rune
	for i, c := range r {
		if m, ok := plainRune(c); ok {
			if out == nil {
				out = append([]rune(nil), r...)
			}
			out[i] = m
		}
	}
	if out == nil {
		return r
	}
	return out
}

// text is line row as the editor draws it (tabs one cell wide), code point for code point.
func (e *Editor) text(row int) []rune {
	r := e.runes(row)
	for i, c := range r {
		if c == '\t' {
			r[i] = ' '
		}
	}
	return drawn(r)
}

// cursorX is the cell of the cursor in its line.
func (e *Editor) cursorX() int { return cellsOf(e.text(e.cur.row)[:e.cur.col]) }

// goal is the cell that Up, Down, PgUp and PgDn go for: the one the first of them started from, so that a short line on
// the way does not move the cursor sideways for good. It holds while the cursor and the text are what they left.
type goal struct {
	on  bool
	x   int
	at  pos
	rev uint64
}

// moveRow moves the cursor to another line, to the character under the goal cell.
func (e *Editor) moveRow(row int, extend bool) {
	g, was := e.goal, e.cur.row
	if !g.on || g.at != e.cur || g.rev != e.rev {
		g.x = e.cursorX()
	}
	e.move(row, e.cur.col, extend)
	if e.cur.row != was {
		e.cur.col = charAt(e.text(e.cur.row), g.x)
		e.scroll()
	}
	e.setGoal(g.x)
}

// setGoal keeps x as the cell the next move up or down goes for. goalUsed tells handleKey that this key is one of them.
func (e *Editor) setGoal(x int) { e.goal, e.goalUsed = goal{true, x, e.cur, e.rev}, true }

// scrollX moves the first shown character so that the cursor and a cell after it fit w cells.
func (e *Editor) scrollX(w int) {
	r := e.text(e.cur.row)
	at := prevChar(r, e.cur.col, 0)
	e.left = min(e.left, at)
	first := at
	for n := 0; first > e.left; {
		p := charStart(r, first)
		if n += cellsOf(r[p:first]); n > w-2 {
			break
		}
		first = p
	}
	e.left = first
}

// foldNote is what the line above n folded lines ends with.
func foldNote(n int) []rune {
	if n == 0 {
		return nil
	}
	return []rune(fmt.Sprintf(" … (%d lines)", n))
}

// wrapped is the screen rows of line r when lines are wrapped; folded is how many lines are folded under each line.
func (e *Editor) wrapped(r int, folded map[int]int) [][2]int {
	t, w := append(e.text(r), foldNote(folded[r])...), e.textW()
	out := rows(t, w)
	if last := out[len(out)-1]; r == e.cur.row && len(t) > 0 && e.cur.col == len(t) && cellsOf(t[last[0]:]) >= w {
		out = append(out, [2]int{len(t), len(t)}) // the cursor sits just past a full row: it needs a row of its own
	}
	return out
}

// rowInWrap is the screen row of its line that the cursor is on when lines are wrapped.
func (e *Editor) rowInWrap(folded map[int]int) int {
	rs := e.wrapped(e.cur.row, folded)
	for i, s := range rs {
		if e.cur.col < s[1] {
			return i
		}
	}
	return len(rs) - 1
}

// inText is p, or the nearest place in the text when an edit (an undo in visual mode) left it outside.
func (e *Editor) inText(p pos) pos {
	p.row = clamp(p.row, 0, len(e.lines)-1)
	p.col = snap(e.runes(p.row), p.col)
	return p
}
