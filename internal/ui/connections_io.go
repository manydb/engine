// connections_io.go: Exporting and importing connections, and opening a connection target.

package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// exportConns is x on the welcome screen: all connections, or one group, to a passphrase-protected file.
func (w *welcome) exportConns() tea.Cmd {
	scopes := []string{"all"}
	scopes = append(scopes, config.Groups(w.a.d.Conns)...)
	w.a.push(newForm("Export connections", []formField{
		{Key: "scope", Label: "What", Kind: fChoice, Options: scopes, Value: "all"},
		{Key: "path", Label: "File", Kind: fText, Value: "connections.wtdb"},
		{Key: "pass", Label: "Passphrase", Kind: fSecret, Hint: "required with passwords; empty writes plain TOML"},
		{Key: "pw", Label: "Include passwords", Kind: fBool, Value: "false"},
	}, func(v map[string]string) tea.Cmd {
		group := v["scope"]
		if group == "all" {
			group = ""
		}
		cs, left := config.Exportable(w.a.d.Conns, group)
		path := strings.TrimSpace(v["path"])
		return w.a.ifFree(func() tea.Cmd {
			said := fmt.Sprintf("exported %s to %s", plural(len(cs), "connection"), path)
			if left > 0 {
				said = fmt.Sprintf("exported %s, left out %d from a connection source: %s", plural(len(cs), "connection"), left, path)
			}
			return w.a.saveFile(path, func(f io.Writer) error { return config.ExportConnections(f, cs, v["pass"], v["pw"] == "true") }, said)
		}, path)
	}).checked(func(v map[string]string) error {
		if strings.TrimSpace(v["path"]) == "" {
			return errors.New("file name required")
		}
		if v["pw"] == "true" && v["pass"] == "" {
			return errors.New("include passwords needs a passphrase")
		}
		return nil
	}))
	return nil
}

// importConns is I on the welcome screen. Names already taken get " (imported)" appended.
func (w *welcome) importConns() tea.Cmd {
	var cs []config.Connection // what verify read
	var dropped []string
	f := newForm("Import connections", []formField{
		{Key: "path", Label: "File", Kind: fText},
		{Key: "pass", Label: "Passphrase", Kind: fSecret},
	}, func(v map[string]string) tea.Cmd {
		old := slices.Clone(w.a.d.Conns)
		added, renamed := config.Imported(old, cs)
		w.a.d.Conns = append(w.a.d.Conns, added...)
		if err := w.a.saveConns(); err != nil {
			w.a.d.Conns = old // nothing reached connections.toml: show nothing imported
			return w.a.fail(err)
		}
		msg := "imported " + plural(len(cs), "connection")
		var lines []string // in a window: the status line would cut the lists
		if len(renamed) > 0 {
			lines = append(append(lines, "Renamed, the name was taken:"), renamed...)
		}
		if len(dropped) > 0 { // password_cmd, bootstrap and key files from a shared file are not trusted
			lines = append(append(lines, "Left out for safety:"), dropped...)
		}
		if len(lines) > 0 {
			w.a.push(&textViewDlg{title: "I" + msg[1:], lines: cleanLines(lines)}) // the names are the file's
		}
		return tea.Batch(w.a.did("%s", msg), w.a.listChanged(old, append(old, added...)))
	})
	f.validate = w.a.connsIdle
	f.verify = func(v map[string]string) (func() error, func()) { // a missing file or a wrong passphrase keeps the form open
		var got []config.Connection
		var left []string
		return func() error {
			f, err := os.Open(strings.TrimSpace(v["path"]))
			if err != nil {
				return err
			}
			defer f.Close()
			got, left, err = config.ImportConnectionsOpts(f, v["pass"], false)
			return err
		}, func() { cs, dropped = got, left }
	}
	w.a.push(f)
	return nil
}

// openAliases maps the spellings a URL may use for operation= to a filter operator.
var openAliases = map[string]string{"eq": "=", "equal": "=", "equals": "=", "ne": "<>", "neq": "<>", "!=": "<>", "gt": ">", "lt": "<", "gte": ">=", "lte": "<=",
	"contain": "Contains", "contains": "Contains", "like": "LIKE", "in": "IN", "isnull": "IS NULL", "isnotnull": "IS NOT NULL", "startswith": "Has prefix", "endswith": "Has suffix"}

// openTarget opens the table a URL named (schema, table), filtered by column / operation / value;
// condition "or" joins the filters with OR.
func (w *Workspace) openTarget(t config.OpenTarget) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	ref := db.ObjRef{Schema: t.Schema, Name: t.Table, Kind: db.KindTable}
	if ref.Schema == "" && w.caps.Schemas {
		ref.Schema = w.sess.CurrentSchema()
	}
	var use tea.Cmd
	if w.caps.Schemas && ref.Schema != w.sb.schema { // the sidebar, status line and editor follow the URL's schema
		use = w.useSchema(ref.Schema)
	}
	if t.Column == "" {
		return tea.Batch(use, w.openObject(ref, false))
	}
	if t.Column == db.RawColumn || strings.IndexFunc(t.Column, unicode.IsControl) >= 0 {
		return w.a.fail(fmt.Errorf("the URL names an invalid filter column"))
	}
	op := orDefault(t.Operation, "=")
	if a, ok := openAliases[strings.ToLower(op)]; ok {
		op = a
	}
	for _, o := range db.Operators(w.caps.Dialect) {
		if strings.EqualFold(o, op) {
			op = o
		}
	}
	fs := db.FilterSet{Or: strings.EqualFold(t.Condition, "or"), Filters: []db.Filter{{Column: t.Column, Op: op, Value: t.Value, Enabled: true}}}
	caps := w.caps
	return tea.Batch(use, w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg { // check the column first, as the web does
		cols, err := fetchColumns(ctx, sess, caps, ref)
		return openTargetMsg{ref: ref, fs: fs, cols: cols, err: err}
	}))
}

type openTargetMsg struct {
	ref  db.ObjRef
	fs   db.FilterSet
	cols []db.Column
	err  error
}

// openChecked opens the URL's filtered table once its columns are known; an unknown filter column is refused here,
// not left to fail on the server as a generic query error.
func (w *Workspace) openChecked(m openTargetMsg) tea.Cmd {
	if m.err == nil && len(m.cols) > 0 {
		col := m.fs.Filters[0].Column
		if !slices.ContainsFunc(m.cols, func(c db.Column) bool { return c.Name == col }) {
			return w.a.fail(fmt.Errorf("the URL filters on column %q, which %s does not have", col, m.ref.Name))
		}
	}
	return w.openFiltered(m.ref, m.fs)
}
