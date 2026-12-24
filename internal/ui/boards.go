package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/board"
	"manydb/internal/db"
)

// addToBoard saves the charted result as a one-panel board.
func (w *Workspace) addToBoard(rv *resultView) tea.Cmd {
	spec, _ := db.ParseChart(rv.stmt)
	if spec.Kind == "" {
		spec.Kind = "bar"
	}
	if err := board.CheckReads(w.caps.Lexer(), board.FromChart("chart", rv.stmt, spec).Panels...); err != nil {
		return w.a.fail(err)
	}
	w.a.push(newForm("Add to Metrics Board", []formField{{Key: "name", Label: "Board name", Kind: fText}}, func(v map[string]string) tea.Cmd {
		name := strings.TrimSpace(v["name"])
		if name == "" {
			return w.a.fail(fmt.Errorf("a board needs a name"))
		}
		nb := board.FromChart(name, rv.stmt, spec)
		return w.a.boardDo(name, nb.Save, func() tea.Cmd { return w.a.did("saved board %s: open it with the metrics key", name) })
	}))
	return nil
}

// boardDo changes the board files, off the UI loop: some are in shared folders.
func (a *App) boardDo(name string, work func() error, done func() tea.Cmd) tea.Cmd {
	return a.offWrite("boards", "the board "+name, work, func(err error) tea.Cmd {
		if err != nil {
			return a.fail(err)
		}
		return done()
	})
}

func (w *Workspace) duplicateBoard(b board.Board, done func() tea.Cmd) tea.Cmd {
	if b.Err != nil {
		return w.a.fail(b.Err)
	}
	nb := b
	nb.Path, nb.Shared = "", false
	return w.a.boardDo(b.OwnName()+" copy", func() error {
		for n := 1; ; n++ {
			nb.Name = b.OwnName() + " copy"
			if n > 1 {
				nb.Name += " " + strconv.Itoa(n)
			}
			if err := nb.Save(); err == nil || n > 20 || !strings.Contains(err.Error(), "already exists") {
				return err
			}
		}
	}, func() tea.Cmd {
		return tea.Batch(done(), w.a.did("duplicated as %s", nb.Name))
	})
}

func (w *Workspace) metricsAction() tea.Cmd {
	p := &pickerDlg{title: "Metrics boards", hint: "Enter: open   n: new   e: rename   d: duplicate   x: delete   p: publish   Esc: close",
		empty: "loading…"}
	fill := func(bs []board.Board) {
		p.items, p.empty = nil, "no boards in "+board.Dir()+": press n to make one"
		for _, b := range bs {
			detail := plural(len(b.Panels), "panel") + ", " + plural(len(b.Vars), "variable")
			if b.Shared {
				detail += ", shared"
			}
			if b.Err != nil {
				detail = "error: " + b.Err.Error()
			}
			p.items = append(p.items, pickItem{Label: b.Name, Detail: detail, Value: b})
		}
		p.sel = clamp(p.sel, 0, max(0, len(p.items)-1))
	}
	rebuild := func() tea.Cmd {
		var bs []board.Board
		return w.a.offLoop("boards", func() (err error) { bs, err = board.List(); return err }, func(err error) tea.Cmd {
			if err != nil {
				p.empty = err.Error()
				return w.a.fail(err)
			}
			fill(bs)
			return nil
		})
	}
	pick := func(f func(b board.Board) tea.Cmd) func(pickItem, bool) tea.Cmd {
		return func(it pickItem, ok bool) tea.Cmd {
			if !ok {
				return nil
			}
			return f(it.Value.(board.Board))
		}
	}
	del := pick(func(b board.Board) tea.Cmd { return w.deleteBoard(b, rebuild) })
	p.keys = map[string]func(pickItem, bool) tea.Cmd{
		"n":      func(pickItem, bool) tea.Cmd { return w.newBoard(rebuild) },
		"e":      pick(func(b board.Board) tea.Cmd { return w.renameBoard(b, rebuild) }),
		"d":      pick(func(b board.Board) tea.Cmd { return w.duplicateBoard(b, rebuild) }),
		"x":      del,
		"p":      pick(w.publishBoard),
		"delete": del,
	}
	p.onPick = func(it pickItem, _ bool) tea.Cmd {
		b := it.Value.(board.Board)
		if b.Err != nil {
			return w.a.fail(b.Err)
		}
		return w.openBoard(b)
	}
	w.a.push(p)
	return rebuild()
}

