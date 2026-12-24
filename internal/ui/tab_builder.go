// tab_builder.go: The query builder tab: tables, joins, columns, filters and sorting as rows, the SQL they make below.

package ui

import (
	"context"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/querybuild"
)

// builderTab edits a querybuild.Query. The rows it finds are a query tab's: running, results, editing, paging and
// safe mode are the ones of the embedded tab, whose editor is never shown.
type builderTab struct {
	*queryTab
	q    querybuild.Query
	info map[db.ObjRef]querybuild.Info
	sql  string
	warn []string
	err  string

	row, cell int    // the focused control
	top       int    // the first row on screen
	textID    string // the control edit was filled from
	edit      lineEdit
	hits      []bHit // where the controls were drawn, for the mouse
	listH     int
	resY      int // the first line of the results, 0 when they are hidden
}

type bHit struct{ y, x0, x1, row, cell int }

// bRow is one line of the builder: a heading (no cells) or controls.
type bRow struct {
	id    string // names the row while others are added and removed
	lead  string // plain text before the cells
	cells []bCell
	add   func() tea.Cmd  // M-n: another row like this one
	del   func()          // M-d
	move  func(d int) int // M-↑ / M-↓: what the row's index changes by
}

// bCell is a button (act) or a text field (set).
type bCell struct {
	text   string
	act    func() tea.Cmd
	menu   bool // act opens a list: marked like a dropdown
	set    func(string)
	hint   string // shown in an empty text field
	digits bool
}

type builderInfoMsg struct {
	ref  db.ObjRef
	info querybuild.Info
	err  error
}

// queryOf is the query tab behind t: the tab itself, or the one that runs a builder's statement.
func queryOf(t tabber) *queryTab {
	switch t := t.(type) {
	case *queryTab:
		return t
	case *builderTab:
		return t.queryTab
	}
	return nil
}

// openBuilder opens a query builder, with a first table when one is given.
func (w *Workspace) openBuilder(ref *db.ObjRef) tea.Cmd {
	if no, ok := w.refused("query_builder"); ok {
		return no
	}
	t := &builderTab{queryTab: newQueryTab(w, w.newID()), info: map[db.ObjRef]querybuild.Info{}}
	t.hideResults = true // until there is something to show
	t.changed()
	cmd := w.addTab(t)
	if ref != nil {
		return tea.Batch(cmd, t.addTable(*ref))
	}
	return cmd
}

func (t *builderTab) Title() string { return "Query builder" }

// changed writes the SQL again after an edit of the query.
func (t *builderTab) changed() {
	sql, warn, err := querybuild.SQL(t.ws.caps.Lexer(), t.q, querybuild.TypesOf(t.q, t.infoOf))
	t.sql, t.warn, t.err = sql, warn, ""
	if err != nil {
		t.err = err.Error()
	}
}

func (t *builderTab) infoOf(ref db.ObjRef) querybuild.Info { return t.info[ref] }

// addTable loads the table's columns and keys, then adds it joined by the first key that fits.
func (t *builderTab) addTable(ref db.ObjRef) tea.Cmd {
	if err := t.ws.elsewhere(); err != nil {
		return t.ws.a.fail(err)
	}
	caps := t.ws.caps
	return t.ws.async(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		m := builderInfoMsg{ref: ref}
		if m.info.Columns, m.err = sess.Columns(ctx, ref); m.err == nil && caps.ForeignKeys {
			m.info.FKs, _ = sess.ForeignKeys(ctx, ref) // without them the joins are chosen by hand
		}
		return m
	})
}

func (t *builderTab) Handle(msg tea.Msg) tea.Cmd {
	m, ok := msg.(builderInfoMsg)
	if !ok {
		return t.queryTab.Handle(msg)
	}
	if m.err != nil {
		return t.ws.a.fail(m.err)
	}
	t.info[m.ref] = m.info
	t.q = querybuild.Add(t.q, m.ref, t.infoOf)
	t.changed()
	if len(t.q.Tables) == 1 {
		t.focusOn("+t", 0)
	} else {
		t.focusOn("t"+strconv.Itoa(len(t.q.Tables)-1), 0)
	}
	return nil
}

// ---- rows ----

// colName is a column as the rows show it: with its table once there are several, inside its function.
func (t *builderTab) colName(alias, name, agg string) string {
	s := name
	if name == "*" {
		s = "rows"
	} else if len(t.q.Tables) > 1 {
		s = alias + "." + name
	}
	if agg != "" {
		return agg + " of " + s
	}
	return s
}

