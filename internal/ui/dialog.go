package ui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"manydb/internal/keymap"
)

// Overlay is a modal layer. Update returns (nil, cmd) to close itself.
type Overlay interface {
	Update(msg tea.Msg) (Overlay, tea.Cmd)
	View(th Theme, maxW, maxH int) string
}

// box wraps content in an accent frame with the title in the top edge and the key hints in the
// bottom edge (or as a last line when they are too long for it), so dialogs read like panes.
func box(th Theme, title string, content []string, hint string, w int) string {
	return boxEdge(th, th.Accent, title, content, hint, w)
}

func boxEdge(th Theme, edge lipgloss.Style, title string, content []string, hint string, w int) string {
	inner := w - 4
	lines := append([]string{""}, content...)
	if hint != "" {
		if chips := th.hintChips(hint); width(chips) <= inner-2 {
			hint = chips
		} else { // too long for the bottom edge: the keys wrap over lines inside the box, none cut off
			lines = append(lines, "")
			cur := ""
			for _, piece := range strings.Split(hint, "   ") {
				if strings.TrimSpace(piece) == "" {
					continue
				}
				c := th.hintChips(piece)
				if cur != "" && width(cur)+2+width(c) > inner {
					lines = append(lines, cur)
					cur = ""
				}
				if cur != "" {
					cur += "  "
				}
				cur += c
			}
			lines = append(lines, fit(cur, inner))
			hint = ""
		}
	}
	lines = append(lines, "")
	return frameEdge(th, edge, edge.Bold(true), oneLine(title), hint, strings.Join(lines, "\n"), w, len(lines)+2)
}

// backdrop is the screen under a dialog: the same text in one muted colour, so the dialog is the only
// bright thing on screen and its edges read without a shadow.
func (t Theme) backdrop(s string) string {
	st := lipgloss.NewStyle().Foreground(lipgloss.Color(blend(t.pal["dim"], t.pal["border"], 0.6)))
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = st.Render(ansi.Strip(l))
	}
	return strings.Join(lines, "\n")
}

// clipBox takes lines out of a dialog taller than the screen, so its keys and its last edge stay in view: the blank
// lines first, then the content above the keys, with a line that says how many. from is which of lines each one is, -1
// for that line.
func clipBox(lines []string, H int) (out []string, from []int) {
	from = make([]int, len(lines))
	for i := range from {
		from[i] = i
	}
	for i := len(lines) - 2; i > 0 && len(lines) > H; i-- {
		if strings.Trim(ansi.Strip(lines[i]), "│ ") == "" {
			lines, from = slices.Delete(lines, i, i+1), slices.Delete(from, i, i+1)
		}
	}
	if cut := len(lines) - H + 1; cut > 1 && H > 4 { // never silently: the lines can be the SQL to approve
		at, w := len(lines)-2-cut, width(lines[0])
		lines = slices.Replace(lines, at, at+cut, "│ "+fit(fmt.Sprintf("… %d lines do not fit", cut), w-4)+" │")
		from = slices.Replace(from, at, at+cut, -1)
	}
	return lines, from
}

// composite draws box centered over base (both multi-line, base is W x H).
func composite(base, over string, W, H int) string {
	s, _ := place(base, over, W, H)
	return s
}

// placed is where a box is on the screen: its corner, its width, its lines, and which of them each line on the screen is.
type placed struct {
	x, y, w int
	lines   []string
	from    []int
}

// place is composite, and says where the box is.
func place(base, over string, W, H int) (string, placed) {
	bl := strings.Split(base, "\n")
	for len(bl) < H {
		bl = append(bl, "")
	}
	all := strings.Split(over, "\n")
	ol, from := clipBox(slices.Clone(all), H)
	ow := 0
	for _, l := range ol {
		ow = max(ow, width(l))
	}
	x, y := max(0, (W-ow)/2), max(0, (H-len(ol))/2)
	for i, l := range ol {
		if y+i >= len(bl) {
			break
		}
		bl[y+i] = splice(fit(bl[y+i], W), l+strings.Repeat(" ", max(0, ow-width(l))), x, ow)
	}
	return strings.Join(bl[:H], "\n"), placed{x: x, y: y, w: ow, lines: all, from: from}
}

// ---- confirm ----------------------------------------------------------------------------

type confirmDlg struct {
	title  string
	lines  []string
	yes    string
	danger bool
	onYes  func() tea.Cmd
	onNo   func() tea.Cmd // optional: n / Esc
	scroll int
	armed  time.Time // keys before this are ignored (a stray press must not answer a dialog that popped up)
	btns   []dlgBtn  // the buttons of the last View
}

