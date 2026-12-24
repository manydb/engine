// sidebar_marks.go: Sidebar marks: marking several items, bulk admin, exporting the marked tables.

package ui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/export"
)

// toggleMark is mark: tick or untick the table under the cursor, then step down.
func (s *sidebar) toggleMark() tea.Cmd {
	r, ok := s.current()
	if !ok || r.kind != sbObject {
		return nil
	}
	switch r.obj.Kind {
	case db.KindTable, db.KindView, db.KindMatView:
	default:
		return s.w.a.say("only tables and views can be marked")
	}
	if s.marks == nil {
		s.marks = map[string]bool{}
	}
	k := objKey(r.obj.ObjRef)
	if s.marks[k] {
		delete(s.marks, k)
	} else {
		s.marks[k] = true
	}
	s.step(1)
	return nil
}

// markedRefs lists the marked tables in sidebar order.
func (s *sidebar) markedRefs() []db.ObjRef {
	var out []db.ObjRef
	for _, o := range s.objs {
		if s.marks[objKey(o.ObjRef)] {
			out = append(out, o.ObjRef)
		}
	}
	return out
}

// adminMany drops or truncates every marked table in one batch (one gate, one confirmation).
func (s *sidebar) adminMany(op db.AdminOp, refs []db.ObjRef) tea.Cmd {
	for _, r := range refs {
		if no, ok := s.w.systemTable(r); ok {
			return no
		}
	}
	verb := map[db.AdminOp]string{db.OpDropObject: "delete", db.OpTruncate: "truncate"}[op]
	var names []string
	for _, r := range refs {
		names = append(names, r.Name)
	}
	word := fmt.Sprint(len(refs)) // the count, not the generic verb: a stale mark cannot be confirmed by habit
	f := newForm(strings.ToUpper(verb[:1])+verb[1:]+" "+plural(len(refs), "table")+"?", []formField{
		{Kind: fLabel, Value: strings.Join(names, ", ")},
		{Key: "cascade", Label: "Cascade", Kind: fBool, Value: "false", Show: func(map[string]string) bool {
			return !slices.ContainsFunc(refs, func(r db.ObjRef) bool { return !s.w.caps.CanCascade(r.Kind) })
		}},
		{Kind: fLabel, Value: s.w.onPlace(refs[0]) + s.w.lostNote(refs...) + "This cannot be undone. Type " + word + " (the number of tables) to confirm."},
		{Key: "confirm", Label: "Type " + word, Kind: fText},
	}, func(v map[string]string) tea.Cmd {
		plan := func(sess db.Session) (stmts []db.Statement, err error) {
			for _, r := range refs {
				st, err := sess.PlanAdmin(op, r, map[string]string{"cascade": v["cascade"]})
				if err != nil {
					return nil, err
				}
				stmts = append(stmts, st...)
			}
			return stmts, nil
		}
		return s.w.planExec(plan, func(err error) tea.Cmd {
			if err != nil { // a MySQL batch may be half applied: show what is there now
				return s.load()
			}
			cmds := []tea.Cmd{s.load()}
			for _, r := range refs {
				cmds = append(cmds, s.w.closeTabsFor(r, op == db.OpDropObject))
			}
			s.marks = nil
			return tea.Batch(append(cmds, s.w.a.did("%s done for %s", verb, plural(len(refs), "table")))...)
		})
	})
	f.validate = func(v map[string]string) error {
		if v["confirm"] != word {
			return fmt.Errorf("type “%s” to confirm", word)
		}
		return nil
	}
	f.idx = 3
	f.submit = "Enter: " + verb
	s.w.a.push(f)
	return nil
}

// pickExportTables lists the tables of every schema, or of the open database on an engine without schemas; the ticked ones are exported together.
func (w *Workspace) pickExportTables(first *db.ObjRef) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	sess, cur, hasSchemas := w.sess, w.sess.CurrentSchema(), w.caps.Schemas
	return liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var refs []db.ObjRef
		schemas, err := sess.Schemas(ctx)
		if !hasSchemas { // Schemas is nil there: Objects takes "" for the open database
			schemas = []string{""}
		}
		// the server's own only when the export starts from it: ticking all must not take the catalog along
		from := cur
		if first != nil {
			from = first.Schema
		}
		if own, oerr := db.SystemSchemas(ctx, sess); oerr == nil && slices.Contains(own, from) {
			schemas = append(slices.Clone(schemas), from)
		}
		for _, sc := range schemas {
			if err != nil {
				break
			}
			var objs []db.Object
			if objs, err = sess.Objects(ctx, sc); err != nil {
				break
			}
			for _, o := range objs {
				if o.Kind == db.KindTable {
					refs = append(refs, o.ObjRef)
				}
			}
		}
		return func() tea.Cmd {
			if err != nil {
				return w.a.fail(err)
			}
			title := "Export which tables?"
			if hasSchemas {
				title += " (all schemas)"
			}
			var items []checkItem
			for _, r := range refs {
				label := r.Name
				if hasSchemas {
					label = r.Schema + "." + r.Name
				}
				items = append(items, checkItem{Label: label, Checked: first != nil && *first == r})
			}
			w.a.push(&checklistDlg{title: title, items: items, onOK: func(items []checkItem) tea.Cmd {
				var picked []db.ObjRef
				for i, it := range items {
					if it.Checked {
						picked = append(picked, refs[i])
					}
				}
				if len(picked) == 0 {
					return w.a.say("no table picked")
				}
				return w.exportTables(picked)
			}})
			return nil
		}
	})
}

