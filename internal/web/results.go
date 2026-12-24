package web

import (
	"context"
	"manydb/internal/db"
	"strings"
	"time"
)

// tableInfo says which table an editable query result reads, so the client can send /plan edits for it.
type tableInfo struct {
	Schema string   `json:"schema"`
	Name   string   `json:"name"`
	PK     []string `json:"pk"`
	Named  string   `json:"named,omitempty"` // the statement with the schema of the table written out: it reads this table also after the schema was switched
	Rest   bool     `json:"rest,omitempty"`  // the table has columns that are not in the result: a copy of a row reads them first (wholeResult)
}

// editableResult marks out editable when stmt is a plain single-table SELECT on a table with a primary key
// whose columns are all in the select list (db.EditableSelect + the pk check). The result is cached like a
// table page, so /plan works on it with the same resultId and row numbers.
func (ss *session) editableResult(ctx context.Context, run db.Session, tab, stmt string, res *db.Result, out *resultJSON) {
	sess := ss.o.Sess
	if !res.HasRows || ss.conn.ReadOnly || sess.Caps().NoEdit {
		return
	}
	schema, name, ok := db.EditableSelect(stmt, sess.Caps().NameDialect())
	if !ok {
		return
	}
	if schema == "" && run != sess && ss.otherNames(tab, run) {
		return // which table it read is not known here
	}
	if schema == "" {
		schema = sess.CurrentSchema()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	objs, err := sess.Objects(ctx, schema)
	if err != nil {
		return
	}
	found, ok := db.FindTable(objs, "", name, sess.Caps().Dialect) // objs is of that schema
	if !ok {
		return
	}
	name = found.Name
	ref := db.ObjRef{Schema: schema, Name: name, Kind: db.KindTable}
	cols, err := ss.columns(ctx, ref)
	if err != nil {
		return
	}
	have := map[string]bool{}
	for _, c := range res.Columns {
		have[c.Name] = true
	}
	pk := []string{}
	for _, c := range cols {
		if c.PK {
			if !have[c.Name] {
				return
			}
			pk = append(pk, c.Name)
		}
	}
	if len(pk) == 0 {
		return
	}
	*out = toJSON(res, sess.Caps().Dialect, cols)
	out.Editable = true
	out.ResultID = ss.put(&cached{ref: ref, cols: cols, res: res, stmt: stmt, tab: tab})
	out.Table = &tableInfo{Schema: schema, Name: name, PK: pk, Named: db.NameWhatWasRead(stmt, &db.Result{From: &ref}, sess.Caps()), Rest: db.RestColumns(sess.Caps(), cols, res.Columns)}
}

// checkSyntax enforces a Mongo query tab's syntax choice: "command" is a raw {...} document, "shell" is
// db.collection.method(...). Empty (or any other dialect) accepts both, as the driver tells them apart by the "{".
func checkSyntax(dialect, syntax, text string) error {
	if dialect != "mongo" || syntax == "" {
		return nil
	}
	cmd := strings.HasPrefix(strings.TrimSpace(text), "{")
	switch syntax {
	case "command":
		if !cmd {
			return bad("command syntax runs a {...} document; switch the tab to shell syntax to run db.collection.method(...)")
		}
	case "shell":
		if cmd {
			return bad("shell syntax runs db.collection.method(...); switch the tab to command syntax to run a {...} document")
		}
	default:
		return bad("unknown syntax %q (shell or command)", syntax)
	}
	return nil
}