// dlgBtn is a button on the screen, w cells from column x of line y, and the key it stands for.
type dlgBtn struct {
	x, y, w int
	key     tea.KeyPressMsg
}

func (d *confirmDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		if time.Now().Before(d.armed) {
			return d, nil
		}
		switch k.Keystroke() {
		case "y":
			return nil, d.onYes()
		case "enter": // a reflexive Enter must not be the destructive choice
			if d.danger {
				if d.onNo != nil {
					return nil, d.onNo()
				}
				return nil, nil
			}
			return nil, d.onYes()
		case "n", "esc", "q":
			if d.onNo != nil {
				return nil, d.onNo()
			}
			return nil, nil
		case "down", "j":
			d.scroll++
		case "up", "k":
			d.scroll = max(0, d.scroll-1)
		}
	}
	return d, nil
}

func (d *confirmDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 80)
	var body []string
	for _, l := range d.lines {
		wrapped := wordWrap(visible(l), w-4) // the lines can hold SQL and names that came from elsewhere
		if sqlish(l) {
			// postgres rules: only '…' is a literal, so quoted identifiers do not read as strings
			for i, k := range lexLines("postgres", wrapped) {
				wrapped[i] = highlight(th, wrapped[i], k)
			}
		}
		body = append(body, wrapped...)
	}
	label := d.yes
	if label == "" {
		label = "Yes"
	}
	btns := d.buttons(th, label, w-4)
	title := oneLine(visible(d.title))
	vis := max(6, maxH-12)
	if width(title) > w-8 { // too long for the edge: the question goes in the box, whole
		var q []string
		for _, l := range wordWrap(title, w-4) {
			q = append(q, th.Bold.Render(l))
		}
		if q = append(q, ""); len(body) == 0 {
			q = q[:len(q)-1]
		}
		body, title, vis = append(q, body...), label, vis+len(q)
	}
	scrolls := func(from, to int) string {
		if w < 50 {
			return fmt.Sprintf("↑↓: scroll   (%d-%d/%d)", from, to, len(body))
		}
		return fmt.Sprintf("↑↓: scroll   (%d-%d of %d lines)", from, to, len(body))
	}
	hintH := 1 + boolInt(width(scrolls(len(body), len(body))) > w-4)
	vis = max(1, min(vis, maxH-2-hintH-len(btns))) // the edges, the buttons and the line that says how to scroll stay
	d.scroll = clamp(d.scroll, 0, max(0, len(body)-vis))
	hint := ""
	if len(body) > vis {
		hint = scrolls(d.scroll+1, min(len(body), d.scroll+vis))
		body = body[d.scroll:min(len(body), d.scroll+vis)]
	}
	if len(body) > 0 {
		body = append(body, "")
	}
	for i := range d.btns {
		d.btns[i].y += len(body)
	}
	body = append(body, btns...)
	if d.danger {
		return boxEdge(th, th.Err, "⚠ "+title, body, hint, w)
	}
	return box(th, title, body, hint, w)
}

// buttons are the choices: the action filled (red when destructive), cancel quiet, keys on both. Where they do not
// fit side by side, cancel goes on a line of its own.
func (d *confirmDlg) buttons(th Theme, label string, w int) []string {
	yes, no := th.TabActive, th.TabIdle
	yk, nk := "↵/y", "Esc/n"
	if d.danger {
		yes = th.on(lipgloss.NewStyle().Background(th.Err.GetForeground()).Bold(true), lipgloss.NewStyle().Foreground(lipgloss.Color(th.pal["sel_cell_fg"])))
		yk, nk = "y", "↵/Esc/n"
	}
	y := yes.Render(" " + cutLabel(label, w-4-width(yk)) + "  " + yk + " ")
	n := no.Render(" Cancel  " + nk + " ")
	yesKey, noKey := tea.KeyPressMsg{Code: 'y', Text: "y"}, tea.KeyPressMsg{Code: tea.KeyEscape}
	d.btns = []dlgBtn{{x: w - width(n) - 2 - width(y), w: width(y), key: yesKey}, {x: w - width(n), w: width(n), key: noKey}}
	if width(y)+2+width(n) > w {
		d.btns[0].x, d.btns[1].y = w-width(y), 1
		return []string{padLeft(y, w), padLeft(n, w)}
	}
	return []string{padLeft(y+"  "+n, w)}
}

