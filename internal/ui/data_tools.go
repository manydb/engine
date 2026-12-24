// data_tools.go: Data tools: schema diff, data diff, bulk update and fake data.

package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/tools"
)

// maxFakeRows caps the fake data generator, like the web UI.
const maxFakeRows = 5000

// toolValue reads a typed value: NULL is SQL NULL, "=expr" is a free expression, anything else a literal.
func toolValue(s string) any {
	switch {
	case s == "NULL":
		return db.Null
	case strings.HasPrefix(s, "="):
		return db.Expr(strings.TrimSpace(s[1:]))
	}
	return s
}

// checkExpr refuses an =expr value that could carry a second statement.
// shortcut: local copy until db.CheckExpr exists; it is a token check, not a parser.
func checkExpr(e string) error { return db.CheckExpr(e) }

// schemaDiff compares a schema of this connection with a schema of this or another connection and writes
// the statements that turn the first into the second into a new editor tab (nothing is sent).
func (w *Workspace) schemaDiff() tea.Cmd {
	if no, ok := w.refused("schema_diff"); ok {
		return no
	}
	others := []string{"this connection"}
	for _, c := range w.a.d.Conns {
		if c.Name != w.conn.Name && tools.SQLFamily(c.Driver) == tools.SQLFamily(w.conn.Driver) { // same dialect only
			others = append(others, c.Name)
		}
	}
	hasSchemas := func(map[string]string) bool { return w.caps.Schemas }
	w.a.push(newForm("Schema diff: turn FROM into TO", []formField{
		{Key: "from", Label: "FROM schema (the SQL runs here)", Kind: fText, Value: w.sess.CurrentSchema(), Show: hasSchemas},
		{Key: "with", Label: "TO is in", Kind: fChoice, Options: others, Value: others[0]},
		{Key: "to", Label: "TO schema", Kind: fText, Hint: "empty: that connection's current schema", Show: hasSchemas},
		{Key: "drops", Label: "Include DROP TABLE for tables missing in TO", Kind: fBool, Hint: "off: comments in the tab; migration files leave those tables alone"},
		{Key: "as", Label: "Write", Kind: fChoice, Options: []string{asTab, asMigration}, Value: asTab, Hint: "migration files: an up and a down script, previewed first"},
	}, func(v map[string]string) tea.Cmd {
		from, to, with := strings.TrimSpace(v["from"]), strings.TrimSpace(v["to"]), v["with"]
		withDrops := v["drops"] == "true"
		if with == others[0] && (from == to || !w.caps.Schemas) {
			return w.a.fail(fmt.Errorf("pick a schema or a connection to compare with"))
		}
		connect, byName := w.a.d.Connect, w.a.connByName
		var text string
		var nstmts, ndrops int
		var mig *tools.Migration
		var left tools.NotPlanned
		var same string
		return w.job("schema diff", func(ctx context.Context, sess db.Session, report func(func() tea.Cmd)) error {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			prog := func(side string) func(done, total int) {
				return func(done, total int) {
					report(func() tea.Cmd { return w.a.say("schema diff: reading %s, table %d of %d", side, done+1, total) })
				}
			}
			other := sess
			if with != others[0] {
				c, _ := byName(with)
				o, err := connect(ctx, c)
				if err != nil {
					return err
				}
				defer o.Close()
				other = o.Sess
				if other.Caps().Editor != "sql" || other.Caps().Dialect != sess.Caps().Dialect {
					return fmt.Errorf("%s is not the same SQL dialect as %s", with, w.conn.Name)
				}
				if to == "" {
					to = other.CurrentSchema()
				}
			}
			slow := func(err error) error {
				if errors.Is(err, context.DeadlineExceeded) {
					return fmt.Errorf("timed out after 10 minutes reading the schemas")
				}
				return err
			}
			a, err := tools.ReadSchema(ctx, sess, from, prog("FROM"))
			if err != nil {
				return slow(err)
			}
			b, err := tools.ReadSchema(ctx, other, to, prog("TO"))
			if err != nil {
				return slow(err)
			}
			same = tools.SameText(a, b)
			if v["as"] == asMigration {
				mig, err = tools.Migrate(a, b, sess.PlanTable, tools.MigrationOptions{Dialect: sess.Caps().Dialect, Drops: withDrops})
				return err
			}
			keep, drops, err := tools.Compare(a, b, sess.PlanTable, sess.Caps().Dialect)
			if err != nil && (!errors.As(err, &left) || len(keep)+len(drops) == 0) {
				return err
			}
			text, nstmts, ndrops = schemaDiffText(keep, drops, withDrops, left), len(keep), len(drops)
			if withDrops {
				nstmts += ndrops
			}
			return nil
		}, func() (string, tea.Cmd) {
			if mig != nil && !mig.Empty() {
				return "schema diff: check both scripts, then save them", w.previewMigration(mig)
			}
			if mig != nil && len(mig.Kept) > 0 {
				return "nothing to migrate: only " + strings.Join(mig.Kept, ", ") + " would go, and dropping tables is off", nil
			}
			if nstmts == 0 && ndrops == 0 {
				w.a.push(&textViewDlg{title: "Schema diff", lines: []string{same}})
				return "the schemas are the same", nil
			}
			said := fmt.Sprintf("schema diff: %s written to a new editor tab", plural(nstmts+ndrops, "statement"))
			if len(left) > 0 {
				said += "; not all could be planned, see its first lines"
			}
			return said, w.newQueryTab(text)
		})
	}))
	return nil
}