func onText(on []querybuild.On) string {
	var p []string
	for _, o := range on {
		p = append(p, o.Column+" = "+o.Ref+"."+o.RefColumn)
	}
	if len(p) == 0 {
		return "not joined"
	}
	return strings.Join(p, " and ")
}

func swapper[T any](list *[]T, i int) func(d int) int {
	return func(d int) int {
		if i+d < 0 || i+d >= len(*list) {
			return 0
		}
		s := slices.Clone(*list)
		s[i], s[i+d] = s[i+d], s[i]
		*list = s
		return d
	}
}

func without[T any](list []T, i int) []T { return slices.Delete(slices.Clone(list), i, i+1) }

func (t *builderTab) rows() []bRow {
	q := &t.q
	var out []bRow
	put := func(r bRow) { out = append(out, r) }

	put(bRow{lead: "Tables"})
	for i, tb := range q.Tables {
		name := tb.Name
		if tb.Alias != tb.Name {
			name += " as " + tb.Alias
		}
		r := bRow{id: "t" + strconv.Itoa(i), lead: "from ", add: t.pickTable, del: func() { t.q = querybuild.Remove(t.q, i) },
			cells: []bCell{{text: name, act: func() tea.Cmd { return t.renameTable(i) }}}}
		if i > 0 {
			r.lead = "join "
			r.cells = append(r.cells, bCell{text: orDefault(tb.Join, "inner"), menu: true, act: func() tea.Cmd { return t.pickJoinKind(i) }}, bCell{text: onText(tb.On), menu: true, act: func() tea.Cmd { return t.pickJoin(i) }})
		}
		put(r)
	}
	put(bRow{id: "+t", add: t.pickTable, cells: []bCell{{text: "+ Table…", act: t.pickTable}}})
	if len(q.Tables) == 0 {
		return out
	}

	head := "Columns"
	if len(q.Columns) == 0 {
		head += " (every column)"
	}
	put(bRow{lead: head})
	for i, c := range q.Columns {
		c0 := &q.Columns[i]
		put(bRow{id: "c" + strconv.Itoa(i), add: t.pickColumns, del: func() { q.Columns = without(q.Columns, i) }, move: swapper(&q.Columns, i), cells: []bCell{
			{text: t.colName(c.Table, c.Name, c.Agg), menu: true, act: func() tea.Cmd {
				return t.pickFunction(querybuild.Column{Table: c.Table, Name: c.Name, Agg: c.Agg}, func(c querybuild.Column) { c0.Table, c0.Name, c0.Agg = c.Table, c.Name, c.Agg })
			}},
			{text: c.As, hint: "alias…", set: func(s string) { c0.As = s }},
		}})
	}
	put(bRow{id: "+c", add: t.pickColumns, cells: []bCell{{text: "+ Columns…", act: t.pickColumns}, {text: "+ Function…", act: t.addFunction}}})

	put(bRow{lead: "Filters"})
	for gi, g := range q.Groups {
		if gi > 0 {
			put(bRow{id: "o" + strconv.Itoa(gi), cells: []bCell{{text: map[bool]string{true: "or", false: "and"}[q.Or], act: t.toggle(&q.Or)}}, lead: "between groups "})
		}
		for fi, f := range g.Filters {
			g0, f0 := &q.Groups[gi], &g.Filters[fi]
			r := bRow{id: "f" + strconv.Itoa(gi) + "." + strconv.Itoa(fi), lead: "where ", add: func() tea.Cmd { return t.addFilter(gi) }, del: func() { t.removeFilter(gi, fi) }}
			if fi > 0 {
				r.lead = ""
				r.cells = append(r.cells, bCell{text: map[bool]string{true: "or", false: "and"}[g.Or], act: t.toggle(&g0.Or)})
			}
			r.cells = append(r.cells, bCell{text: t.colName(f.Table, f.Name, f.Agg), menu: true, act: func() tea.Cmd {
				return t.pickFunction(querybuild.Column{Table: f.Table, Name: f.Name, Agg: f.Agg}, func(c querybuild.Column) { f0.Table, f0.Name, f0.Agg = c.Table, c.Name, c.Agg })
			}},
				bCell{text: f.Op, menu: true, act: func() tea.Cmd { return t.pickOperator(f0) }})
			if f.Op != "IS NULL" && f.Op != "IS NOT NULL" {
				hint := "value…"
				switch f.Op {
				case "BETWEEN", "NOT BETWEEN":
					hint = "low AND high"
				case "IN", "NOT IN":
					hint = "a, b, c"
				}
				r.cells = append(r.cells, bCell{text: f.Value, hint: hint, set: func(s string) { f0.Value = s }})
			}
			put(r)
		}
	}
	last := func() tea.Cmd { return t.addFilter(max(0, len(q.Groups)-1)) }
	r := bRow{id: "+f", add: last, cells: []bCell{{text: "+ Filter…", act: last}}}
	if len(q.Groups) > 0 {
		r.cells = append(r.cells, bCell{text: "+ Group…", act: func() tea.Cmd { return t.addFilter(len(q.Groups)) }})
	}
	put(r)

	put(bRow{lead: "Sorting"})
	for i, s := range q.Sort {
		s0 := &q.Sort[i]
		put(bRow{id: "s" + strconv.Itoa(i), add: t.addSort, del: func() { q.Sort = without(q.Sort, i) }, move: swapper(&q.Sort, i), cells: []bCell{
			{text: t.colName(s.Table, s.Name, s.Agg), menu: true, act: func() tea.Cmd {
				return t.pickFunction(querybuild.Column{Table: s.Table, Name: s.Name, Agg: s.Agg}, func(c querybuild.Column) { s0.Table, s0.Name, s0.Agg = c.Table, c.Name, c.Agg })
			}},
			{text: map[bool]string{true: "descending", false: "ascending"}[s.Desc], act: t.toggle(&s0.Desc)},
		}})
	}
	put(bRow{id: "+s", add: t.addSort, cells: []bCell{{text: "+ Sorting…", act: t.addSort}}})

	put(bRow{lead: "Rows"})
	limit := ""
	if q.Limit > 0 {
		limit = strconv.Itoa(q.Limit)
	}
	put(bRow{id: "l", cells: []bCell{{text: map[bool]string{true: "✓ Distinct", false: "○ Distinct"}[q.Distinct], act: t.toggle(&q.Distinct)},
		{text: limit, hint: "limit…", digits: true, set: func(s string) { q.Limit, _ = strconv.Atoi(s) }}}})
	return out
}