// newBoard asks for a name and a first panel.
func (w *Workspace) newBoard(done func() tea.Cmd) tea.Cmd {
	f := newForm("New metrics board", []formField{
		{Key: "name", Label: "Board name", Kind: fText},
		{Key: "title", Label: "First panel title", Kind: fText},
		{Key: "kind", Label: "Panel kind", Kind: fChoice, Options: []string{"number", "table", "bar", "line", "input", "dropdown", "exporter", "button", "import"}, Value: "table"},
		{Key: "target", Label: "Runs panel", Kind: fText, Hint: "title of the panel the button runs", Show: func(v map[string]string) bool { return v["kind"] == "button" }},
		{Key: "table", Label: "Import into table", Kind: fText, Show: func(v map[string]string) bool { return v["kind"] == "import" }},
		{Key: "var", Label: "Variable", Kind: fText, Hint: "name of the $var it sets", Show: func(v map[string]string) bool { return v["kind"] == "input" || v["kind"] == "dropdown" }},
		{Key: "options", Label: "Options", Kind: fText, Hint: "a, b, c  (empty: first column of the query)", Show: func(v map[string]string) bool { return v["kind"] == "dropdown" }},
		{Key: "default", Label: "Default", Kind: fText, Show: func(v map[string]string) bool { return v["kind"] == "input" || v["kind"] == "dropdown" }},
		{Key: "format", Label: "Export format", Kind: fChoice, Options: []string{"csv", "json", "sql", "excel"}, Value: "csv", Show: func(v map[string]string) bool { return v["kind"] == "exporter" }},
		{Key: "query", Label: "Read-only query", Kind: fText, Show: func(v map[string]string) bool { k := v["kind"]; return k != "input" && k != "button" && k != "import" }},
		{Key: "refresh_on", Label: "Refresh on", Kind: fText, Hint: "optional: title of a panel whose run re-runs this one"},
		{Key: "chart", Label: "Chart columns", Kind: fText, Hint: "x: a, y: b, c", Show: func(v map[string]string) bool { return v["kind"] == "bar" || v["kind"] == "line" }},
	}, func(v map[string]string) tea.Cmd {
		p := board.Panel{Title: strings.TrimSpace(v["title"]), Kind: v["kind"], Query: strings.TrimSpace(v["query"]), Chart: strings.TrimSpace(v["chart"]), RefreshOn: strings.TrimSpace(v["refresh_on"])}
		switch v["kind"] {
		case "button":
			p.Query, p.Target = "", strings.TrimSpace(v["target"])
		case "import":
			p.Query, p.Table = "", strings.TrimSpace(v["table"])
		case "input", "dropdown":
			p.Var, p.Default, p.Options = strings.TrimSpace(v["var"]), v["default"], splitList(v["options"])
		case "exporter":
			p.Format = v["format"]
		}
		nb := board.Board{Name: strings.TrimSpace(v["name"]), Panels: []board.Panel{p}}
		return w.a.boardDo(nb.Name, nb.Save, func() tea.Cmd { return tea.Batch(done(), w.a.did("created board %s", nb.Name)) })
	})
	f.validate = func(v map[string]string) error {
		k, q := v["kind"], strings.TrimSpace(v["query"])
		if strings.TrimSpace(v["name"]) == "" || strings.TrimSpace(v["title"]) == "" {
			return fmt.Errorf("name and panel title are required")
		}
		switch {
		case (k == "input" || k == "dropdown") && strings.TrimSpace(v["var"]) == "":
			return fmt.Errorf("name the variable this panel sets")
		case k == "button" && strings.TrimSpace(v["target"]) == "":
			return fmt.Errorf("name the panel the button runs")
		case k == "import" && strings.TrimSpace(v["table"]) == "":
			return fmt.Errorf("name the table to import into")
		case k == "button", k == "import":
		case k == "input", k == "dropdown" && (q != "" || strings.TrimSpace(v["options"]) != ""):
		case q == "":
			return fmt.Errorf("a read-only query is required")
		}
		return board.CheckReads(w.caps.Lexer(), board.Panel{Title: strings.TrimSpace(v["title"]), Kind: k, Query: q, Options: splitList(v["options"])})
	}
	w.a.push(f)
	return nil
}