const (
	asTab       = "editor tab"
	asMigration = "migration files"
)

// previewMigration shows both scripts with their marks; s asks where to save them.
func (w *Workspace) previewMigration(m *tools.Migration) tea.Cmd {
	head := func(name string, steps []tools.Step) string {
		s := "==== " + name + " script: " + plural(len(steps), "statement")
		if sum := tools.Summary(steps); sum != "" {
			s += "; " + sum
		}
		return s + " ===="
	}
	lines := append([]string{head("up", m.Up)}, sqlLines(m.Text(false))...)
	lines = append(append(lines, "", head("down", m.Down)), sqlLines(m.Text(true))...)
	w.a.push(&textViewDlg{title: "Migration files", lines: lines, actions: []viewAction{
		{Key: "s", Label: "s: save files…", Do: func() tea.Cmd { return w.saveMigration(m) }},
	}})
	return nil
}

func (w *Workspace) saveMigration(m *tools.Migration) tea.Cmd {
	dir := config.MigrationsDirFor(w.a.d.Cfg.General.MigrationsDir, w.conn.Name)
	style := ""
	return w.a.offLoop("", func() error { style = tools.MigrationStyle(dir); return nil }, func(error) tea.Cmd {
		w.askMigration(m, dir, style)
		return nil
	})
}

func (w *Workspace) askMigration(m *tools.Migration, dir, style string) {
	f := newForm("Save migration files", []formField{
		{Key: "dir", Label: "Folder", Kind: fText, Value: dir, Hint: "created when missing; files already there are never replaced"},
		{Key: "name", Label: "Name", Kind: fText, Value: "schema_diff"},
		{Key: "style", Label: "Numbering", Kind: fChoice, Options: []string{tools.Numbered, tools.Timestamped}, Value: style, Hint: "continues after the last file in the folder"},
	}, func(v map[string]string) tea.Cmd {
		var up, down string
		dir := config.ExpandFolder(v["dir"])
		return w.a.offWrite(dir, "the migration files", func() (err error) {
			up, down, err = tools.SaveMigration(dir, v["style"], v["name"], m, time.Now())
			return err
		}, func(err error) tea.Cmd {
			if err != nil {
				return tea.Batch(w.a.fail(err), w.previewMigration(m))
			}
			w.a.push(&textViewDlg{title: "Migration saved", lines: []string{"In " + filepath.Dir(up) + ":", "  " + filepath.Base(up), "  " + filepath.Base(down)}})
			return w.a.did("migration files saved")
		})
	})
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["dir"]) == "" {
			return errors.New("a folder is required")
		}
		return nil
	}
	f.submit = "Enter: save"
	f.onCancel = func() tea.Cmd { return w.previewMigration(m) }
	w.a.push(f)
}

