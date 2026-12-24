package ui

import (
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
)

// lineEdit is a single-line text field (dialogs, forms, cell editing, filter values, search boxes).
type lineEdit struct {
	r      []rune
	pos    int
	start  int  // the first character of the last View
	Secret bool // render as bullets (passwords)
	Lines  bool // a cell: pasted line breaks and tabs stay (drawn ⏎ and →), a field turns them into blanks
}

func newLine(s string) lineEdit { r := []rune(s); return lineEdit{r: r, pos: len(r)} }

func (l *lineEdit) Value() string { return string(l.r) }

func (l *lineEdit) Set(s string) { l.r = []rune(s); l.pos = len(l.r) }

func (l *lineEdit) insert(s string) {
	if l.Lines {
		s = strings.TrimSuffix(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s), "\n") // a copied line ends with one
	} else {
		s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	}
	in := []rune(s)
	l.r = append(l.r[:l.pos], append(in, l.r[l.pos:]...)...)
	l.pos += len(in)
}

// Handle applies an editing key and reports whether it was one. Enter/Esc/Tab are left to the caller.
func (l *lineEdit) Handle(msg tea.Msg) bool {
	switch m := msg.(type) {
	case tea.PasteMsg:
		l.insert(m.Content)
		return true
	case tea.KeyPressMsg:
		k := tea.Key(m)
		if k.Text != "" && k.Mod&(tea.ModCtrl|tea.ModAlt) == 0 {
			l.insert(k.Text)
			return true
		}
		switch m.Keystroke() {
		case "backspace", "ctrl+h":
			if l.pos > 0 {
				at := charStart(l.r, l.pos)
				l.r = append(l.r[:at], l.r[l.pos:]...)
				l.pos = at
			}
		case "delete", "ctrl+d":
			if l.pos < len(l.r) {
				l.r = append(l.r[:l.pos], l.r[nextChar(l.r, l.pos, 1):]...)
			}
		case "left", "ctrl+b":
			l.pos = prevChar(l.r, l.pos, 1)
		case "right", "ctrl+f":
			l.pos = nextChar(l.r, l.pos, 1)
		case "home", "ctrl+a":
			l.pos = 0
		case "end", "ctrl+e":
			l.pos = len(l.r)
		case "ctrl+u":
			l.r, l.pos = l.r[l.pos:], 0
		case "ctrl+k":
			l.r = l.r[:l.pos]
		case "ctrl+w", "alt+backspace":
			i := l.pos
			for i > 0 && unicode.IsSpace(l.r[i-1]) {
				i--
			}
			for i > 0 && !unicode.IsSpace(l.r[i-1]) {
				i--
			}
			l.r = append(l.r[:i], l.r[l.pos:]...)
			l.pos = i
		case "alt+left", "alt+b":
			for l.pos > 0 && unicode.IsSpace(l.r[l.pos-1]) {
				l.pos--
			}
			for l.pos > 0 && !unicode.IsSpace(l.r[l.pos-1]) {
				l.pos--
			}
		case "alt+right", "alt+f":
			for l.pos < len(l.r) && unicode.IsSpace(l.r[l.pos]) {
				l.pos++
			}
			for l.pos < len(l.r) && !unicode.IsSpace(l.r[l.pos]) {
				l.pos++
			}
		default:
			return false
		}
		return true
	}
	return false
}

// clickAt puts the cursor on the character drawn at column x of the last View, or at the end behind the text.
func (l *lineEdit) clickAt(x int) {
	shown := l.r
	if l.Secret {
		shown = []rune(strings.Repeat("•", len(l.r)))
	}
	shown = drawn(shown)
	at := min(l.start, len(shown))
	l.pos = at + charAt(shown[at:], max(0, x))
}

// View renders the text with a reverse-video cursor, scrolled to fit w cells.
func (l *lineEdit) View(w int, th Theme, focused bool) string {
	shown := l.r
	if l.Secret {
		shown = []rune(strings.Repeat("•", len(l.r)))
	}
	shown = drawn(shown)
	if w < 2 {
		return ""
	}
	// window by display cells: a character can be several code points and take two cells
	cur, end := " ", l.pos
	if l.pos < len(shown) {
		end = nextChar(shown, l.pos, 1)
		cur = string(shown[l.pos:end])
	}
	budget := w - 1 - width(cur)
	start, used := l.pos, 0
	for start > 0 {
		p := charStart(shown, start)
		if used += cellsOf(shown[p:start]); used > budget {
			break
		}
		start = p
	}
	l.start = start
	before := string(shown[start:l.pos])
	after := ""
	if rest := w - 1 - width(before) - width(cur); rest > 0 && end < len(shown) {
		if after = string(shown[end:fitEnd(shown, end, rest)]); width(after) > rest {
			after = "" // the next character alone is wider
		}
	}
	if !focused {
		return fit(before+cur+after, w)
	}
	// the focused field is drawn as a filled well so the input area is visible even when empty
	well := th.CurRow
	return well.Render(before) + th.SelCell.Render(cur) + well.Render(fit(after, w-width(before)-width(cur)))
}
