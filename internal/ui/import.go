// import.go: Import wizard: pick a file, map its columns, load it into a table.

package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/importer"
)

// importPreview is how long reading the first rows of a file may take.
const importPreview = time.Minute

func (w *Workspace) importAction() tea.Cmd {
	ref, hasRef := w.targetRef()
	return w.importWizard(ref, hasRef)
}

// importWizard is the import dialog aimed at ref (hasRef: it is a real target, not just a default).
func (w *Workspace) importWizard(ref db.ObjRef, hasRef bool) tea.Cmd {
	if no, ok := w.refused("import"); ok {
		return no
	}
	if w.conn.ReadOnly {
		return w.a.fail(errors.New(db.ReadOnlyRefusal))
	}
	if no, ok := w.systemTable(ref); ok && hasRef {
		return no
	}
	csv := func(v map[string]string) bool { return v["source"] == "csv" }
	notSQL := func(v map[string]string) bool { return v["source"] != "sql" }
	docs := db.DocumentJSON(w.caps.Dialect)
	f := newForm("Import data", []formField{
		{Key: "path", Label: "File", Kind: fText},
		{Key: "source", Label: "Format", Kind: fChoice, Options: importer.Sources, Value: "csv"},
		{Key: "header", Label: "First row is the header", Kind: fBool, Value: "true", Show: csv},
		{Key: "delim", Label: "Delimiter", Kind: fText, Value: w.a.d.Cfg.CSV.Delimiter, Show: csv},
		{Key: "encoding", Label: "File encoding", Kind: fChoice, Options: []string{"utf-8", "latin1", "windows-1252", "utf-16le", "utf-16be", "shift_jis", "gbk"}, Value: "utf-8"},
		{Key: "nullas", Label: "NULL as", Kind: fText, Hint: "cell text that becomes NULL (empty: the [csv] null_as setting)", Show: notSQL},
		{Key: "emptynull", Label: "Empty is NULL", Kind: fBool, Value: "false", Show: notSQL},
		{Key: "keepquote", Label: "Keep formula apostrophe", Kind: fBool, Value: "false", Show: notSQL},
		{Key: "create", Label: "Create the table", Kind: fBool, Show: func(v map[string]string) bool { return notSQL(v) && !docs }}, // MongoDB creates a collection by itself, DynamoDB needs a key first, Elasticsearch a mapping
		{Key: "table", Label: "Table", Kind: fText, Value: ref.Name, Show: notSQL},
	}, nil)
	for _, fl := range f.fields { // the last answers come back (a failed or finished import must not cost the typing)
		if val, ok := w.lastImport[fl.Key]; ok && !(fl.Key == "table" && hasRef) {
			fl.Value = val
			if fl.Kind == fText {
				fl.edit = newLine(val)
			}
		}
	}
	opts := func(v map[string]string) importer.Options {
		o := importer.Options{Source: importer.Source(v["source"]), CSV: w.a.d.Cfg.CSV, Header: v["header"] == "true", CreateTable: v["create"] == "true" && !docs, Encoding: v["encoding"], Driver: w.conn.Driver,
			NullAs: v["nullas"], EmptyIsNull: v["emptynull"] == "true", KeepFormulaQuote: v["keepquote"] == "true", Documents: importer.KeepsFields(w.caps.Dialect, importer.Source(v["source"]))}
		if d := v["delim"]; d != "" {
			o.CSV.Delimiter = d
		}
		o.Table = ref
		if !hasRef || ref.Name != v["table"] {
			o.Table = db.ObjRef{Schema: w.sess.CurrentSchema(), Name: strings.TrimSpace(v["table"]), Kind: db.KindTable}
		}
		return o
	}
	var cols []string // the preview verify read
	var rows [][]string
	f.onSubmit = func(v map[string]string) tea.Cmd {
		path, o, cols, rows := homePath(strings.TrimSpace(v["path"])), opts(v), cols, rows
		if o.Source == "sql" {
			return w.startImport(path, o)
		}
		if o.CreateTable { // the new table's columns are the file's
			return w.mapColumns(path, o, cols, rows, cols)
		}
		if known, ok := w.meta[o.Table]; ok {
			return w.mapColumns(path, o, cols, rows, columnNames(known))
		}
		if err := w.elsewhere(); err != nil {
			return w.a.fail(err)
		}
		sess, tbl := w.sess, o.Table
		return w.liveCmd(func() func() tea.Cmd {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			have, err := sess.Columns(ctx, tbl)
			return func() tea.Cmd {
				if err != nil {
					return w.a.fail(err)
				}
				return w.mapColumns(path, o, cols, rows, columnNames(have))
			}
		})
	}
	f.validate = func(v map[string]string) error {
		w.lastImport = v
		if v["source"] != "sql" && strings.TrimSpace(v["table"]) == "" {
			return fmt.Errorf("table name required")
		}
		return nil
	}
	asked := map[string]bool{} // files whose delimiter was put in the field once: what is there afterwards is the user's
	f.onFail = func(err error) {
		var other otherDelimiter
		if !errors.As(err, &other) {
			return
		}
		asked[other.path] = true
		for _, fl := range f.fields {
			if fl.Key == "delim" {
				fl.Value, fl.edit = other.Likely, newLine(other.Likely)
			}
		}
	}
	f.verify = func(v map[string]string) (func() error, func()) {
		path, o := homePath(strings.TrimSpace(v["path"])), opts(v)
		o.Delimiters = &importer.Delimiters{}
		told := asked[path]
		var gotCols []string
		var gotRows [][]string
		return func() error {
			if st, err := os.Stat(path); err != nil || st.IsDir() {
				return fmt.Errorf("cannot read that file")
			}
			if o.Source == "sql" {
				return nil
			}
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()
			ctx, cancel := context.WithTimeout(context.Background(), importPreview)
			defer cancel()
			gotCols, gotRows, err = importer.PreviewContext(ctx, file, o, 100) // a file the importer cannot read keeps the form open
			if note := o.Delimiters.Note(); note != "" && !told {
				return otherDelimiter{*o.Delimiters, path}
			} else if note != "" && err != nil {
				return fmt.Errorf("%w. %s", err, note)
			}
			if err == nil && len(gotRows) == 0 && v["create"] != "true" {
				err = fmt.Errorf("the file has column names but no rows")
			}
			return err
		}, func() { cols, rows = gotCols, gotRows }
	}
	f.onChange = func(key string, v map[string]string) { // pick the format from the file extension
		if key != "path" {
			return
		}
		for _, fl := range f.fields {
			if fl.Key == "source" {
				switch strings.ToLower(filepath.Ext(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v["path"])), ".gz"))) {
				case ".json":
					fl.Value = "json"
				case ".sql":
					fl.Value = "sql"
				case ".parquet", ".pq":
					fl.Value = "parquet"
				case ".csv", ".tsv", ".txt":
					fl.Value = "csv"
				}
			}
		}
	}
	w.a.push(f)
	return nil
}