// schemaDiffText is the editor text of a schema diff: a header with the counts, the changes, then the
// DROP TABLE statements (live when withDrops, otherwise commented out so running the tab cannot lose a table).
// left is what could not be planned.
func schemaDiffText(keep, drops []db.Statement, withDrops bool, left []string) string {
	var sb strings.Builder
	write := func(prefix string, sts []db.Statement) {
		for _, s := range sts {
			sb.WriteString(prefix + strings.TrimRight(s.Shown(), "; \n") + ";\n\n")
		}
	}
	fmt.Fprintf(&sb, "-- schema diff: %s", plural(len(keep), "statement"))
	noun := "DROP TABLE"
	if slices.ContainsFunc(drops, func(s db.Statement) bool { return !strings.HasPrefix(s.Text, "DROP TABLE") }) {
		noun = "DROP TABLE or DROP TYPE statement"
	}
	if len(drops) > 0 {
		if withDrops {
			fmt.Fprintf(&sb, ", plus %s: they DELETE DATA", plural(len(drops), noun))
		} else {
			fmt.Fprintf(&sb, "; %s are commented out below (tables only in FROM): remove the leading -- to drop them", plural(len(drops), noun))
		}
	}
	sb.WriteString("\n")
	for _, l := range left {
		sb.WriteString("-- NOT PLANNED, still to do by hand: " + strings.Join(strings.Fields(l), " ") + "\n")
	}
	write("", keep)
	if withDrops {
		write("", drops)
	} else {
		write("-- ", drops)
	}
	return sb.String()
}

// tableChoices lists the sidebar's tables as "schema.name" labels.
func (w *Workspace) tableChoices() ([]string, map[string]db.ObjRef) {
	var names []string
	refs := map[string]db.ObjRef{}
	for _, o := range w.sb.objs {
		if o.Kind != db.KindTable {
			continue
		}
		n := o.Name
		if o.Schema != "" {
			n = o.Schema + "." + o.Name
		}
		names = append(names, n)
		refs[n] = o.ObjRef
	}
	return names, refs
}

// dataDiff compares two tables with the same key and previews the changes that turn FROM into TO.
// shortcut: each side is read whole up to the connection's row limit; a bigger table is refused, not cut.
func (w *Workspace) dataDiff() tea.Cmd {
	if no, ok := w.refused("data_diff"); ok {
		return no
	}
	names, refs := w.tableChoices()
	if len(names) < 2 {
		return w.a.say("data diff needs two tables in the sidebar")
	}
	w.a.push(newForm("Data diff: turn FROM into TO (same columns, same key)", []formField{
		{Key: "from", Label: "FROM table", Kind: fChoice, Options: names, Value: names[0]},
		{Key: "to", Label: "TO table", Kind: fChoice, Options: names, Value: names[1]},
		{Key: "pk", Label: "Key columns", Kind: fText, Hint: "empty: FROM's primary key"},
	}, func(v map[string]string) tea.Cmd {
		from, to := refs[v["from"]], refs[v["to"]]
		if from == to {
			return w.a.fail(fmt.Errorf("pick two different tables"))
		}
		var pk []string
		for _, c := range strings.Split(v["pk"], ",") {
			if c = strings.TrimSpace(c); c != "" {
				pk = append(pk, c)
			}
		}
		var stmts []db.Statement
		var notes []string // what masks kept from being compared or copied
		return w.job("data diff", func(ctx context.Context, sess db.Session, report func(func() tea.Cmd)) error {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			fc, err := sess.Columns(ctx, from)
			if err != nil {
				return err
			}
			tc, err := sess.Columns(ctx, to)
			if err != nil {
				return err
			}
			pk, cols, err := tools.DiffColumns(sess.Caps().Dialect, fc, tc, pk)
			if err != nil {
				return err
			}
			limit := w.a.d.State.RowLimit(w.conn.Name, w.a.d.Cfg.General.RowLimit) // same limit as the web
			sorts := tools.DiffSort(sess.Caps().Dialect, pk)
			read := func(ref db.ObjRef) (*db.Result, error) {
				report(func() tea.Cmd { return w.a.say("data diff: reading %s…", ref.Name) })
				q := db.RowQuery{ObjRef: ref, Sort: sorts, Columns: cols}
				if limit > 0 {
					q.Limit = limit + 1 // one extra row tells a cut-off table from an exact fit
				}
				r, err := sess.Rows(ctx, q)
				if err == nil && limit > 0 && len(r.Rows) > limit {
					err = fmt.Errorf("%s has more than %d rows (the row limit): raise it to diff", ref.Name, limit)
				}
				return r, err
			}
			a, err := read(from)
			if err != nil {
				return err
			}
			b, err := read(to)
			if err != nil {
				return err
			}
			changes, left, err := tools.DataDiffChecked(a, b, pk, sess.Caps().Dialect, fc)
			if err != nil {
				return err
			}
			notes = left.Notes(from.Name, to.Name)
			for i := range changes {
				changes[i].ObjRef = from
			}
			if len(changes) > 0 {
				stmts, err = sess.Plan(changes)
			}
			return err
		}, func() (string, tea.Cmd) {
			title := "Data diff: " + from.Name + " -> " + to.Name
			if len(stmts) == 0 && len(notes) > 0 {
				w.a.push(&textViewDlg{title: title, lines: append([]string{"No difference that can be applied."}, notes...)})
				return "data diff: nothing to apply, but not everything could be compared", nil
			}
			if len(stmts) == 0 {
				return "nothing to change: the two sides are the same", nil
			}
			return "data diff: " + plural(len(stmts), "statement"), w.previewStatements(title, stmts, nil, notes...)
		})
	}))
	return nil
}

