// export.go: Exporting a table, a result or a selection to a file (CSV, JSON, SQL ...), and the export forms.

package ui

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

func (w *Workspace) exportAction() tea.Cmd {
	var (
		name    string
		ref     *db.ObjRef
		filters db.FilterSet
		cols    []string
		res     *db.Result // a query result, or the current page of a table
		page    *db.Result
		cut     bool // the query returns more rows than res has
	)
	q := queryOf(w.tab())
	switch t, isTable := w.tab().(*tableTab); {
	case w.focusSB || w.tab() == nil:
		if refs := w.sb.markedRefs(); len(refs) > 0 { // marked tables: one file each
			return w.exportTables(refs)
		}
		if r, ok := w.targetRef(); ok {
			ref, name = &r, r.Name
		}
	case isTable: // any view of a table tab: the table is known (the page is the data grid's)
		r := t.ref
		ref, name, filters, cols, page = &r, r.Name, t.applied(), t.visibleCols(), gridResult(t.grid)
		if !t.grid.HasPending() && len(t.docs) == len(page.Rows) { // whole documents, as the other exports write them
			page.Docs = t.docs
		}
	case q != nil && q.curResult() != nil && q.curResult().raw != nil:
		name, res, cut = "result", q.curResult().raw, q.curResult().trunc
	}
	if ref == nil && res == nil {
		return w.a.say("open a table or run a query first")
	}
	var all []*db.Result // every result tab with rows
	cuts := 0            // how many of them stopped at the row limit
	var trunc []bool     // which
	if q != nil && res != nil {
		for _, r := range q.res {
			if r.raw != nil {
				all, trunc = append(all, r.raw), append(trunc, r.trunc)
				if r.trunc {
					cuts++
				}
			}
		}
	}
	cfg := w.a.d.Cfg
	optsOf := func(v map[string]string) export.Options {
		f := export.Format(v["format"])
		csv := cfg.CSV
		nullAs := ""
		if f == "csv" {
			csv.NullAs, nullAs = v["null_as"], v["null_as"]
		}
		if v["line_break"] == "CRLF" {
			csv.LineBreak = "\r\n"
		} else if v["line_break"] == "LF" {
			csv.LineBreak = "\n"
		}
		ecols := cols
		if v["hidden"] == "true" { // hidden in the grid is not "left out of the file" unless the user says so
			ecols = nil
		}
		return export.Options{Format: f, CSV: csv, Columns: ecols, Gzip: v["gzip"] == "true" && !export.Binary(f), Table: name, Dialect: w.caps.Lexer(),
			NoHeader: f == "csv" && v["header"] == "false", NullAs: nullAs,
			Invisible: v["invisible"] == "true", Structure: v["structure"] == "true" && f == "sql", Drop: v["drop"] == "true" && f == "sql"}
	}
	sql := func(v map[string]string) bool { return v["format"] == "sql" && export.SQLStructure(w.caps.Lexer()) }
	isCSV := func(v map[string]string) bool { return v["format"] == "csv" }
	lb := "LF"
	if strings.Contains(cfg.CSV.LineBreak, "\r") {
		lb = "CRLF"
	}
	fields := []formField{
		{Key: "format", Label: "Format", Kind: fChoice, Options: export.FormatsFor(w.caps.Lexer()), Value: "csv"},
		{Key: "header", Label: "Header row", Kind: fBool, Value: fmt.Sprint(cfg.Export.Header), Show: isCSV},
		{Key: "null_as", Label: "NULL written as", Kind: fText, Value: cfg.CSV.NullAs, Show: isCSV},
		{Key: "line_break", Label: "Line breaks", Kind: fChoice, Options: []string{"LF", "CRLF"}, Value: lb, Show: isCSV},
		{Kind: fLabel, Value: "⚠ " + export.CheckCSV(cfg.CSV), Show: func(v map[string]string) bool { return isCSV(v) && export.CheckCSV(cfg.CSV) != "" }},
		{Key: "gzip", Label: "Gzip", Kind: fBool, Show: func(v map[string]string) bool { return !export.Binary(export.Format(v["format"])) }},
	}
	if ref != nil {
		fields = append(fields,
			formField{Key: "structure", Label: "Include structure", Kind: fBool, Show: sql},
			formField{Key: "drop", Label: "Drop table first", Kind: fBool, Show: sql},
			formField{Key: "page", Label: "Current page only", Kind: fBool})
		if w.caps.Schemas {
			fields = append(fields, formField{Key: "many", Label: "Pick several tables (all schemas, one file each)", Kind: fBool})
		}
	}
	if len(cols) > 0 && ref != nil {
		fields = append(fields, formField{Key: "hidden", Label: "Include hidden columns", Kind: fBool, Value: "true"})
	}
	if ref != nil {
		var names []string
		for _, c := range w.meta[*ref] {
			if c.Invisible && !c.Unreadable() {
				names = append(names, c.Name)
			}
		}
		label := "Include " + export.HiddenWord(w.caps.Dialect) + " columns"
		if len(names) > 0 {
			label += " (" + strings.Join(names, ", ") + ")"
		} else if w.meta[*ref] == nil {
			label += ", if any"
		}
		if len(names) > 0 || w.meta[*ref] == nil && w.mayHideColumns() {
			fields = append(fields, formField{Key: "invisible", Label: label, Kind: fBool, Show: func(v map[string]string) bool { return v["page"] != "true" }})
		}
	}
	if len(all) > 1 {
		fields = append(fields, formField{Key: "all", Label: "All result tabs (one file each: name-1, name-2...)", Kind: fBool})
	}
	every := func(v map[string]string) bool { return v["all"] == "true" }
	if cut {
		fields = append(fields, formField{Kind: fLabel, Value: export.CutNote(len(res.Rows)), Show: func(v map[string]string) bool { return !every(v) }})
	}
	if cuts > 0 {
		fields = append(fields, formField{Kind: fLabel, Value: fmt.Sprintf("Only the loaded rows are exported: %d of %d queries return more.", cuts, len(all)), Show: every})
	}
	nameFor := func(ext string, all bool) string { // the name of one cut file says so; with all of them each gets its own (allPaths)
		n := w.exportName(name, ext)
		if cut && !all {
			n = export.CutName(n, len(res.Rows))
		}
		return n
	}
	auto := nameFor("csv", false)
	fields = append(fields, formField{Key: "path", Label: "File", Kind: fText, Value: auto})
	f := newForm("Export "+name, fields, func(v map[string]string) tea.Cmd {
		if v["many"] == "true" {
			return w.pickExportTables(ref)
		}
		path, o := w.expandPath(strings.TrimSpace(v["path"]), name), optsOf(v)
		run := func() tea.Cmd {
			if v["all"] == "true" {
				return w.runExportAll(path, o, all, trunc)
			}
			if ref != nil && v["page"] != "true" {
				return w.runExport(path, o, ref, filters, nil, false)
			}
			if res == nil {
				res = page
			}
			return w.runExport(path, o, ref, filters, res, cut)
		}
		if v["all"] == "true" {
			return w.a.ifFree(run, allPaths(path, all, trunc)...)
		}
		return w.a.ifFree(run, path)
	})
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["path"]) == "" {
			return fmt.Errorf("file name required")
		}
		return nil
	}
	f.onChange = func(key string, v map[string]string) { // the default name follows the format until the user edits it
		if key == "path" {
			return
		}
		next := nameFor(export.Ext(optsOf(v)), every(v))
		for _, fl := range f.fields {
			if fl.Key == "path" && fl.edit.Value() == auto {
				fl.edit = newLine(next)
			}
		}
		auto = next
	}
	w.a.push(f)
	return nil
}