// renameBoard saves the board under the new name, then removes the old file.
func (w *Workspace) renameBoard(b board.Board, done func() tea.Cmd) tea.Cmd {
	if b.Err != nil {
		return w.a.fail(b.Err)
	}
	if b.Shared {
		return w.a.fail(board.ErrShared)
	}
	w.a.push(newForm("Rename board "+b.Name, []formField{{Key: "name", Label: "New name", Kind: fText, Value: b.Name}}, func(v map[string]string) tea.Cmd {
		name := strings.TrimSpace(v["name"])
		if name == "" || name == b.Name {
			return nil
		}
		nb := b
		nb.Name, nb.Path = name, ""
		return w.a.boardDo(name, func() error {
			if err := nb.Save(); err != nil {
				return err
			}
			return removeBoardFile(b.Path)
		}, func() tea.Cmd { return tea.Batch(done(), w.a.did("renamed to %s", name)) })
	}))
	return nil
}

func (w *Workspace) deleteBoard(b board.Board, done func() tea.Cmd) tea.Cmd {
	if b.Shared {
		return w.a.fail(board.ErrShared)
	}
	f := newForm("Delete board "+b.Name+"?", []formField{
		{Kind: fLabel, Value: "This removes " + b.Path + "."},
		{Key: "confirm", Label: "Type its name", Kind: fText},
	}, func(map[string]string) tea.Cmd {
		return w.a.boardDo(b.Name, func() error { return removeBoardFile(b.Path) }, func() tea.Cmd { return tea.Batch(done(), w.a.did("deleted board %s", b.Name)) })
	})
	f.validate = func(v map[string]string) error {
		if v["confirm"] != b.Name {
			return fmt.Errorf("type “%s” to confirm", b.Name)
		}
		return nil
	}
	f.submit = "Enter: delete"
	w.a.push(f)
	return nil
}

// removeBoardFile deletes a board file, but only inside the boards folder.
func removeBoardFile(path string) error {
	if rel, err := filepath.Rel(board.Dir(), path); path == "" || err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("%q is not a board file", path)
	}
	return os.Remove(path)
}

type boardView struct {
	w       *Workspace
	b       board.Board
	vals    map[string]string
	res     map[string]board.PanelResult // by panel title
	sel     int                          // the highlighted panel (tab / shift+tab move it)
	running bool
	since   time.Time          // when the run on its way began
	stop    context.CancelFunc // cancels it, on the server too
	queued  func() tea.Cmd     // a run asked for while one was running: it starts when that one ends
	closed  bool
	at      time.Time
	failure string // why the board could not run at all
}

func (w *Workspace) openBoard(b board.Board) tea.Cmd {
	v := &boardView{w: w, b: b, vals: map[string]string{}, res: map[string]board.PanelResult{}}
	for _, x := range b.Vars {
		v.vals[x.Name] = x.Default
	}
	for _, p := range b.Panels { // input and dropdown panels declare their own variable
		if _, dup := v.vals[p.Var]; p.Var != "" && !dup {
			v.vals[p.Var] = p.Default
		}
	}
	d := &paneDlg{title: "Board " + b.Name, hint: "Tab: panel   Enter: run / click / edit   r: run all   v: variables   e: errors   Esc: close", onClose: v.close}
	d.lines, d.focus, d.scrolled, d.pick = v.lines, v.focus, v.scrolled, v.pick
	step := func(d int) func() tea.Cmd {
		return func() tea.Cmd {
			if n := len(b.Panels); n > 0 {
				v.sel = (v.sel + d + n) % n
			}
			return nil
		}
	}
	d.keys = map[string]func() tea.Cmd{
		"r":         v.run,
		"tab":       step(1),
		"shift+tab": step(-1),
		"enter":     v.activate,
		"v":         v.variablesForm,
		"e":         v.showErrors,
	}
	w.a.push(d)
	return tea.Batch(v.run(), v.tick())
}

// close: nobody waits for what still runs any more, so the server need not go on with it.
func (v *boardView) close() {
	v.closed = true
	if v.stop != nil {
		v.stop()
	}
}

