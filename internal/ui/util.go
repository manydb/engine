package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"manydb/internal/config"
	"manydb/internal/db"
)

// fit truncates s to w display cells with an ellipsis, or right-pads it.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	n := ansi.StringWidth(s)
	if n > w {
		s = ansi.Truncate(s, w, "…")
		n = ansi.StringWidth(s) // one cell short when the cut fell inside a wide character
	}
	return s + strings.Repeat(" ", max(0, w-n))
}

// cutMiddle shortens s to w cells by leaving out some of its middle: long names of
// one schema often start alike, and the end tells them apart.
func cutMiddle(s string, w int) string {
	n := width(s)
	if n <= w || w < 3 {
		return ansi.Truncate(s, max(0, w), "…")
	}
	end := (w - 1) * 3 / 5
	right := ansi.TruncateLeft(s, n-end, "")
	if width(right) > end { // it kept the whole of a wide character that the cut falls into
		right = ansi.TruncateLeft(s, n-end+1, "")
	}
	return ansi.Truncate(s, w-1-end, "") + "…" + right
}

// cutLabel is for lists: a name is cut in its middle, a text (it has spaces) at its end.
func cutLabel(s string, w int) string {
	if strings.Contains(s, " ") {
		return ansi.Truncate(s, w, "…")
	}
	return cutMiddle(s, w)
}

// splice draws over on top of line, w cells wide from cell x on. A wide character cut at either edge leaves a blank,
// so over and what follows it stay in their columns.
func splice(line, over string, x, w int) string {
	left, right, n := ansi.Truncate(line, x, ""), ansi.TruncateLeft(line, x+w, ""), width(line)
	right = strings.Repeat(" ", max(0, n-x-w-width(right))) + right
	if rw := max(0, n-x-w); width(right) > rw { // TruncateLeft kept the whole of a character that over covers half of
		right = " " + ansi.TruncateLeft(line, x+w+1, "")
	}
	return left + strings.Repeat(" ", max(0, x-width(left))) + over + right
}

func padLeft(s string, w int) string {
	if n := ansi.StringWidth(s); n < w {
		return strings.Repeat(" ", w-n) + s
	}
	return s
}

func width(s string) int { return ansi.StringWidth(s) }

func clamp(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	return max(lo, min(v, hi))
}

// oneLine makes a value safe for a single grid cell.
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(marks(strings.ReplaceAll(s, "\r", "\n")), "\n", "⏎")
}

// errText is an error for a pane: a driver indents its lines with tabs, which the terminal would act on.
func errText(err error) string { return marks(strings.ReplaceAll(err.Error(), "\n\t", "\n  ")) }

func isControl(r rune) bool { return r < 0x20 || r >= 0x7f && r < 0xa0 }

// mark is the picture of a control character: → for a tab, ␛ for an escape, ␡, and <U+009B> for the C1 ones, which have none.
func mark(r rune) string {
	switch {
	case r == '\t':
		return "→"
	case r < 0x20:
		return string(0x2400 + r)
	case r == 0x7f:
		return "␡"
	}
	return fmt.Sprintf("<U+%04X>", r)
}