// otherDelimiter keeps the import form open: the file seems to have another delimiter than the field.
type otherDelimiter struct {
	importer.Delimiters
	path string
}

func (e otherDelimiter) Error() string {
	return e.Note() + " The field Delimiter has it now: Enter goes on, or change it back."
}

func columnNames(cols []db.Column) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return out
}

// mapColumns shows the preview and one choice per file column: a table column, or skip. On a document engine a field the
// table does not show is a new field, kept under its own name unless the user says otherwise.
func (w *Workspace) mapColumns(path string, o importer.Options, fileCols []string, rows [][]string, tableCols []string) tea.Cmd {
	const skip = "(skip)"
	fields := []formField{{Kind: fHeading, Value: fmt.Sprintf("Preview (%d rows read)", len(rows))}}
	for i, r := range rows {
		if i == 5 {
			break
		}
		fields = append(fields, formField{Kind: fLabel, Value: fit(strings.Join(r, " | "), 60)})
	}
	fields = append(fields, formField{Kind: fHeading, Value: "Column mapping: file column → " + o.Table.Name})
	alone := map[string]string{} // file columns without a table column of that name, by the key of their choice
	for i, c := range fileCols {
		def, options := skip, append([]string{skip}, tableCols...)
		for _, tc := range tableCols {
			if strings.EqualFold(tc, c) && !o.Documents {
				def = tc
			}
		}
		if o.Documents { // names are case-sensitive there
			if def = c; !slices.Contains(tableCols, c) {
				options = append(options, c)
			}
		}
		if def == skip {
			alone[fmt.Sprint(i)] = c
		}
		fields = append(fields, formField{Key: fmt.Sprint(i), Label: c, Kind: fChoice, Options: options, Value: def})
	}
	skipped := func(v map[string]string) string { // those that were not mapped by hand
		var left []string
		for i := range fileCols {
			if c, ok := alone[fmt.Sprint(i)]; ok && v[fmt.Sprint(i)] == skip {
				left = append(left, c)
			}
		}
		if len(left) == 0 {
			return ""
		}
		return "⚠ " + fit("Skipped, "+o.Table.Name+" has no column of that name: "+strings.Join(left, ", "), 76)
	}
	fields = append(fields, formField{Kind: fLabel, Show: func(v map[string]string) bool { return skipped(v) != "" }})
	f := newForm("Import "+filepath.Base(path), fields, func(v map[string]string) tea.Cmd {
		o.Mapping = map[string]string{}
		for i, c := range fileCols {
			if v[fmt.Sprint(i)] != skip {
				o.Mapping[c] = v[fmt.Sprint(i)]
			}
		}
		for _, c := range fileCols { // importer: a listed empty value skips the column
			if _, ok := o.Mapping[c]; !ok {
				o.Mapping[c] = ""
			}
		}
		return w.startImport(path, o)
	})
	f.submit = "Enter: import"
	warning := f.fields[len(f.fields)-1]
	warning.Value = skipped(f.values())
	f.onChange = func(_ string, v map[string]string) { warning.Value = skipped(v) }
	f.validate = func(v map[string]string) error { // two file columns into one table column would fail mid-import
		from := map[string]string{}
		fold := strings.ToLower
		if o.Documents {
			fold = strings.Clone
		}
		for i, c := range fileCols {
			t := v[fmt.Sprint(i)]
			if t == skip || t == "" {
				continue
			}
			if prev, dup := from[fold(t)]; dup {
				return fmt.Errorf("file columns %q and %q both map to %q", prev, c, t)
			}
			from[fold(t)] = c
		}
		if len(from) == 0 {
			return fmt.Errorf("every file column is skipped: pick a table column for at least one")
		}
		return nil
	}
	w.a.push(f)
	return nil
}