func (t *builderTab) toggle(b *bool) func() tea.Cmd {
	return func() tea.Cmd { *b = !*b; t.changed(); return nil }
}

// focusOn moves to the row called id. A row that is gone leaves the focus where it is.
func (t *builderTab) focusOn(id string, cell int) {
	if i := slices.IndexFunc(t.rows(), func(r bRow) bool { return r.id == id }); i >= 0 {
		t.row, t.cell, t.textID = i, cell, ""
	}
}

// current is the focused row and control; headings are skipped.
func (t *builderTab) current(rows []bRow) (bRow, bCell) {
	t.row = clamp(t.row, 0, len(rows)-1)
	for t.row < len(rows)-1 && len(rows[t.row].cells) == 0 {
		t.row++
	}
	r := rows[t.row]
	t.cell = clamp(t.cell, 0, len(r.cells)-1)
	c := r.cells[t.cell]
	if id := r.id + "/" + strconv.Itoa(t.cell); c.set != nil && t.textID != id {
		t.edit, t.textID = newLine(c.text), id
	} else if c.set == nil {
		t.textID = ""
	}
	return r, c
}

func (t *builderTab) step(rows []bRow, d int) {
	for i := t.row + d; i >= 0 && i < len(rows); i += d {
		if len(rows[i].cells) > 0 {
			t.row = i
			return
		}
	}
}