// sqlish reports whether a confirm line is a statement rather than prose: it starts with a SQL
// keyword typed in one case ("UPDATE …", "select …"), which prose ("All of its tabs…") does not.
func sqlish(l string) bool {
	f := strings.Fields(l)
	if len(f) == 0 {
		return false
	}
	w := strings.TrimLeft(f[0], "(")
	return sqlKeywords[strings.ToUpper(w)] && (w == strings.ToUpper(w) || w == strings.ToLower(w))
}

// rowStyle puts st on the selection background for the selected row, so the styled pieces of a
// highlighted list row keep their colors without punching holes in the highlight. Dim text takes the normal text color
// there: on the highlight it would be at 2.4:1 against the background.
func rowStyle(th Theme, sel bool) func(lipgloss.Style) lipgloss.Style {
	return func(st lipgloss.Style) lipgloss.Style {
		if sel {
			if st.GetForeground() == th.Dim.GetForeground() {
				st = st.UnsetForeground()
			}
			return th.on(th.SelRow, st)
		}
		return st
	}
}

// listRow lays out one list line cw cells wide: a ▸ marker on the selected row, left, and right
// pushed to the right edge. Callers pre-truncate both parts so they fit.
func listRow(th Theme, sel bool, left, right string, cw int) string {
	on := rowStyle(th, sel)
	mark := "  "
	if sel {
		mark = on(th.Accent.Bold(true)).Render("▸ ")
	}
	return mark + left + on(lipgloss.NewStyle()).Render(strings.Repeat(" ", max(0, cw-2-width(left)-width(right)))) + right
}

// moreLine says how many list rows are scrolled out of view, or "" when all fit.
func moreLine(th Theme, above, below int) string {
	var p []string
	if above > 0 {
		p = append(p, fmt.Sprintf("↑ %d above", above))
	}
	if below > 0 {
		p = append(p, fmt.Sprintf("↓ %d more", below))
	}
	if len(p) == 0 {
		return ""
	}
	return th.Dim.Render("  (" + strings.Join(p, " · ") + ")")
}

// fuzzyMark renders s in base with the runes a fuzzy search for q matched (greedily, the way
// fuzzy() matches) in hit.
func fuzzyMark(q, s string, base, hit lipgloss.Style) string {
	p := []rune(strings.ToLower(q))
	var sb strings.Builder
	var run []rune
	on, pi := false, 0
	flush := func() {
		if len(run) > 0 {
			st := base
			if on {
				st = hit
			}
			sb.WriteString(st.Render(string(run)))
			run = run[:0]
		}
	}
	for _, c := range s {
		m := pi < len(p) && unicode.ToLower(c) == p[pi]
		if m {
			pi++
		}
		if m != on {
			flush()
			on = m
		}
		run = append(run, c)
	}
	flush()
	return sb.String()
}

// ---- form -------------------------------------------------------------------------------

type fieldKind int

const (
	fText fieldKind = iota
	fSecret
	fBool
	fChoice
	fLabel   // read-only line
	fHeading // section header: Value in the section style, a blank line before it
)

type formField struct {
	Key     string
	Label   string
	Kind    fieldKind
	Value   string
	Options []string // fChoice
	Hint    string
	Show    func(vals map[string]string) bool // nil = always
	edit    lineEdit
}

type formDlg struct {
	title    string
	fields   []*formField
	idx      int
	err      string
	submit   string
	validate func(vals map[string]string) error
	onSubmit func(vals map[string]string) tea.Cmd
	top      int
	onChange func(key string, vals map[string]string)        // lets the owner react (e.g. driver changes the default port)
	hotkeys  map[string]func(vals map[string]string) tea.Cmd // extra keys while the form is open, e.g. ctrl+t
	hotHint  string
	onCancel func() tea.Cmd // Esc
	// verify is validate for what has to be read from a file: work runs off the UI loop once validate has passed, and done
	// on it when work found nothing wrong, before onSubmit.
	verify func(vals map[string]string) (work func() error, done func())
	onFail func(error) // the check found something wrong; err is shown already
	verSeq int         // the check on its way; a key that changes the form or closes it ends it
	verNow bool
	armed  time.Time        // as confirmDlg.armed
	spots  map[int]formSpot // the lines of the last View that hold a field
	vis    int              // how many lines it showed from top on
}

// formSpot is a field on the screen: its value begins at column x and is w wide.
type formSpot struct{ field, x, w int }