// previewStatements lists stmts in a text view, below the notes, with Enter (or `a`) to send them through the safe-mode gate.
func (w *Workspace) previewStatements(title string, stmts []db.Statement, then func(err error) tea.Cmd, notes ...string) tea.Cmd {
	return w.previewGuarded(title, stmts, func(send func() tea.Cmd) tea.Cmd { return send() }, then, notes...)
}

// previewGuarded is previewStatements with a last question before they are sent (see tableTab.guard).
func (w *Workspace) previewGuarded(title string, stmts []db.Statement, guard func(func() tea.Cmd) tea.Cmd, then func(err error) tea.Cmd, notes ...string) tea.Cmd {
	if len(stmts) == 0 {
		return w.a.say("nothing to change: the two sides are the same")
	}
	var lines []string
	if len(notes) > 0 {
		lines = append(slices.Clone(notes), "")
	}
	for _, s := range stmts {
		lines = append(lines, sqlLines(s.Shown())...)
	}
	send := w.sender()
	apply := func() tea.Cmd {
		return w.confirmBulk(title, stmts, func() tea.Cmd { return guard(func() tea.Cmd { return send(nil, stmts, then) }) })
	}
	w.a.push(&textViewDlg{title: fmt.Sprintf("%s (%s)", title, plural(len(stmts), "statement")), lines: lines, actions: []viewAction{
		{Key: "enter", Label: "Enter: apply", Do: apply}, {Key: "a", Do: apply}, // Enter like every other preview; a kept for old habits
	}})
	return nil
}

var destructiveRe = regexp.MustCompile(`(?i)\b(?:DELETE|DROP|TRUNCATE|MERGE|REPLACE\s+INTO)\b`)

// bulkThreshold is the statement count from which applying a batch asks for a typed confirmation.
const bulkThreshold = 100

// confirmBulk runs apply at once for a small, non-destructive batch; a batch with DELETE, DROP or
// TRUNCATE, or more than bulkThreshold statements, first asks the user to type the statement count.
func (w *Workspace) confirmBulk(title string, stmts []db.Statement, apply func() tea.Cmd) tea.Cmd {
	destructive := 0
	for _, s := range stmts {
		if destructiveRe.MatchString(s.Text) { // anywhere, not only the first word: WITH … DELETE, MERGE, REPLACE INTO
			destructive++
		}
	}
	if destructive == 0 && len(stmts) <= bulkThreshold {
		return apply()
	}
	want := fmt.Sprint(len(stmts))
	warn := "A large batch: check the preview before applying."
	if destructive > 0 {
		warn = fmt.Sprintf("%s delete rows or tables. This cannot be undone.", plural(destructive, "statement"))
	}
	f := newForm("Apply "+plural(len(stmts), "statement")+"?", []formField{
		{Kind: fLabel, Value: title},
		{Kind: fLabel, Value: w.onPlace(db.ObjRef{}) + warn},
		{Key: "confirm", Label: "Type " + want + " to confirm", Kind: fText},
	}, func(map[string]string) tea.Cmd { return apply() })
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["confirm"]) != want {
			return fmt.Errorf("type %s to confirm", want)
		}
		return nil
	}
	f.submit = "Enter: apply"
	w.a.push(f)
	return nil
}