// mayHideColumns: the engine has INVISIBLE columns, which SELECT * and so an export leave out unless asked.
// CockroachDB says NOT VISIBLE, and its dialect is that of PostgreSQL, which has none.
func (w *Workspace) mayHideColumns() bool {
	return slices.Contains([]string{"oracle", "mysql", "mssql", "clickhouse"}, w.caps.Dialect) || w.conn.Driver == config.Cockroach
}

// expandPath lets the File field hold a pattern: {connection} {database} {table} {tag} {date} {time} in the
// file name part are expanded (the folder is kept as typed).
func (w *Workspace) expandPath(path, table string) string {
	path = homePath(path)
	if !strings.Contains(path, "{") {
		return path
	}
	dir, base := filepath.Split(path)
	ext := filepath.Ext(base)
	return dir + export.Filename(strings.TrimSuffix(base, ext), w.exportVars(table)) + ext
}

// runExport writes a whole table (streamed with the filters) or, with res set, a page of it or a result to path; cut is whether
// the query returns more.
func (w *Workspace) runExport(path string, o export.Options, ref *db.ObjRef, filters db.FilterSet, res *db.Result, cut bool) tea.Cmd {
	var rows int64
	said := ""
	o.Note = func(n string) { said += ". " + n }
	w.jobFile = path
	return w.job("export "+filepath.Base(path), func(ctx context.Context, sess db.Session, report func(func() tea.Cmd)) error {
		if ref != nil {
			var err error
			if o, err = export.ForTable(ctx, sess, *ref, o); err != nil {
				return err
			}
		}
		return writeAtomic(path, func(f io.Writer) error { // never leave a half-written file that looks complete
			if res == nil {
				return export.Table(ctx, sess, *ref, filters, o, f, func(n int64) {
					rows = n
					report(func() tea.Cmd { return w.a.say("exporting… %d rows", n) })
				})
			}
			rows = int64(len(res.Rows))
			return export.Write(f, res, o)
		})
	}, func() (string, tea.Cmd) {
		if cut {
			return fmt.Sprintf("exported only the first %d rows to %s: the query returns more%s", rows, path, said), nil
		}
		return fmt.Sprintf("exported %d rows to %s%s", rows, path, said), nil
	})
}

// numberedPath puts -n before the extension: out.csv.gz, 2 -> out-2.csv.gz.
func numberedPath(path string, n int) string {
	base, ext := export.SplitExt(path)
	return fmt.Sprintf("%s-%d%s", base, n, ext)
}