func (t *builderTab) Input(msg tea.Msg) tea.Cmd {
	if t.focusResults && !t.hideResults && len(t.res) > 0 {
		return t.queryTab.Input(msg)
	}
	rows := t.rows()
	r, c := t.current(rows)
	typed := func(m tea.Msg) {
		if t.edit.Handle(m) && t.edit.Value() != c.text {
			if c.digits {
				t.edit.Set(strings.Map(func(r rune) rune {
					if r < '0' || r > '9' {
						return -1
					}
					return r
				}, t.edit.Value()))
			}
			c.set(t.edit.Value())
			t.changed()
		}
	}
	switch m := msg.(type) {
	case tea.PasteMsg:
		if c.set != nil {
			typed(m)
		}
		return nil
	case tea.ClipboardMsg:
		if c.set != nil {
			typed(tea.PasteMsg{Content: m.Content})
		}
		return nil
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	switch ks := keymap.FromMsg(k); ks {
	case "down":
		t.step(rows, 1)
	case "up":
		t.step(rows, -1)
	case "pgdown", "pgup":
		for range max(1, t.listH-1) {
			t.step(rows, map[string]int{"pgdown": 1, "pgup": -1}[ks])
		}
	case "tab":
		if t.cell++; t.cell >= len(r.cells) {
			t.cell = 0
			t.step(rows, 1)
		}
	case "shift+tab":
		if t.cell--; t.cell < 0 {
			was := t.row
			if t.step(rows, -1); t.row != was {
				t.cell = len(rows[t.row].cells) - 1
			}
		}
	case "enter":
		if c.act != nil {
			return c.act()
		}
		t.step(rows, 1)
	case "alt+n":
		if r.add != nil {
			return r.add()
		}
	case "alt+d", "alt+x":
		if r.del == nil {
			return t.ws.a.say("nothing to remove on this row")
		}
		r.del()
		t.textID = ""
		t.changed()
	case "alt+up", "alt+down":
		if r.move != nil {
			t.row += r.move(map[string]int{"alt+up": -1, "alt+down": 1}[ks])
			t.textID = ""
			t.changed()
		}
	case "alt+e":
		return t.openInEditor()
	case "alt+s":
		return t.showSQL()
	default:
		if c.set != nil {
			if ks == "ctrl+v" {
				return t.ws.a.readClip()
			}
			typed(k)
			return nil
		}
		switch ks {
		case "space":
			return c.act()
		case "right":
			t.cell = min(t.cell+1, len(r.cells)-1)
		case "left":
			t.cell = max(t.cell-1, 0)
		}
	}
	return nil
}

// builderKeys are the actions of the editor's keys that the builder has too: it has no text to search, comment or format.
var builderKeys = map[string]bool{"run_current": true, "run_all": true, "cancel_query": true, "set_limit": true}

// offers is whether the help lists a key of the pane the tab says it is (App.offered).
func (t *builderTab) offers(b keymap.Binding) bool {
	return b.Context != keymap.Editor || builderKeys[b.Action]
}

func (t *builderTab) Action(name string) (bool, tea.Cmd) {
	switch name {
	case "run_current", "run_all", "reload_tab":
		return true, t.run()
	case "focus_down":
		if t.hideResults || len(t.res) == 0 || t.focusResults {
			return false, nil
		}
		return t.queryTab.Action(name)
	case "focus_up", "toggle_results", "cancel_query", "set_limit":
		return t.queryTab.Action(name)
	case "find", "chart", "load_more", "copy_rows", "copy_cells", "copy_rows_as", "copy_cells_as", "copy_column", "column_menu", "add_row", "duplicate_rows", "delete_rows", "set_value", "paste_rows", "paste_cells":
		if t.focusResults {
			return t.queryTab.Action(name)
		}
	}
	return false, nil
}

// Do routes undo and redo to an edited result, and reload to the statement; the hidden editor gets neither.
func (t *builderTab) Do(name string) tea.Cmd {
	if name == "reload_tab" {
		return t.run()
	}
	if t.editableResult() != nil && t.focusResults {
		return t.queryTab.Do(name)
	}
	return nil
}

// run sends the statement like a query tab does. Its values are final: it is not searched for :parameters.
func (t *builderTab) run() tea.Cmd {
	if t.err != "" {
		return t.ws.a.say("%s", t.err)
	}
	if t.running {
		return t.ws.a.say("a query is already running; cancel it first")
	}
	t.hideResults = false
	return t.runBound([]db.Stmt{{Text: t.sql, Label: "Result"}})
}

func (t *builderTab) openInEditor() tea.Cmd {
	if t.err != "" {
		return t.ws.a.say("%s", t.err)
	}
	return tea.Batch(t.ws.newQueryTab(t.sql), t.ws.a.say("what you change here does not go back to the builder"))
}

func (t *builderTab) showSQL() tea.Cmd {
	lines := sqlLines(orDefault(t.sql, t.err))
	t.ws.a.push(&textViewDlg{title: "SQL of the query", lines: lines, actions: []viewAction{{Key: "c", Label: "c: copy", Do: func() tea.Cmd { return setClip(t.sql) }}}})
	return nil
}

func (t *builderTab) removeFilter(gi, fi int) {
	t.q.Groups[gi].Filters = without(t.q.Groups[gi].Filters, fi)
	if len(t.q.Groups[gi].Filters) == 0 {
		t.q.Groups = without(t.q.Groups, gi)
	}
}

// ---- pickers ----

// pick opens a list on the item sel: the one that is set, for a list that changes something.
func (t *builderTab) pick(title string, filter bool, items []pickItem, sel int, onPick func(v any) tea.Cmd) tea.Cmd {
	t.ws.a.push(&pickerDlg{title: title, filter: filter, items: items, sel: sel, onPick: func(it pickItem, _ bool) tea.Cmd { return onPick(it.Value) }})
	return nil
}

// set wraps a picker's answer that changes the query.
func (t *builderTab) set(f func(v string)) func(any) tea.Cmd {
	return func(v any) tea.Cmd { f(v.(string)); t.changed(); return nil }
}

func (t *builderTab) pickTable() tea.Cmd {
	var items []pickItem
	for _, o := range t.ws.sb.objs {
		if o.Kind == db.KindTable || o.Kind == db.KindView || o.Kind == db.KindMatView {
			items = append(items, pickItem{Label: o.Name, Detail: string(o.Kind) + schemaSuffix(o.Schema), Value: o.ObjRef})
		}
	}
	return t.pick("Add a table", true, items, 0, func(v any) tea.Cmd { return t.addTable(v.(db.ObjRef)) })
}

func (t *builderTab) renameTable(i int) tea.Cmd {
	rename := func(v map[string]string) (querybuild.Query, error) { return querybuild.Rename(t.q, i, v["alias"]) }
	t.ws.a.push(newForm("Alias of "+t.q.Tables[i].Name, []formField{{Key: "alias", Label: "Alias", Kind: fText, Value: t.q.Tables[i].Alias}}, func(v map[string]string) tea.Cmd {
		t.q, _ = rename(v)
		t.changed()
		return nil
	}).checked(func(v map[string]string) error { _, err := rename(v); return err }))
	return nil
}

func (t *builderTab) pickJoinKind(i int) tea.Cmd {
	details := map[string]string{"inner": "rows that match on both sides", "left": "every row above, matched or not", "right": "every row of this table, matched or not", "full": "every row of both sides"}
	var items []pickItem
	for _, k := range querybuild.JoinKinds(t.ws.caps.Dialect) {
		items = append(items, pickItem{Label: k, Detail: details[k], Value: k})
	}
	return t.pick("Join "+t.q.Tables[i].Alias, false, items, itemAt(items, orDefault(t.q.Tables[i].Join, "inner")), t.set(func(v string) { t.q.Tables[i].Join = v }))
}

// pickJoin offers the joins foreign keys suggest, and choosing the columns by hand.
func (t *builderTab) pickJoin(i int) tea.Cmd {
	alias, now := t.q.Tables[i].Alias, t.q.Tables[i].On
	setOn := func(on []querybuild.On) { t.q.Tables[i].On = on; t.changed() }
	var items []pickItem
	sel := -1
	for k, on := range querybuild.Suggest(t.q, i, t.infoOf) {
		if slices.Equal(on, now) {
			sel = k
		}
		items = append(items, pickItem{Label: onText(on), Detail: "foreign key", Value: func() tea.Cmd { setOn(on); return nil }})
	}
	if sel < 0 && len(now) > 0 {
		sel = len(items)
		items = append(items, pickItem{Label: onText(now), Detail: "columns you chose", Value: func() tea.Cmd { return nil }})
	}
	pair := func(add bool) func() tea.Cmd {
		return func() tea.Cmd {
			var mine, above []pickItem
			for _, it := range t.columnItems() {
				if c := it.Value.(querybuild.Column); c.Table == alias {
					mine = append(mine, it)
				} else if slices.ContainsFunc(t.q.Tables[:i], func(x querybuild.Table) bool { return x.Alias == c.Table }) {
					above = append(above, it)
				}
			}
			var was querybuild.On // the pair this one takes the place of
			if !add && len(now) > 0 {
				was = now[0]
			}
			return t.pick("Join on which column of "+alias+"?", true, mine, itemAt(mine, querybuild.Column{Table: alias, Name: was.Column}), func(v any) tea.Cmd {
				a := v.(querybuild.Column)
				return t.pick(alias+"."+a.Name+" equals", true, above, itemAt(above, querybuild.Column{Table: was.Ref, Name: was.RefColumn}), func(v any) tea.Cmd {
					b := v.(querybuild.Column)
					on := querybuild.On{Column: a.Name, Ref: b.Table, RefColumn: b.Name}
					if add {
						setOn(append(slices.Clone(t.q.Tables[i].On), on))
					} else {
						setOn([]querybuild.On{on})
					}
					return nil
				})
			})
		}
	}
	items = append(items, pickItem{Label: "Choose columns…", Value: pair(false)})
	if len(now) > 0 {
		items = append(items, pickItem{Label: "Add another pair of columns…", Value: pair(true)})
	}
	items = append(items, pickItem{Label: "Not joined (cross join)", Value: func() tea.Cmd { setOn(nil); return nil }})
	if sel < 0 {
		sel = len(items) - 1
	}
	return t.pick("Join "+alias+" on", false, items, sel, func(v any) tea.Cmd { return v.(func() tea.Cmd)() })
}

func (t *builderTab) columnItems() []pickItem {
	var items []pickItem
	for _, tb := range t.q.Tables {
		for _, c := range t.info[tb.Ref()].Columns {
			items = append(items, pickItem{Label: t.colName(tb.Alias, c.Name, ""), Detail: c.Type, Value: querybuild.Column{Table: tb.Alias, Name: c.Name}})
		}
	}
	return items
}

// pickColumns ticks the plain columns; the rows with a function stay as they are.
func (t *builderTab) pickColumns() tea.Cmd {
	all := t.columnItems()
	items := make([]checkItem, len(all))
	at := func(c querybuild.Column) int {
		return slices.IndexFunc(t.q.Columns, func(x querybuild.Column) bool { return x.Agg == "" && x.Table == c.Table && x.Name == c.Name })
	}
	for i, it := range all {
		items[i] = checkItem{Label: it.Label, Checked: at(it.Value.(querybuild.Column)) >= 0}
	}
	t.ws.a.push(&checklistDlg{title: "Columns to show", items: items, onOK: func(items []checkItem) tea.Cmd {
		for i, it := range items {
			c := all[i].Value.(querybuild.Column)
			switch k := at(c); {
			case it.Checked && k < 0:
				t.q.Columns = append(slices.Clone(t.q.Columns), c)
			case !it.Checked && k >= 0:
				t.q.Columns = without(t.q.Columns, k)
			}
		}
		t.changed()
		return nil
	}})
	return nil
}

// addFunction adds a count of rows or a function of a column to the select list.
func (t *builderTab) addFunction() tea.Cmd {
	return t.pickColumn("Function of which column?", querybuild.Column{}, func(c querybuild.Column) tea.Cmd {
		put := func(agg string) {
			c.Agg = agg
			t.q.Columns = append(slices.Clone(t.q.Columns), c)
			t.changed()
			t.focusOn("c"+strconv.Itoa(len(t.q.Columns)-1), 0)
		}
		if c.Name == "*" {
			put("count")
			return nil
		}
		return t.pick("Function", false, functionItems()[1:], 0, func(v any) tea.Cmd { put(v.(string)); return nil })
	})
}

func functionItems() []pickItem {
	items := []pickItem{{Label: "No function", Value: ""}}
	for _, a := range querybuild.Aggregates {
		items = append(items, pickItem{Label: a, Value: a})
	}
	return items
}

// pickFunction changes the function of a column, a filter or a sorting, or its column. A function stays on another column;
// rows can only be counted.
func (t *builderTab) pickFunction(c querybuild.Column, set func(c querybuild.Column)) tea.Cmd {
	items := functionItems()
	if c.Name == "*" {
		items = []pickItem{{Label: "count", Value: "count"}}
	}
	sel := itemAt(items, c.Agg)
	items = append(items, pickItem{Label: "Another column…", Value: "\x00column"})
	return t.pick("Function", false, items, sel, func(v any) tea.Cmd {
		if v != "\x00column" {
			c.Agg = v.(string)
			set(c)
			t.changed()
			return nil
		}
		return t.pickColumn("Another column", c, func(to querybuild.Column) tea.Cmd {
			switch {
			case to.Name == "*" && c.Name == "*":
				to = c
			case to.Name != "*" && c.Name != "*":
				to.Agg = c.Agg
			}
			set(to)
			t.changed()
			return nil
		})
	})
}

// pickColumn picks one column of any table, or the count of rows; cur is the one that is set.
func (t *builderTab) pickColumn(title string, cur querybuild.Column, onPick func(c querybuild.Column) tea.Cmd) tea.Cmd {
	items := append(t.columnItems(), pickItem{Label: "count of rows", Value: querybuild.Column{Table: t.q.Tables[0].Alias, Name: "*", Agg: "count"}})
	sel := slices.IndexFunc(items, func(it pickItem) bool {
		c := it.Value.(querybuild.Column)
		return c.Name == cur.Name && (c.Table == cur.Table || c.Name == "*")
	})
	return t.pick(title, true, items, max(0, sel), func(v any) tea.Cmd { return onPick(v.(querybuild.Column)) })
}

func (t *builderTab) addFilter(gi int) tea.Cmd {
	return t.pickColumn("Filter column", querybuild.Column{}, func(c querybuild.Column) tea.Cmd {
		t.q.Groups = slices.Clone(t.q.Groups)
		if gi >= len(t.q.Groups) {
			t.q.Groups = append(t.q.Groups, querybuild.Group{})
			gi = len(t.q.Groups) - 1
		}
		g := &t.q.Groups[gi]
		g.Filters = append(slices.Clone(g.Filters), querybuild.Filter{Table: c.Table, Name: c.Name, Agg: c.Agg, Op: "="})
		t.changed()
		fi := len(g.Filters) - 1
		t.focusOn("f"+strconv.Itoa(gi)+"."+strconv.Itoa(fi), 2+boolInt(fi > 0)) // the value
		return nil
	})
}

func (t *builderTab) pickOperator(f *querybuild.Filter) tea.Cmd {
	var items []pickItem
	for _, op := range db.Operators(t.ws.caps.Dialect) {
		items = append(items, pickItem{Label: op, Value: op})
	}
	return t.pick("Filter operator", true, items, itemAt(items, f.Op), t.set(func(op string) { f.Op = op }))
}

func (t *builderTab) addSort() tea.Cmd {
	return t.pickColumn("Sort by", querybuild.Column{}, func(c querybuild.Column) tea.Cmd {
		t.q.Sort = append(slices.Clone(t.q.Sort), querybuild.Sort{Table: c.Table, Name: c.Name, Agg: c.Agg})
		t.changed()
		t.focusOn("s"+strconv.Itoa(len(t.q.Sort)-1), 1)
		return nil
	})
}

// ---- view ----

// split is the height of the rows of controls, the SQL and the results.
func (t *builderTab) split(H, sql int) (list, sqlH, res int) {
	if !t.hideResults && (len(t.res) > 0 || t.running) {
		res = max(4, H*40/100)
	}
	sqlH = clamp(sql+1, 3, max(3, (H-res)*45/100))
	return max(1, H-res-sqlH), sqlH, res
}

func (t *builderTab) View(th Theme, W, H int) string {
	sql := t.sqlView(th, W)
	list, sqlH, res := t.split(H, len(sql))
	t.listH = list
	lines := t.listView(th, W, list)
	shown := sql[:min(len(sql), sqlH-1)]
	if cut := len(sql) - len(shown); cut > 0 {
		shown = append(slices.Clone(shown[:len(shown)-1]), th.Dim.Render("  … "+plural(cut+1, "more line")+"  ")+th.chips("M-s", "all"))
	}
	lines = append(lines, t.sqlBar(th, W))
	lines = append(lines, padLines(shown, W, sqlH-1)...)
	t.resY = 0
	if res > 0 {
		t.resY = len(lines)
		lines = append(lines, t.resultsView(th, W, res-1))
	}
	return strings.Join(lines, "\n")
}

// sqlBar separates the controls from the SQL, like the run bar under the editor.
func (t *builderTab) sqlBar(th Theme, W int) string {
	left := th.chips(t.editorKey("run_current"), "run", "M-e", "open in editor")
	right := th.Dim.Render(" edits there do not come back ")
	switch {
	case t.running:
		right = " " + th.Warn.Render("⏳ running") + " "
	case W < width(left)+width(right)+4:
		right = ""
	}
	gap := W - width(left) - width(right) - 1
	if gap < 1 {
		return fit(left, W)
	}
	return left + " " + th.Border.Render(strings.Repeat("─", gap)) + right
}

// sqlView is the warnings and the statement, or what is missing in it.
func (t *builderTab) sqlView(th Theme, W int) []string {
	var out []string
	if t.err != "" {
		for _, l := range wordWrap(t.err, W-4) {
			out = append(out, "  "+th.Dim.Render(l))
		}
		return out
	}
	for _, w := range t.warn {
		for i, l := range wordWrap(w, W-4) {
			out = append(out, map[bool]string{true: th.Warn.Render("⚠ "), false: "  "}[i == 0]+th.Warn.Render(l))
		}
	}
	lines := sqlLines(t.sql)
	for i, k := range lexLines(t.ws.caps.Dialect, lines) {
		out = append(out, "  "+highlight(th, lines[i], k))
	}
	return out
}

// fitCells marks the lists and shortens the longest buttons until the row has room for all its controls: one past the
// edge would take keys unseen. Text fields keep 12 cells and use what is left.
// shortcut: a button keeps 10 cells, so a pane under some 45 columns can still cut the last control.
func fitCells(cells []bCell, W int) []bCell {
	cells, ws, room := slices.Clone(cells), make([]int, len(cells)), W
	for i, c := range cells {
		c.text = oneLine(c.text)
		cells[i].text = c.text
		if c.set != nil {
			room -= 13
			continue
		}
		ws[i] = width(c.text)
		room -= ws[i] + 3 + 2*boolInt(c.menu)
	}
	for ; room < 0; room++ {
		i := slices.Index(ws, slices.Max(ws))
		if ws[i] <= 10 {
			break
		}
		ws[i]--
	}
	for i := range cells {
		if c := &cells[i]; c.set == nil {
			if c.text = cutMiddle(c.text, ws[i]); c.menu {
				c.text += " ▾"
			}
		}
	}
	return cells
}

func (t *builderTab) listView(th Theme, W, H int) []string {
	rows := t.rows()
	t.current(rows)
	if t.row < t.top+1 { // with the heading above it
		t.top = max(0, t.row-1)
	}
	if t.row >= t.top+H {
		t.top = t.row - H + 1
	}
	t.top = clamp(t.top, 0, max(0, len(rows)-H))
	t.hits = t.hits[:0]
	active := !t.ws.focusSB && !(t.focusResults && !t.hideResults)
	var out []string
	for i := t.top; i < min(len(rows), t.top+H); i++ {
		r := rows[i]
		if len(r.cells) == 0 {
			out = append(out, fit(" "+th.Section.Render(r.lead), W))
			continue
		}
		mark := "  "
		if active && i == t.row {
			mark = th.Accent.Render("▸") + " "
		}
		line, x := mark+th.Dim.Render(r.lead), 2+width(r.lead)
		cells := fitCells(r.cells, W-x)
		for ci, c := range cells {
			focused := active && i == t.row && ci == t.cell
			var s string
			switch {
			case c.set != nil:
				w := max(8, W-x-1)
				switch {
				case focused:
					s = t.edit.View(w, th, true)
				case c.text == "":
					s = th.Dim.Render(fit(c.hint, w))
				default:
					s = fit(c.text, w)
				}
			case focused: // bracketed as well: visible without colour
				s = th.SelCell.Render("[" + c.text + "]")
			default:
				s = th.TabIdle.Render(" " + c.text + " ")
			}
			t.hits = append(t.hits, bHit{y: i - t.top, x0: x, x1: x + width(s), row: i, cell: ci})
			line += s + " "
			x += width(s) + 1
		}
		out = append(out, fit(line, W))
	}
	return padLines(out, W, H)
}

// click focuses what is under (x, y) and presses it.
func (t *builderTab) click(x, y int, double bool) tea.Cmd {
	if t.resY > 0 && y >= t.resY {
		t.focusResults = len(t.res) > 0
		return t.clickResults(x, y-t.resY, double)
	}
	t.focusResults = false
	for _, h := range t.hits {
		if h.y == y && x >= h.x0 && x < h.x1 {
			t.row, t.cell = h.row, h.cell
			if _, c := t.current(t.rows()); c.act != nil {
				return c.act()
			}
			return nil
		}
	}
	return nil
}

func (t *builderTab) Hint(th Theme) string {
	if t.focusResults && len(t.res) > 0 && !t.hideResults {
		return strings.Replace(resultHint(th, t.ws.a.d.Keys, t.curResult()), "editor", "builder", 1)
	}
	if t.ws.a.w < 120 { // the whole line would not fit the frame and be left out
		return th.chips("↵", "choose", "M-d", "remove", "M-s", "sql")
	}
	return th.chips("↵", "choose", "Tab", "next", "M-n", "add", "M-d", "remove", "M-↑↓", "move", "M-s", "sql")
}