// check runs f's verify and submits f when it passes. A form that was closed or changed meanwhile is left alone.
func (a *App) check(f *formDlg, vals map[string]string) tea.Cmd {
	if !maps.Equal(vals, f.values()) { // a key got in between
		return nil
	}
	f.verSeq++
	f.verNow, f.err = true, ""
	seq := f.verSeq
	work, done := f.verify(vals)
	return a.offLoop("", work, func(err error) tea.Cmd {
		if !f.verNow || f.verSeq != seq || !slices.Contains(a.overlays, Overlay(f)) {
			return nil
		}
		f.verNow = false
		if err != nil {
			if f.err = err.Error(); f.onFail != nil {
				f.onFail(err)
			}
			return nil
		}
		done()
		cmd := f.onSubmit(vals) // may open the next dialog above this one
		return tea.Batch(cmd, a.removeOverlay(f))
	})
}

func newForm(title string, fields []formField, onSubmit func(map[string]string) tea.Cmd) *formDlg {
	f := &formDlg{title: title, onSubmit: onSubmit, submit: "Enter: OK"}
	for i := range fields {
		fl := fields[i]
		if fl.Kind == fText || fl.Kind == fSecret {
			fl.edit = newLine(fl.Value)
			fl.edit.Secret = fl.Kind == fSecret
		}
		f.fields = append(f.fields, &fl)
	}
	f.idx = f.firstEditable(0, 1)
	return f
}

// checked sets validate: a failing check keeps the form open with the error inline, nothing typed is lost.
func (f *formDlg) checked(validate func(vals map[string]string) error) *formDlg {
	f.validate = validate
	return f
}

func (f *formDlg) values() map[string]string {
	m := map[string]string{}
	for _, fl := range f.fields {
		switch fl.Kind {
		case fText, fSecret:
			m[fl.Key] = fl.edit.Value()
		default:
			m[fl.Key] = fl.Value
		}
	}
	return m
}

func (f *formDlg) visible(i int) bool {
	fl := f.fields[i]
	return fl.Kind < fLabel && (fl.Show == nil || fl.Show(f.values()))
}

func (f *formDlg) firstEditable(from, dir int) int {
	for i := from; i >= 0 && i < len(f.fields); i += dir {
		if f.visible(i) {
			return i
		}
	}
	return from
}

func (f *formDlg) step(dir int) {
	for i := f.idx + dir; i >= 0 && i < len(f.fields); i += dir {
		if f.visible(i) {
			f.idx = i
			return
		}
	}
}

func (f *formDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	fl := f.fields[f.idx]
	switch m := msg.(type) {
	case tea.PasteMsg:
		if fl.Kind == fText || fl.Kind == fSecret {
			fl.edit.Handle(m)
		}
	case tea.KeyPressMsg:
		if time.Now().Before(f.armed) {
			return f, nil
		}
		ks := m.Keystroke()
		if h, ok := f.hotkeys[ks]; ok {
			return f, h(f.values())
		}
		switch ks {
		case "esc":
			if f.onCancel != nil {
				return nil, f.onCancel()
			}
			return nil, nil
		case "enter":
			vals := f.values()
			if f.validate != nil {
				if err := f.validate(vals); err != nil {
					f.err = err.Error()
					return f, nil
				}
			}
			if f.verify != nil {
				if f.verNow {
					return f, nil
				}
				return f, func() tea.Msg { return checkFormMsg{f, vals} }
			}
			return nil, f.onSubmit(vals)
		case "tab", "down":
			f.step(1)
		case "shift+tab", "up":
			f.step(-1)
		default:
			switch fl.Kind {
			case fText, fSecret:
				fl.edit.Handle(m)
			case fBool:
				if ks == "space" || ks == "left" || ks == "right" {
					fl.Value = map[string]string{"true": "false"}[fl.Value]
					if fl.Value == "" {
						fl.Value = "true"
					}
				}
			case fChoice:
				n := len(fl.Options)
				cur := 0
				for i, o := range fl.Options {
					if o == fl.Value {
						cur = i
					}
				}
				switch ks {
				case "space", "right":
					fl.Value = fl.Options[(cur+1)%n]
				case "left":
					fl.Value = fl.Options[(cur+n-1)%n]
				}
			}
		}
		f.err, f.verNow = "", false
		if f.onChange != nil {
			f.onChange(fl.Key, f.values())
		}
	}
	return f, nil
}

// checkFormMsg asks the app to run f's verify: a form does not know the app.
type checkFormMsg struct {
	f    *formDlg
	vals map[string]string
}