// begin marks a run as on its way and gives it a context that ends with the board, or after a minute.
func (v *boardView) begin() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	v.running, v.since, v.stop = true, time.Now(), cancel
	return ctx, cancel
}

// session is where the board runs: the workspace's, or the open connection the board names.
func (v *boardView) session() db.Session {
	b := v.b
	if b.Connection == "" || b.Connection == v.w.conn.Name {
		return v.sessionOf(v.w)
	}
	for _, o := range v.w.a.wss {
		if o.conn.Name == b.Connection && !o.closed {
			return v.sessionOf(o)
		}
	}
	v.failure = fmt.Sprintf("connection %q is not open: connect to it first (this board runs there)", b.Connection)
	return nil
}

// sessionOf is w's session, nil while a script holds it in another database: the panels would show the numbers of that one.
func (v *boardView) sessionOf(w *Workspace) db.Session {
	if err := w.elsewhere(); err != nil {
		v.failure = err.Error()
		return nil
	}
	return w.sess
}

func (v *boardView) valsCopy() map[string]string {
	vals := map[string]string{}
	for k, x := range v.vals {
		vals[k] = x
	}
	return vals
}

// run executes every panel; the board refreshes itself every refresh_secs.
func (v *boardView) run() tea.Cmd {
	if v.closed {
		return nil
	}
	if v.running {
		v.queued = v.run // rerun with the newest variables once this one is done
		return nil
	}
	v.failure = ""
	sess := v.session()
	if sess == nil {
		return nil
	}
	b, vals := v.b, v.valsCopy()
	ctx, cancel := v.begin()
	return liveCmd(func() func() tea.Cmd {
		defer cancel()
		res := board.Run(ctx, sess, b, vals, 100)
		return func() tea.Cmd {
			v.running, v.at = false, time.Now()
			v.res = map[string]board.PanelResult{}
			for _, r := range res {
				v.res[r.Panel.Title] = r
			}
			return v.next()
		}
	})
}

// next starts the run that was asked for while the last one was busy.
func (v *boardView) next() tea.Cmd {
	q := v.queued
	v.queued = nil
	if q == nil || v.closed {
		return nil
	}
	return q()
}

// tick re-arms itself every refresh_secs for as long as the board is open, whatever else runs: a
// tick that finds a run in flight skips its work instead of ending the chain.
func (v *boardView) tick() tea.Cmd {
	if v.closed || v.b.RefreshSecs <= 0 || v.w.a.d.NoTimers {
		return nil
	}
	return tea.Tick(time.Duration(v.b.RefreshSecs)*time.Second, func(time.Time) tea.Msg {
		return liveMsg{func() tea.Cmd {
			if v.closed {
				return nil
			}
			if v.running {
				return v.tick()
			}
			return tea.Batch(v.run(), v.tick())
		}}
	})
}

func (v *boardView) panel(title string) (board.Panel, bool) {
	for _, p := range v.b.Panels {
		if p.Title == title {
			return p, true
		}
	}
	return board.Panel{}, false
}

// cascade is seeds plus every panel that refreshes on one of them (refresh_on), transitively, each once.
func (v *boardView) cascade(seeds ...board.Panel) []board.Panel {
	seen := map[string]bool{}
	var out []board.Panel
	for q := seeds; len(q) > 0; q = q[1:] {
		p := q[0]
		if seen[p.Title] {
			continue
		}
		seen[p.Title] = true
		out = append(out, p)
		q = append(q, board.Dependents(v.b, p.Title)...)
	}
	return out
}

// activate is Enter on the highlighted panel: a button runs its target, an import opens the import wizard, any other panel runs again.
func (v *boardView) activate() tea.Cmd {
	if v.sel >= len(v.b.Panels) {
		return nil
	}
	p := v.b.Panels[v.sel]
	switch p.Kind {
	case "import":
		if c := v.b.Connection; c != "" && c != v.w.conn.Name {
			return v.w.a.say("this board runs on %s, but import writes into %s: open the board from %s", c, v.w.conn.Name, c)
		}
		ref := db.ObjRef{Schema: v.w.sess.CurrentSchema(), Name: p.Table, Kind: db.KindTable}
		if s, n, ok := strings.Cut(p.Table, "."); ok {
			ref.Schema, ref.Name = s, n
		}
		if ref.Name == "" {
			return v.w.a.say("the import panel %q names no table", p.Title)
		}
		return v.w.importWizard(ref, true)
	case "input":
		return v.activateInput(p)
	case "dropdown":
		return v.activateDropdown(p)
	case "exporter":
		return v.activateExporter(p)
	case "button":
		target, ok := v.panel(p.Target)
		if !ok {
			return v.w.a.say("button %q has no target panel %q", p.Title, p.Target)
		}
		return v.runPanels(append(v.cascade(target), v.cascade(board.Dependents(v.b, p.Title)...)...))
	}
	return v.runPanels(v.cascade(p))
}