// marks draws the control characters of s, which the terminal would act on, as their marks. Line breaks stay.
func marks(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool { return r != '\n' && isControl(r) }) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s { // an invalid byte becomes U+FFFD here
		if r != '\n' && isControl(r) {
			b.WriteString(mark(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// visible is marks for text a person approves: the characters that reorder or hide text show too, as <U+202E>, so the
// text shown is the text the string holds.
func visible(s string) string {
	var b strings.Builder
	for _, r := range marks(strings.ReplaceAll(s, "\r\n", "\n")) {
		switch {
		case r == 0x61c, r == 0x200b, r == 0x200e, r == 0x200f, r >= 0x2028 && r <= 0x202e, r >= 0x2060 && r <= 0x2069, r == 0xfeff:
			fmt.Fprintf(&b, "<U+%04X>", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// savedQueryName checks the "Add to saved queries" form before it closes (store.Queries.Save would refuse it).
func savedQueryName(v map[string]string) error {
	name := v["name"]
	if i := strings.LastIndex(name, "/"); i >= 0 { // "folder/name": the part after the last slash is the name
		name = name[i+1:]
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("a saved query needs a name")
	}
	return nil
}

// sqlLines splits a statement for a preview: line breaks stay, a tab shows as → like in the grid.
func sqlLines(s string) []string { return strings.Split(visible(s), "\n") }

// cellText is how a value is shown in the grid.
func cellText(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := db.Unicode(v).(type) {
	case string:
		return oneLine(x)
	default:
		if x == db.Null {
			return "NULL"
		}
		if x == db.Default {
			return "DEFAULT"
		}
		if x == db.Empty {
			return ""
		}
		if e, ok := x.(db.Expr); ok {
			return string(e)
		}
		return oneLine(db.FormatValue(x))
	}
}

func isSpecial(v any) bool {
	if v == nil || v == db.Null || v == db.Default || v == db.Empty {
		return true
	}
	_, isExpr := v.(db.Expr)
	return isExpr
}

// fuzzy scores pattern against s (case-insensitive subsequence). Higher is better. Empty pattern matches all.
func fuzzy(pattern, s string) (int, bool) {
	if pattern == "" {
		return 0, true
	}
	p, t := []rune(strings.ToLower(pattern)), []rune(strings.ToLower(s))
	score, pi, last := 0, 0, -2
	for ti := 0; ti < len(t) && pi < len(p); ti++ {
		if t[ti] != p[pi] {
			continue
		}
		score += 1
		if ti == last+1 {
			score += 3 // consecutive
		}
		if ti == 0 || t[ti-1] == '_' || t[ti-1] == '.' || t[ti-1] == ' ' || t[ti-1] == ':' {
			score += 2 // word start
		}
		last = ti
		pi++
	}
	if pi < len(p) {
		return 0, false
	}
	return score - len(t)/8, true
}

// matchName implements the sidebar/Open Anything matching: fuzzy or substring, with ^ and $ anchors.
func matchName(pattern, name string, fuzzyMode bool) (int, bool) {
	if strings.HasPrefix(pattern, "^") || strings.HasSuffix(pattern, "$") {
		l := strings.ToLower(name)
		pp := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(pattern, "^"), "$"))
		switch {
		case strings.HasPrefix(pattern, "^") && strings.HasSuffix(pattern, "$"):
			return 10, l == pp
		case strings.HasPrefix(pattern, "^"):
			return 10, strings.HasPrefix(l, pp)
		default:
			return 10, strings.HasSuffix(l, pp)
		}
	}
	if fuzzyMode {
		return fuzzy(pattern, name)
	}
	return 0, strings.Contains(strings.ToLower(name), strings.ToLower(pattern))
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// wordWrap is wrapText breaking at spaces (only a word wider than w is cut), for dialog prose: wrapText alone
// split "edi|ted" and "Error 10|45" (T-P3-03).
func wordWrap(s string, w int) []string {
	return wrapText(ansi.Wrap(s, max(1, w), ""), w)
}

// wrapText hard-wraps s to width w (display cells) keeping explicit newlines.
func wrapText(s string, w int) []string {
	if w < 1 {
		w = 1
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			out = append(out, "")
			continue
		}
		for width(line) > w {
			cut := ansi.Truncate(line, w, "")
			if cut == "" { // first rune wider than w (CJK/emoji at w=1): emit it alone, or this never ends
				_, n := utf8.DecodeRuneInString(line)
				cut = line[:n]
			}
			out = append(out, cut)
			line = line[len(cut):]
		}
		out = append(out, line)
	}
	return out
}

func stripANSI(s string) string { return ansi.Strip(s) }

func indentJSON(s string) (string, bool) {
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(s), "", "  "); err != nil {
		return "", false
	}
	return buf.String(), true
}

func writeFile(path, text string) error {
	return writeAtomic(path, textOf(text))
}

// writeAtomic fills a temp file next to path (mode 0600) and renames it over path, so a failed write
// never destroys the previous file. A link stays one: the file it points to is written. A file that is replaced
// keeps its mode.
func writeAtomic(path string, fill func(io.Writer) error) error {
	path = config.RealPath(path)
	f, err := os.CreateTemp(filepath.Dir(path), ".manydb-*")
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) { // without the name of the temporary file
			err = pe.Err
		}
		return fmt.Errorf("cannot write to the folder %s: %w", filepath.Dir(path), err)
	}
	err = fill(f)
	if st, serr := os.Stat(path); err == nil && serr == nil && st.Mode().IsRegular() {
		err = f.Chmod(st.Mode().Perm())
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// ifNoQuery runs run, after an overwrite confirm when a saved query of that name exists in folder.
// shortcut: matches by name via List; use store.SaveIfAbsent once it exists.
func (a *App) ifNoQuery(folder, name string, run func() tea.Cmd) tea.Cmd {
	return a.queriesDo("", nil, func(error) tea.Cmd {
		for _, q := range a.queries {
			if q.Name == name && q.Folder == folder && !q.Shared {
				a.push(&confirmDlg{title: "Overwrite saved query " + name + "?", yes: "Overwrite", danger: true, onYes: run})
				return nil
			}
		}
		return run()
	})
}

// homePath expands a leading ~/ in a typed path. $ stays as it is: it is legal in a file name.
func homePath(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, rest)
		}
	}
	return p
}

// shownPath is p for a line of w cells: ~ for the home folder, and the end of one that is too long.
func shownPath(p string, w int) string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		if rest, ok := strings.CutPrefix(p, h+string(filepath.Separator)); ok {
			p = "~" + string(filepath.Separator) + rest
		}
	}
	if over := width(p) - w; over > 0 {
		p = ansi.TruncateLeft(p, over+1, "…")
	}
	return p
}

// ifFree runs run, after an overwrite confirm when any of paths already exists.
func (a *App) ifFree(run func() tea.Cmd, paths ...string) tea.Cmd {
	taken := ""
	return a.offLoop("", func() error {
		for _, p := range paths {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return fmt.Errorf("%s is a folder: give a file name", p)
			} else if err == nil {
				taken = p
				return nil
			}
		}
		return nil
	}, func(err error) tea.Cmd {
		switch {
		case err != nil:
			return a.fail(err)
		case taken != "":
			a.push(&confirmDlg{title: "Overwrite " + taken + "?", yes: "Overwrite", danger: true, onYes: run})
			return nil
		}
		return run()
	})
}