func (f *formDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 76)
	lw := 0
	for _, fl := range f.fields { // one long label must not take the room of the values beside the others
		if n := width(oneLine(fl.Label)); n <= w/2-6 || fl.Kind == fText || fl.Kind == fSecret {
			lw = max(lw, n)
		}
	}
	lw = min(lw, max(8, w/2))
	f.spots = map[int]formSpot{}
	var rows []string
	focusRow := 0
	for i, fl := range f.fields {
		if fl.Kind < fLabel && !f.visible(i) || fl.Kind == fLabel && fl.Show != nil && !fl.Show(f.values()) {
			continue
		}
		if fl.Kind == fHeading {
			if len(rows) > 0 {
				rows = append(rows, "")
			}
			rows = append(rows, th.Section.Render(oneLine(fl.Value)))
			continue
		}
		if i == f.idx {
			focusRow = len(rows)
		}
		if fl.Kind == fLabel && fl.Label == "" { // a note: wrapped over the full width, not cut at the value column
			for _, l := range wordWrap(marks(fl.Value), w-8) {
				rows = append(rows, "  "+th.Dim.Render(l))
			}
			continue
		}
		name := oneLine(fl.Label) // a column's in many forms
		lcol := clamp(width(name), lw, w-4-4-12)
		mark, label := "  ", th.Dim.Render(fit(name, lcol))
		if i == f.idx {
			mark, label = th.Accent.Render("▸ "), th.Accent.Bold(true).Render(fit(name, lcol))
		}
		vw := w - 4 - lcol - 4
		var val string
		switch fl.Kind {
		case fText, fSecret:
			val = fl.edit.View(vw, th, i == f.idx)
			if fl.Hint != "" && fl.edit.Value() == "" && vw > 2 { // an empty field shows what goes in it
				ph := th.Dim.Italic(true)
				if i == f.idx {
					val = th.SelCell.Render(" ") + th.on(th.CurRow, ph).Render(fit(" "+fl.Hint, vw-1))
				} else {
					val = ph.Render(fit(fl.Hint, vw))
				}
			}
		case fBool:
			val = th.Dim.Render("[ ]")
			if fl.Value == "true" {
				val = "[" + th.OK.Bold(true).Render("x") + "]"
			}
		case fChoice:
			shown := th.Bold.Render(oneLine(fl.Value))
			if fl.Value == "" { // an empty choice reads as a value, not as a gap
				shown = th.Dim.Italic(true).Render("not set")
			}
			val = th.Dim.Render("‹ ") + shown + th.Dim.Render(" ›")
			if i == f.idx {
				if fl.Value != "" {
					shown = th.Accent.Bold(true).Render(oneLine(fl.Value))
				}
				val = th.Accent.Render("‹ ") + shown + th.Accent.Render(" ›")
			}
		case fLabel:
			text := marks(fl.Value)
			if ls := wordWrap(text, vw); len(ls) > 1 {
				for _, l := range ls[:len(ls)-1] {
					rows = append(rows, mark+label+"  "+th.Dim.Render(l))
					mark, label = "  ", strings.Repeat(" ", lcol)
				}
				text = ls[len(ls)-1]
			}
			val = th.Dim.Render(text)
		}
		if fl.Kind < fLabel {
			f.spots[len(rows)] = formSpot{field: i, x: 2 + lcol + 2, w: width(val)}
		}
		rows = append(rows, mark+label+"  "+val)
	}
	vis := max(4, maxH-9)
	if focusRow < f.top {
		f.top = focusRow
	}
	if focusRow >= f.top+vis {
		f.top = focusRow - vis + 1
	}
	end := min(len(rows), f.top+vis)
	f.vis = end - f.top
	body := rows[f.top:end]
	if f.err != "" {
		body = append(body, "")
		for _, l := range wordWrap("✗ "+marks(f.err), w-4) {
			body = append(body, th.Err.Render(l))
		}
	}
	title, secrets, inputs, toggles := f.title, 0, 0, 0
	for _, fl := range f.fields {
		if fl.Kind < fLabel {
			inputs++
		}
		switch fl.Kind {
		case fSecret:
			secrets++
		case fBool, fChoice:
			toggles++
		}
	}
	// only the keys this form can use: a one-field prompt has no fields to move between
	hint := f.submit + "   Esc: cancel"
	if f.verNow {
		hint = "checking the file…   Esc: cancel"
	}
	if inputs > 1 {
		hint += "   Tab/↑↓: move"
	}
	if toggles > 0 {
		hint += "   ←→: toggle"
	}
	if f.hotHint != "" {
		hint += "   " + f.hotHint
	}
	if len(rows) > vis {
		hint += fmt.Sprintf("   (%d/%d)", focusRow+1, len(rows))
	}
	if secrets > 0 && secrets == inputs { // a password prompt, not a form that happens to hold one
		title = "🔒 " + title
	}
	return box(th, title, body, hint, w)
}