// allPaths are the files of every result tab, path-1, path-2..., where a cut one has its rows in the name.
func allPaths(path string, results []*db.Result, trunc []bool) []string {
	paths := make([]string, len(results))
	for i, res := range results {
		if paths[i] = numberedPath(path, i+1); trunc[i] {
			paths[i] = export.CutName(paths[i], len(res.Rows))
		}
	}
	return paths
}

// runExportAll writes every result tab to its own file; trunc says which queries return more than their result holds.
func (w *Workspace) runExportAll(path string, o export.Options, results []*db.Result, trunc []bool) tea.Cmd {
	paths, cuts := allPaths(path, results, trunc), 0
	for _, t := range trunc {
		if t {
			cuts++
		}
	}
	var said []string
	w.jobFile = paths[0]
	return w.job("export "+plural(len(results), "result"), func(ctx context.Context, _ db.Session, _ func(func() tea.Cmd)) error {
		for i, res := range results {
			if ctx.Err() != nil {
				return someWritten(ctx, nil, i, len(results))
			}
			o.Note = func(n string) { said = append(said, ". "+filepath.Base(paths[i])+": "+n) }
			if err := writeAtomic(paths[i], func(f io.Writer) error { return export.Write(f, res, o) }); err != nil {
				return someWritten(ctx, err, i, len(results))
			}
		}
		return nil
	}, func() (string, tea.Cmd) {
		msg := fmt.Sprintf("exported %s next to %s", plural(len(results), "file"), path)
		if cuts > 0 {
			msg += fmt.Sprintf(". Only the loaded rows: %d of %d queries return more", cuts, len(results))
		}
		return msg + strings.Join(said, ""), nil
	})
}

// someWritten is the error of an export into several files that ended early: the files before it are there.
func someWritten(ctx context.Context, err error, n, of int) error {
	if ctx.Err() != nil {
		return fmt.Errorf("stopped (%d of %d files were written)", n, of)
	}
	return fmt.Errorf("%w (%d of %d files were written)", err, n, of)
}

// exportName expands [export] filename ({connection} {database} {table} {tag} {date} {time}) plus the extension.
func (w *Workspace) exportName(table, ext string) string {
	name := export.Filename(orDefault(w.a.d.Cfg.Export.Filename, "{table}-{date}"), w.exportVars(table))
	if strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(ext)) { // "{table}.csv" already names the extension
		return name
	}
	return name + "." + ext
}

// exportVars are the {tokens} a file-name pattern can use.
func (w *Workspace) exportVars(table string) map[string]string {
	return map[string]string{"connection": w.conn.Name, "database": w.sess.CurrentDatabase(), "table": table, "tag": w.conn.Tag}
}

// exportResultForm is the export dialog for rows that are not a table or a result tab, with Format preselected.
func (w *Workspace) exportResultForm(name string, res *db.Result, format string) tea.Cmd {
	cfg := w.a.d.Cfg
	if !slices.Contains(export.FormatsFor(w.caps.Lexer()), format) { // a board's panel names its format for any connection
		format = "csv"
	}
	nameFor := func(ext string) string {
		n := w.exportName(name, ext)
		if res.Truncated {
			n = export.CutName(n, len(res.Rows))
		}
		return n
	}
	auto := nameFor(format)
	fields := []formField{
		{Key: "format", Label: "Format", Kind: fChoice, Options: export.FormatsFor(w.caps.Lexer()), Value: format},
		{Key: "header", Label: "Header row", Kind: fBool, Value: fmt.Sprint(cfg.Export.Header), Show: func(v map[string]string) bool { return v["format"] == "csv" }},
		{Key: "gzip", Label: "Gzip", Kind: fBool, Show: func(v map[string]string) bool { return !export.Binary(export.Format(v["format"])) }},
		{Key: "path", Label: "File", Kind: fText, Value: auto},
	}
	if res.Truncated { // the panel's rows are read in memory: the file would be partial
		fields = append(fields, formField{Kind: fLabel, Value: export.CutNote(len(res.Rows))})
	}
	f := newForm("Export "+name, fields, func(v map[string]string) tea.Cmd {
		fm := export.Format(v["format"])
		o := export.Options{Format: fm, CSV: cfg.CSV, Gzip: v["gzip"] == "true" && !export.Binary(fm), Table: name, Dialect: w.caps.Lexer(),
			NoHeader: fm == "csv" && v["header"] == "false"}
		path := w.expandPath(strings.TrimSpace(v["path"]), name)
		return w.a.ifFree(func() tea.Cmd { return w.runExport(path, o, nil, db.FilterSet{}, res, res.Truncated) }, path)
	})
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["path"]) == "" {
			return fmt.Errorf("file name required")
		}
		return nil
	}
	f.onChange = func(key string, v map[string]string) {
		if key == "path" {
			return
		}
		next := nameFor(v["format"])
		for _, fl := range f.fields {
			if fl.Key == "path" && fl.edit.Value() == auto {
				fl.edit = newLine(next)
			}
		}
		auto = next
	}
	w.a.push(f)
	return nil
}