// runPanels runs the given panels one by one (board.RunPanel) and replaces their results.
func (v *boardView) runPanels(ps []board.Panel) tea.Cmd {
	if v.closed {
		return nil
	}
	if v.running {
		v.queued = func() tea.Cmd { return v.runPanels(ps) }
		return nil
	}
	sess := v.session()
	if sess == nil {
		return nil
	}
	b, vals := v.b, v.valsCopy()
	ctx, cancel := v.begin()
	return liveCmd(func() func() tea.Cmd {
		defer cancel()
		seen := map[string]bool{}
		var out []board.PanelResult
		for _, p := range ps {
			if seen[p.Title] || interactivePanel(p.Kind) {
				continue
			}
			seen[p.Title] = true
			out = append(out, board.RunPanel(ctx, sess, b, p, vals, 100))
		}
		return func() tea.Cmd {
			v.running, v.at = false, time.Now()
			for _, r := range out {
				v.res[r.Panel.Title] = r
			}
			return v.next()
		}
	})
}

const tileH = 8

// boardCols is how many panels stand side by side at text width W.
func boardCols(W int) int {
	if W >= 100 {
		return 2
	}
	return 1
}

// rowLines are the lines of a row of panels in what lines draws; the first row takes the head with it.
func rowLines(row int) (from, to int) {
	from = 2 + row*(tileH+2)
	if to = from + tileH + 2; row == 0 {
		from = 0
	}
	return from, to
}

// focus is where the highlighted panel is drawn.
func (v *boardView) focus(W int) (from, to int) { return rowLines(v.sel / boardCols(W)) }

// pick moves the highlight to the panel drawn there.
func (v *boardView) pick(W, x, y int) bool {
	if v.failure != "" { // no panels on screen
		return false
	}
	cols := boardCols(W)
	for i := range v.b.Panels {
		from, to := rowLines(i / cols)
		if tw := W / cols; y >= from && y < to && x >= i%cols*tw && x < (i%cols+1)*tw-1 {
			v.sel = i
			return true
		}
	}
	return false
}

// scrolled moves the highlight, which Enter acts on, to the nearest panel that is wholly on the screen, or, in a low
// window, to the one that shows most below its title.
func (v *boardView) scrolled(W, top, vis int) {
	cols, n := boardCols(W), len(v.b.Panels)
	if n == 0 {
		return
	}
	at, best, seen := v.sel/cols, 0, -1
	for row := 0; row*cols < n; row++ {
		_, to := rowLines(row)
		title := to - tileH - 2
		s := min(to, top+vis) - max(title, top)
		if title >= top && s > 0 {
			s += tileH + 2 // it carries the mark
		}
		if s > seen || s == seen && max(row-at, at-row) < max(best-at, at-best) {
			best, seen = row, s
		}
	}
	v.sel = min(best*cols+v.sel%cols, n-1)
}