// ---- picker -----------------------------------------------------------------------------

type pickItem struct {
	Label  string
	Detail string
	Value  any
	Dim    bool // greyed out: the entry exists but this UI cannot do it (menus.Item.UI), Detail says why
}

type pickerDlg struct {
	armed   time.Time // as confirmDlg.armed
	title   string
	items   []pickItem
	q       lineEdit
	filter  bool
	dynamic func(q string) []pickItem // when set, items are recomputed on every keystroke (Open Anything)
	sel     int
	top     int
	onPick  func(it pickItem, ctrl bool) tea.Cmd
	hint    string
	empty   string
	keys    map[string]func(it pickItem, ok bool) tea.Cmd // extra keys on the selected row (ok: there is one)
	onClose func()                                        // Esc, for dialogs that own a background job
	onMove  func(it pickItem)                             // the selected row changed (the theme picker previews it)
	onType  func(q string) tea.Cmd                        // the search text changed
	note    func() string                                 // a line under the list, "" = none
	// where the last View drew the list: its first line, how many items, and how wide
	listY, listN, listW int
}

// itemAt is where a list that changes a value opens (pickerDlg.sel): on the value that is set, so that Enter leaves it as
// it is. The first item when none has it.
func itemAt[T comparable](items []pickItem, cur T) int {
	return max(0, slices.IndexFunc(items, func(it pickItem) bool { v, ok := it.Value.(T); return ok && v == cur }))
}

// withCurrent is itemAt for a list of suggestions: a value that is none of them goes on top.
func withCurrent(items []pickItem, cur string) ([]pickItem, int) {
	if cur != "" && !slices.ContainsFunc(items, func(it pickItem) bool { return it.Value == cur }) {
		items = append([]pickItem{{Label: cur, Detail: "current", Value: cur}}, items...)
	}
	return items, itemAt(items, cur)
}

func (p *pickerDlg) shown() []pickItem {
	if p.dynamic != nil {
		return p.items
	}
	if !p.filter || p.q.Value() == "" {
		return p.items
	}
	type sc struct {
		it pickItem
		s  int
	}
	var hits []sc
	for _, it := range p.items {
		if s, ok := matchName(p.q.Value(), it.Label, true); ok {
			hits = append(hits, sc{it, s})
		}
	}
	for i := 1; i < len(hits); i++ { // insertion sort: stable, lists are short
		for j := i; j > 0 && hits[j].s > hits[j-1].s; j-- {
			hits[j], hits[j-1] = hits[j-1], hits[j]
		}
	}
	out := make([]pickItem, len(hits))
	for i, h := range hits {
		out[i] = h.it
	}
	return out
}

func (p *pickerDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	items, text := p.shown(), p.q.Value()
	switch m := msg.(type) {
	case tea.PasteMsg:
		p.q.Handle(m)
		p.refresh()
	case tea.KeyPressMsg:
		if time.Now().Before(p.armed) {
			return p, nil
		}
		ks := m.Keystroke()
		if f, ok := p.keys[ks]; ok {
			if len(items) == 0 {
				return p, f(pickItem{}, false)
			}
			return p, f(items[clamp(p.sel, 0, len(items)-1)], true)
		}
		switch ks {
		case "esc":
			if p.onClose != nil {
				p.onClose()
			}
			return nil, nil
		case "enter", "ctrl+enter", "alt+enter":
			if len(items) == 0 {
				return p, nil
			}
			return nil, p.onPick(items[clamp(p.sel, 0, len(items)-1)], ks != "enter")
		case "down", "ctrl+n":
			p.sel = min(p.sel+1, len(items)-1)
		case "up", "ctrl+p":
			p.sel = max(p.sel-1, 0)
		case "pgdown":
			p.sel = min(p.sel+8, len(items)-1)
		case "pgup":
			p.sel = max(p.sel-8, 0)
		default:
			if p.filter && p.q.Handle(m) {
				p.refresh()
			}
		}
	}
	if items = p.shown(); p.onMove != nil && len(items) > 0 {
		p.onMove(items[clamp(p.sel, 0, len(items)-1)])
	}
	if p.onType != nil && p.q.Value() != text {
		return p, p.onType(p.q.Value())
	}
	return p, nil
}