// exportTables writes each table to its own file in one folder, in one background job.
func (w *Workspace) exportTables(refs []db.ObjRef) tea.Cmd {
	cfg := w.a.d.Cfg
	isCSV := func(v map[string]string) bool { return v["format"] == "csv" }
	fields := []formField{
		{Key: "format", Label: "Format", Kind: fChoice, Options: export.FormatsFor(w.caps.Lexer()), Value: "csv"},
		{Key: "gzip", Label: "Gzip", Kind: fBool, Show: func(v map[string]string) bool { return !export.Binary(export.Format(v["format"])) }},
		{Key: "structure", Label: "Include structure", Kind: fBool, Show: func(v map[string]string) bool { return v["format"] == "sql" && export.SQLStructure(w.caps.Lexer()) }},
	}
	if warn := export.CheckCSV(cfg.CSV); warn != "" {
		fields = append(fields, formField{Kind: fLabel, Value: "⚠ " + warn, Show: isCSV})
	}
	if w.mayHideColumns() { // which of the tables have one is only known where a table was opened
		fields = append(fields, formField{Key: "invisible", Label: "Include " + export.HiddenWord(w.caps.Dialect) + " columns, if any", Kind: fBool})
	}
	fields = append(fields, formField{Key: "folder", Label: "Folder", Kind: fText, Value: "."})
	f := newForm("Export "+plural(len(refs), "table")+": one file each", fields, func(v map[string]string) tea.Cmd {
		folder := homePath(strings.TrimSpace(v["folder"]))
		fm := export.Format(v["format"])
		base := export.Options{Format: fm, CSV: cfg.CSV, Gzip: v["gzip"] == "true" && !export.Binary(fm), Dialect: w.caps.Lexer(), Invisible: v["invisible"] == "true", Structure: v["structure"] == "true" && fm == "sql"}
		ext := export.Ext(base)
		paths, taken := make([]string, len(refs)), map[string]bool{}
		for i, r := range refs {
			name := r.Name
			if r.Schema != "" && w.caps.Schemas {
				name = r.Schema + "." + r.Name
			}
			path := filepath.Join(folder, w.exportName(name, ext))
			// a pattern without {table}, or names that differ only in case: one file must not replace another
			for n := 1; paths[i] == "" || taken[strings.ToLower(paths[i])]; n++ {
				if paths[i] = path; n > 1 {
					paths[i] = numberedPath(path, n)
				}
			}
			taken[strings.ToLower(paths[i])] = true
		}
		run := func() tea.Cmd {
			var said []string
			w.jobFile = paths[0]
			return w.job("export "+plural(len(refs), "table"), func(ctx context.Context, sess db.Session, report func(func() tea.Cmd)) error {
				if err := os.MkdirAll(folder, 0o755); err != nil {
					return err
				}
				for i, r := range refs {
					o, err := export.ForTable(ctx, sess, r, base)
					if err != nil {
						return someWritten(ctx, fmt.Errorf("%s: %w", r.Name, err), i, len(refs))
					}
					o.Note = func(n string) { said = append(said, ". "+r.Name+": "+n) }
					err = writeAtomic(paths[i], func(out io.Writer) error { return export.Table(ctx, sess, r, db.FilterSet{}, o, out, nil) })
					if err != nil {
						return someWritten(ctx, fmt.Errorf("%s: %w", r.Name, err), i, len(refs))
					}
					n := i + 1
					report(func() tea.Cmd { return w.a.say("exported %d of %d tables…", n, len(refs)) })
				}
				return nil
			}, func() (string, tea.Cmd) {
				return fmt.Sprintf("exported %s to %s", plural(len(refs), "table"), folder) + strings.Join(said, ""), nil
			})
		}
		return w.a.ifFree(run, paths...)
	})
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["folder"]) == "" {
			return fmt.Errorf("folder required")
		}
		return nil
	}
	w.a.push(f)
	return nil
}
