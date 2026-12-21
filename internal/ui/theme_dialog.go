package ui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"manydb/internal/config"
)

// themeDlg is the theme browser of the settings (theme.name), the way Ghostty's theme list works: the themes on the
// left, and on the right a small database editor drawn in the theme under the cursor. Enter picks it for the
// settings dialog; nothing changes on screen, and nothing is saved, until Settings is saved.
type themeDlg struct {
	list *pickerDlg
	base config.Theme // the running theme: its [theme.colors] overrides apply to the preview too
	cur  string
}

func newThemeDlg(names []string, current string, base config.Theme, pick func(name string)) *themeDlg {
	d := &themeDlg{base: base, cur: current}
	var items []pickItem
	sel := 0
	for i, n := range names {
		mark := ""
		if n == current {
			mark, sel = "current", i
		}
		items = append(items, pickItem{Label: n, Detail: mark, Value: n})
	}
	d.list = &pickerDlg{title: "Themes", items: items, filter: true, sel: sel, hint: "↑↓ preview   Enter use   Esc back",
		onPick: func(it pickItem, _ bool) tea.Cmd { pick(it.Value.(string)); return nil }}
	d.list.onMove = func(it pickItem) { d.cur = it.Value.(string) }
	return d
}

func (d *themeDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	o, cmd := d.list.Update(msg)
	if o == nil {
		return nil, cmd
	}
	return d, cmd
}

func (d *themeDlg) View(th Theme, maxW, maxH int) string {
	const listW = 36
	pw := min(maxW-listW-6, 66)
	if pw < 34 { // no room beside the list: the list alone
		return d.list.View(th, maxW, maxH)
	}
	list := d.list.View(th, listW+4, maxH)
	pv := NewTheme(config.PreviewTheme(d.base, d.cur))
	prev := box(th, "Preview: "+d.cur, themePreview(pv, pw-4), "", pw)
	return lipgloss.JoinHorizontal(lipgloss.Top, list, " ", prev)
}

// themePreview draws a workspace in t, w cells wide: the top bar, the sidebar, two tabs, a grid with an edited,
// an added and a deleted row and a NULL, a SQL statement in the editor's colours, and the status line.
func themePreview(t Theme, w int) []string {
	base := lipgloss.NewStyle().Background(lipgloss.Color(t.pal["window_bg"])).Foreground(lipgloss.Color(t.pal["fg"]))
	type seg struct {
		st lipgloss.Style
		s  string
	}
	line := func(segs ...seg) string { // the pieces in order, cut to w, the rest filled with the window colour
		var b strings.Builder
		used := 0
		for _, g := range segs {
			s := ansi.Truncate(g.s, max(0, w-used), "")
			b.WriteString(g.st.Inherit(base).Render(s))
			used += width(s)
		}
		return b.String() + base.Render(strings.Repeat(" ", max(0, w-used)))
	}
	plain, side := lipgloss.NewStyle(), t.SidebarBG
	sbW := min(16, w/3)
	sb := func(s string, st lipgloss.Style) seg { return seg{st.Inherit(side), fit(" "+s, sbW)} }
	gap := seg{t.GridLine, "│"}
	cell := func(s string, n int) string { return fit(" "+s, n) }
	gridRow := func(st lipgloss.Style, id, name, email string, nul bool) []seg {
		e := seg{st, cell(email, 14)}
		if nul {
			e = seg{t.Null.Inherit(st), cell("NULL", 14)}
		}
		return []seg{{st, cell(id, 4)}, {st, cell(name, 8)}, e}
	}
	rows := [][]seg{
		{seg{t.Title, " ◆ shop "}, seg{plain, " "}, seg{t.TagStyle("development", ""), " DEVELOPMENT "}, seg{t.Dim, "  localhost"}},
		{sb("Objects", t.Section), gap, seg{t.TabActive, " customers "}, seg{t.TabIdle, " orders "}, seg{t.TabIdle, " SQL 1 "}},
		append([]seg{sb("▦ customers", t.SelRow), gap}, seg{t.HeaderCell, cell("id", 4) + cell("name", 8) + cell("email", 14)}),
		append([]seg{sb("▦ orders", plain), gap}, gridRow(plain, "1", "Ann", "ann@x.io", false)...),
		append([]seg{sb("▦ products", plain), gap}, gridRow(t.AltRow, "2", "Bob", "", true)...),
		append([]seg{sb("▦ users", plain), gap}, gridRow(t.Modified, "3", "Cleo", "cleo@x.io", false)...),
		append([]seg{sb("ƒ total()", t.Dim), gap}, gridRow(t.New, "4", "Dan", "dan@x.io", false)...),
		append([]seg{sb("", plain), gap}, gridRow(t.Deleted, "5", "Eve", "eve@x.io", false)...),
		{sb("", plain), gap, seg{t.Keyword, " SELECT"}, seg{plain, " name, email "}, seg{t.Keyword, "FROM"}, seg{plain, " users"}},
		{sb("", plain), gap, seg{t.Keyword, " WHERE"}, seg{plain, " id > "}, seg{t.Number, "42"}, seg{plain, " AND name = "}, seg{t.String, "'Ann'"}},
		{sb("", plain), gap, seg{t.Comment, " -- active customers"}},
		{seg{t.Prefix, " DATA "}, seg{t.StatusBar, " 5 rows   "}, seg{t.StatusKey, "s"}, seg{t.StatusBar, " commit  "}, seg{t.OK, " ✓ saved "}, seg{t.Err, " ✗ error "}},
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = line(r...)
	}
	return out
}