func (w *Workspace) startImport(path string, o importer.Options) tea.Cmd {
	// importing writes to the table, so it goes through safe mode like any other write
	gate := []db.Statement{{Text: map[bool]string{false: "IMPORT " + path + " INTO " + o.Table.Name, true: "IMPORT " + path}[o.Source == "sql"]}}
	run := func(drop func()) tea.Cmd {
		var rows int64
		note := ""
		o.Note = func(n string) { note = "; " + n }
		return w.job("import "+filepath.Base(path), func(ctx context.Context, sess db.Session, report func(func() tea.Cmd)) error {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			err = importer.Run(ctx, sess, f, o, func(p importer.Progress) {
				rows = p.Rows
				unit := map[bool]string{false: "rows", true: "statements"}[o.Source == "sql"]
				report(func() tea.Cmd { return w.a.say("importing… %d %s in %d batches", p.Rows, unit, p.Batches) })
			})
			if err != nil { // a part of the rows may be there
				match := oneTable(o.Table)
				if o.Source == "sql" {
					match = anyTable
				}
				report(func() tea.Cmd { return w.rowsChanged(nil, match) })
			}
			return err
		}, func() (string, tea.Cmd) {
			var cmds []tea.Cmd
			later := ""
			// the rows are there: what the user agreed to lose goes, what was edited meanwhile stays
			drop()
			if o.CreateTable || o.Documents || o.Source == "sql" { // on a document engine a new collection, or new fields
				w.forget(nil)
				cmds = append(cmds, w.sb.load())
			}
			for _, t := range w.tabs {
				tt, ok := t.(*tableTab)
				switch {
				case !ok || tt.ref != o.Table:
				case tt.grid.Editing() || w.sends(tt): // a load would close the cell editor, or mix up the edits that are being sent
					later = "; reload " + o.Table.Name + " to see them"
				default:
					tt.carry = true // what was edited while the import ran
					cmds = append(cmds, tt.load())
				}
			}
			if o.Source == "sql" { // the file names its own tables
				cmds = append(cmds, w.rowsChanged(nil, func(ref db.ObjRef) bool { return ref != o.Table }))
				return "ran " + plural(int(rows), "statement") + " of " + filepath.Base(path) + later, tea.Batch(cmds...)
			}
			return fmt.Sprintf("processed %d rows into %s%s%s", rows, o.Table.Name, note, later), tea.Batch(cmds...)
		})
	}
	if w.jobCancel != nil || w.elsewhere() != nil { // the job is refused: no reason to ask anything
		return run(func() {})
	}
	tabs := w.tablesOf(o.Table)
	if w.conn.ReadOnly && db.WritesRefused(w.caps.Lexer(), gate) { // refused by gate
		tabs = nil
	}
	return w.askLosing(tabs, func(drop func()) tea.Cmd {
		return w.gate(gate, func() tea.Cmd { return run(drop) })
	})
}