func (v *boardView) lines(th Theme, W int) []string {
	state := "running…"
	if s := int(time.Since(v.since).Seconds()); v.running && s >= 2 {
		state = fmt.Sprintf("running for %d s…", s)
	}
	if !v.at.IsZero() { // the numbers on screen are from then
		if at := "updated " + v.at.Format("15:04:05"); v.running {
			state = at + " · " + state
		} else {
			state = at
		}
	}
	if v.b.RefreshSecs > 0 {
		state += fmt.Sprintf(" · refresh every %ds", v.b.RefreshSecs)
	}
	if n := v.errorCount(); n > 0 {
		state += fmt.Sprintf(" · %s (e: list)", plural(n, "error"))
	}
	head := th.Dim.Render(" " + state)
	for _, x := range v.b.Vars {
		head += "  " + th.Accent.Render(x.Name+"=") + v.vals[x.Name]
	}
	out := []string{head, ""}
	if v.failure != "" {
		return append(out, th.Err.Render("  "+v.failure))
	}
	cols := boardCols(W)
	tw := W / cols
	ps := v.b.Panels
	for i := 0; i < len(ps); i += cols {
		var tiles [][]string
		for j := i; j < min(i+cols, len(ps)); j++ {
			r, ran := v.res[ps[j].Title]
			if !ran {
				r = board.PanelResult{Panel: ps[j]}
			}
			if ps[j].Var != "" { // input / dropdown tiles show the current value
				r.Number = v.vals[ps[j].Var]
			}
			tiles = append(tiles, tile(th, &r, tw-1, j == v.sel))
		}
		for l := 0; l < tileH+2; l++ {
			var row []string
			for _, t := range tiles {
				row = append(row, t[l])
			}
			out = append(out, strings.Join(row, " "))
		}
	}
	if len(ps) == 0 {
		out = append(out, th.Dim.Render("  this board has no panels"))
	}
	return out
}

// tile draws one panel as a framed box of tw cells and tileH content lines; sel highlights the title.
func tile(th Theme, r *board.PanelResult, tw int, sel bool) []string {
	iw := max(1, tw-2) // a very narrow pane must not make the border repeat counts negative
	var body []string
	centered := func(s string) []string {
		return []string{"", "", strings.Repeat(" ", max(0, (iw-width(s))/2)) + th.Accent.Bold(true).Render(s)}
	}
	switch {
	case r.Panel.Kind == "button":
		body = centered("[ ↵ ] run " + r.Panel.Target)
	case r.Panel.Kind == "import":
		body = centered("[ ↵ ] import into " + r.Panel.Table)
	case r.Panel.Kind == "input" || r.Panel.Kind == "dropdown":
		body = append(centered("$"+r.Panel.Var+" = "+oneLine(r.Number)), "", th.Dim.Render(fit("  ↵ "+map[string]string{"input": "edit", "dropdown": "pick"}[r.Panel.Kind], iw)))
	case r.Panel.Kind == "exporter":
		body = centered("[ ↵ ] export " + orDefault(r.Panel.Format, "csv"))
	case r.Err != nil:
		body = wordWrap(r.Err.Error(), iw)
		for i := range body {
			body[i] = th.Err.Render(body[i])
		}
	case r.Result == nil:
		body = []string{"", th.Dim.Render("  not run yet")}
	case r.Panel.Kind == "number":
		body = centered(orDefault(r.Number, "–"))
	case r.Panel.Kind == "bar" || r.Panel.Kind == "line":
		rv := &resultView{raw: r.Result, stmt: "-- " + r.Panel.Kind + "chart " + r.Panel.Chart}
		body = chartLines(th, rv, "", iw, tileH+1)[1:] // drop the header meant for the results pane
	default:
		cw := max(4, iw/max(1, len(r.Result.Columns))-1)
		var hd []string
		for _, c := range r.Result.Columns {
			hd = append(hd, fit(oneLine(c.Name), cw))
		}
		body = []string{th.Dim.Render(strings.Join(hd, " "))}
		for _, row := range r.Result.Rows {
			var cs []string
			for _, c := range row {
				cs = append(cs, fit(oneLine(plain(c)), cw))
			}
			body = append(body, strings.Join(cs, " "))
		}
		if len(r.Result.Rows) == 0 {
			body = append(body, th.Dim.Render(fit("no rows", iw)))
		}
	}
	mark := " "
	if sel {
		mark = "▸"
	}
	title := fit(mark+r.Panel.Title+" ", max(1, iw-1))
	b := th.Border
	ts := th.Section
	if sel {
		ts = th.Accent.Bold(true)
	}
	out := []string{b.Render("┌─") + ts.Render(title) + b.Render(strings.Repeat("─", max(0, iw-1-width(title)))+"┐")}
	for _, l := range padLines(body, iw, tileH) {
		out = append(out, b.Render("│")+l+b.Render("│"))
	}
	return append(out, b.Render("└"+strings.Repeat("─", iw)+"┘"))
}