// bulkUpdate is the bulk_update action on a filtered grid: one UPDATE for every row the filter matches.
func (t *tableTab) bulkUpdate() tea.Cmd {
	if no, ok := t.ws.refused("bulk_update"); ok {
		return no
	}
	applied := t.applied()
	if len(applied.Active()) == 0 {
		return t.ws.a.fail(fmt.Errorf("filter the rows first: a bulk update changes every row the filter matches"))
	}
	if !t.grid.Editable {
		return t.ws.a.fail(t.readOnly())
	}
	d, ok := db.DialectFor(t.ws.caps.Dialect)
	if !ok {
		return t.ws.a.fail(fmt.Errorf("bulk update is for SQL engines"))
	}
	match := fmt.Sprintf("where %d filter(s) match", len(applied.Active()))
	if t.counted { // the grid's count ran with the same (applied) filters
		n := plural(int(t.count.N), "row")
		if !t.count.Exact {
			n = "~" + n
		}
		match = n + " match the filter"
	}
	f := newForm(fmt.Sprintf("Bulk update %s: %s", t.ref.Name, match), []formField{
		{Key: "set", Label: "Set", Kind: fText, Hint: "col=value ;; col2=NULL ;; col3==expr"},
	}, func(v map[string]string) tea.Cmd {
		set, err := parseAssignments(v["set"])
		if err != nil {
			return t.ws.a.fail(err)
		}
		var cols []string
		for _, c := range t.cols {
			cols = append(cols, c.Name)
		}
		if set, err = db.TypeValues(d.Name, db.ColumnTypes(t.cols), set); err != nil {
			return t.ws.a.fail(err)
		}
		st, err := db.BulkUpdate(d.WithColumns(t.cols), t.ref, applied, set, cols)
		if err != nil {
			return t.ws.a.fail(err)
		}
		return t.ws.previewGuarded("Bulk update "+t.ref.Name+": "+match, []db.Statement{st}, func(send func() tea.Cmd) tea.Cmd {
			if t.ws.applying { // it is refused: no reason to ask about edits
				return send()
			}
			return t.guard(send)
		}, func(err error) tea.Cmd {
			if err != nil || t.closed {
				return nil
			}
			return t.load()
		})
	})
	f.validate = func(v map[string]string) error { _, err := parseAssignments(v["set"]); return err }
	t.ws.a.push(f)
	return nil
}

// parseAssignments reads "a=1 ;; b=NULL ;; c==now()" (NULL is SQL NULL, a second = starts an expression).
func parseAssignments(s string) ([]db.KeyVal, error) {
	var out []db.KeyVal
	for _, part := range strings.Split(s, ";;") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		k, val, ok := strings.Cut(part, "=")
		if k = strings.TrimSpace(k); !ok || k == "" {
			return nil, fmt.Errorf("%q is not column=value", strings.TrimSpace(part))
		}
		v := toolValue(strings.TrimSpace(val))
		if e, ok := v.(db.Expr); ok {
			if err := checkExpr(string(e)); err != nil {
				return nil, err
			}
		}
		out = append(out, db.KeyVal{Col: k, Val: v})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("give at least one column=value")
	}
	return out, nil
}

// fakeRows inserts n generated rows into a table (the same seed gives the same rows).
func (w *Workspace) fakeRows() tea.Cmd {
	if no, ok := w.refused("fake_rows"); ok {
		return no
	}
	names, refs := w.tableChoices()
	if len(names) == 0 {
		return w.a.say("no tables to fill")
	}
	def := names[0]
	if r, ok := w.targetRef(); ok {
		for n, ref := range refs {
			if ref == r {
				def = n
			}
		}
	}
	w.a.push(newForm("Fake data", []formField{
		{Key: "table", Label: "Table", Kind: fChoice, Options: names, Value: def},
		{Key: "n", Label: "Rows", Kind: fText, Value: "10"},
		{Key: "seed", Label: "Seed", Kind: fText, Value: "1"},
	}, func(v map[string]string) tea.Cmd {
		n, err := strconv.Atoi(strings.TrimSpace(v["n"]))
		seed, err2 := strconv.ParseInt(strings.TrimSpace(v["seed"]), 10, 64)
		if err != nil || err2 != nil || n < 1 || n > maxFakeRows {
			return w.a.fail(fmt.Errorf("rows must be 1 to %d and the seed a number", maxFakeRows))
		}
		if err := w.elsewhere(); err != nil {
			return w.a.fail(err)
		}
		ref, sess := refs[v["table"]], w.sess
		return w.liveCmd(func() func() tea.Cmd {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cols, err := sess.Columns(ctx, ref)
			var stmts []db.Statement
			if err == nil {
				var changes []db.Change
				if changes, err = tools.FakeFor(ref, sess.Caps().Dialect, cols, n, seed); err == nil {
					stmts, err = sess.Plan(changes)
				}
			}
			return func() tea.Cmd {
				if err != nil {
					return w.a.fail(err)
				}
				return w.previewStatements("Fake data for "+ref.Name, stmts, func(err error) tea.Cmd {
					if err != nil {
						return nil
					}
					w.forget(&ref)
					return tea.Batch(w.a.did("inserted %s into %s", plural(n, "row"), ref.Name), w.reloadTab(), w.sb.load())
				})
			}
		})
	}))
	return nil
}