// keepItem works the dynamic items out again when their source has grown. The selection stays on its item, or on the
// first one when it has not been moved.
func (p *pickerDlg) keepItem() {
	var label string
	if p.sel > 0 && p.sel < len(p.items) {
		label = p.items[p.sel].Label
	}
	sel := p.sel
	p.items = p.dynamic(p.q.Value())
	if i := slices.IndexFunc(p.items, func(it pickItem) bool { return it.Label == label }); sel > 0 && i >= 0 {
		p.sel = i
	}
}

func (p *pickerDlg) refresh() {
	p.sel, p.top = 0, 0
	if p.dynamic != nil {
		p.items = p.dynamic(p.q.Value())
	}
}

func (p *pickerDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 78)
	items := p.shown()
	hint := p.hint
	if hint == "" {
		hint = "Enter: select   Esc: cancel   ↑↓: move"
	}
	if !p.filter { // a fixed menu is sized to its content; a filtered list keeps a steady width as it narrows
		need := max(width(p.title)+8, width(th.hintChips(hint))+8, 44)
		for _, it := range items {
			need = max(need, width(oneLine(it.Label))+8+width(oneLine(it.Detail))+2)
		}
		w = min(w, need)
	}
	vis := clamp(maxH-10, 3, 14)
	p.sel = clamp(p.sel, 0, max(0, len(items)-1))
	if p.sel < p.top {
		p.top = p.sel
	}
	if p.sel >= p.top+vis {
		p.top = p.sel - vis + 1
	}
	cw := w - 4
	var body []string
	if p.filter {
		body = append(body, th.Accent.Bold(true).Render("› ")+p.q.View(cw-2, th, true), "")
	}
	q := p.q.Value()
	mark := p.filter && q != "" && !strings.HasPrefix(q, "^") && !strings.HasSuffix(q, "$")
	end := min(len(items), p.top+vis)
	p.listY, p.listN, p.listW = len(body), end-p.top, cw
	for i := p.top; i < end; i++ {
		it, sel := items[i], i == p.sel
		on := rowStyle(th, sel)
		lbl, lw, det := oneLine(it.Label), cw-2, ""
		if it.Detail != "" { // it gets what the label leaves: rows are told apart by their names. A label that is a text, a statement say, leaves it a third
			least := 8
			if strings.Contains(lbl, " ") {
				least = lw / 3
			}
			d := ansi.Truncate(oneLine(it.Detail), max(least, lw-2-width(lbl)), "…")
			lw -= width(d) + 2
			det = on(th.Dim).Render(d)
		}
		lbl = cutLabel(lbl, lw)
		left := on(lipgloss.NewStyle()).Render(lbl)
		if it.Dim {
			left = on(th.Dim).Render(lbl)
		}
		if mark && !it.Dim {
			left = fuzzyMark(q, lbl, on(lipgloss.NewStyle()), on(th.Accent.Bold(true)))
		}
		body = append(body, listRow(th, sel, left, det, cw))
	}
	if m := moreLine(th, p.top, len(items)-end); m != "" {
		body = append(body, m)
	}
	if len(items) == 0 {
		e := p.empty
		if e == "" {
			e = "no matches"
		}
		body = append(body, th.Dim.Render("  "+e))
	}
	if p.note != nil {
		if n := p.note(); n != "" {
			body = append(body, th.Warn.Render("  "+n))
		}
	}
	return box(th, p.title, body, hint, w)
}

// ---- text view --------------------------------------------------------------------------

type viewAction struct {
	Key   string
	Label string
	Do    func() tea.Cmd
}

type textViewDlg struct {
	title  string
	danger bool // an error: red frame
	// replace lines or append to it: whoever changes a line in place must reset wrapW, or the old text stays
	lines   []string
	actions []viewAction
	style   func(th Theme, line string) lipgloss.Style // the style of one of lines, nil = plain text
	top     int
	armed   time.Time // as confirmDlg.armed
	// lines wrapped to a width, and which line each came from: kept while the dialog scrolls (the audit log is long)
	wrapped  []string
	from     []int
	wrapW, n int
	first    *string // where lines started when it was wrapped: other lines of the same number are wrapped again
}

func (t *textViewDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		if time.Now().Before(t.armed) {
			return t, nil
		}
		ks := keymap.FromMsg(k)
		for _, a := range t.actions {
			if ks == a.Key {
				return nil, a.Do()
			}
		}
		switch ks {
		case "esc", "q":
			return nil, nil
		case "down", "j":
			t.top++
		case "up", "k":
			t.top = max(0, t.top-1)
		case "pgdown", "space":
			t.top += 10
		case "pgup":
			t.top = max(0, t.top-10)
		case "home", "g":
			t.top = 0
		case "end", "G":
			t.top = 1 << 30
		}
	}
	return t, nil
}

func (t *textViewDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 110)
	var first *string
	if len(t.lines) > 0 {
		first = &t.lines[0]
	}
	if t.wrapW != w || t.n != len(t.lines) || t.first != first {
		t.wrapped, t.from, t.wrapW, t.n, t.first = nil, nil, w, len(t.lines), first
		for i, l := range t.lines {
			for _, part := range wordWrap(marks(l), w-4) {
				t.wrapped, t.from = append(t.wrapped, part), append(t.from, i)
			}
		}
	}
	all := t.wrapped
	vis := max(4, maxH-8)
	t.top = clamp(t.top, 0, max(0, len(all)-vis))
	body := slices.Clone(all[t.top:min(len(all), t.top+vis)])
	if t.style != nil {
		for i := range body {
			body[i] = t.style(th, t.lines[t.from[t.top+i]]).Render(body[i])
		}
	}
	hint := "Esc/q: close   ↑↓ PgUp/PgDn: scroll"
	for _, a := range t.actions {
		if a.Label != "" { // an unlabeled action is an alias of a labeled one
			hint = a.Label + "   " + hint
		}
	}
	if len(all) > vis {
		hint += fmt.Sprintf("   (%d-%d/%d)", t.top+1, t.top+len(body), len(all))
	}
	if t.danger {
		return boxEdge(th, th.Err, t.title, body, hint, w)
	}
	return box(th, t.title, body, hint, w)
}

// ---- checklist --------------------------------------------------------------------------

type checkItem struct {
	Label   string
	Checked bool
	Seq     int // tick order: a later tick gets a higher number (unticked items keep their last)
}

// checklistDlg is a multi-select list: Space toggles, a toggles all, Enter applies.
type checklistDlg struct {
	title string
	items []checkItem
	sel   int
	top   int
	seq   int // ticks so far
	listN int // how many items the last View drew
	onOK  func(items []checkItem) tea.Cmd
}

func (c *checklistDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return c, nil
	}
	switch keymap.FromMsg(k) {
	case "esc":
		return nil, nil
	case "enter":
		return nil, c.onOK(c.items)
	case "down", "j":
		c.sel = min(c.sel+1, len(c.items)-1)
	case "up", "k":
		c.sel = max(c.sel-1, 0)
	case "space", "x":
		if len(c.items) > 0 {
			c.items[c.sel].Checked = !c.items[c.sel].Checked
			if c.items[c.sel].Checked {
				c.seq++
				c.items[c.sel].Seq = c.seq
			}
		}
	case "A": // uncheck all
		for i := range c.items {
			c.items[i].Checked = false
		}
	case "a":
		all := true
		for _, it := range c.items {
			all = all && it.Checked
		}
		for i := range c.items {
			if c.items[i].Checked = !all; !all {
				c.seq++
				c.items[i].Seq = c.seq
			}
		}
	}
	return c, nil
}

func (c *checklistDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 60)
	vis := clamp(maxH-9, 3, 18)
	if c.sel < c.top {
		c.top = c.sel
	}
	if c.sel >= c.top+vis {
		c.top = c.sel - vis + 1
	}
	cw := w - 4
	var body []string
	end := min(len(c.items), c.top+vis)
	c.listN = end - c.top
	for i := c.top; i < end; i++ {
		on := rowStyle(th, i == c.sel)
		plain := on(lipgloss.NewStyle())
		chk := on(th.Dim).Render("[ ]")
		if c.items[i].Checked {
			chk = plain.Render("[") + on(th.OK.Bold(true)).Render("x") + plain.Render("]")
		}
		left := chk + plain.Render(" "+cutLabel(oneLine(c.items[i].Label), cw-6))
		body = append(body, listRow(th, i == c.sel, left, "", cw))
	}
	if m := moreLine(th, c.top, len(c.items)-end); m != "" {
		body = append(body, m)
	}
	return box(th, c.title, body, "Space: toggle   a: check all   A: uncheck all   Enter: apply   Esc: cancel", w)
}
