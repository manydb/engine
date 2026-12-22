package web

import (
	"context"
	"manydb/internal/db"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

func (s *Server) datatypes(ss *session, r *http.Request) (any, error) {
	t := db.DataTypesOf(ss.o.Sess)
	if t == nil {
		t = []string{}
	}
	return map[string]any{"types": t}, nil
}

// structurePlan plans a whole-table definition change ({old, new}; old null = create) through the driver's
// PlanTable, the call the terminal UI's structure editor makes, and stores it for /apply.
func (s *Server) structurePlan(ss *session, r *http.Request) (any, error) {
	var req struct {
		Old *db.TableDef
		New *db.TableDef
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.New == nil || strings.TrimSpace(req.New.Name) == "" {
		return nil, bad("new.Name is required")
	}
	if len(req.New.Columns) == 0 {
		return nil, bad("a table needs at least one column")
	}
	for _, c := range req.New.Columns {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Type) == "" {
			return nil, bad("every column needs a name and a data type")
		}
	}
	if err := checkTableDef(req.New); err != nil {
		return nil, err
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	old := req.Old
	if live := ss.liveTableDef(ctx, req.Old, req.New); live != nil {
		if what := changedSince(req.Old, live); what != "" { // the draft does not know it, so the plan would drop it or put it back
			return nil, bad("the table was changed since you opened it (%s): press Reload, then make your change again", what)
		}
		old = live // never trust the client's copy of what the table looks like now
	} else if req.Old != nil && req.Old.Name != "" { // an ALTER of a table the server does not have: say so now, not at /apply
		return nil, bad("no table %q to change", req.Old.Name)
	}
	stmts, err := ss.o.Sess.PlanTable(old, req.New)
	if err != nil {
		return nil, bad("%v", err)
	}
	if len(stmts) == 0 {
		return nil, bad("no structure changes")
	}
	return ss.storePlan(stmts, "", nil)
}

// changedSince names the first column, index or foreign key that differs between the definition the client's draft
// started from and the live table, "" when they agree. A client that sends no columns in old has nothing to compare.
func changedSince(old, live *db.TableDef) string {
	if old == nil || len(old.Columns) == 0 {
		return ""
	}
	typ := map[string]string{}
	for _, c := range old.Columns {
		typ[c.Name] = c.Type
	}
	for _, c := range live.Columns {
		t, ok := typ[c.Name]
		if !ok {
			return "column " + c.Name + " is new"
		}
		if strings.TrimSpace(t) != strings.TrimSpace(c.Type) {
			return "column " + c.Name + " is now " + c.Type
		}
		delete(typ, c.Name)
	}
	for _, c := range old.Columns {
		if _, gone := typ[c.Name]; gone {
			return "column " + c.Name + " is gone"
		}
	}
	names := func(d *db.TableDef) (ix, fk []string) {
		for _, x := range d.Indexes {
			if !x.Primary {
				ix = append(ix, x.Name)
			}
		}
		for _, x := range d.ForeignKeys {
			fk = append(fk, x.Name)
		}
		return
	}
	oi, of := names(old)
	li, lf := names(live)
	for _, x := range []struct {
		kind     string
		old, now []string
	}{{"index", oi, li}, {"foreign key", of, lf}} {
		for _, n := range x.now {
			if !slices.Contains(x.old, n) {
				return strings.TrimSpace(x.kind+" "+n) + " is new"
			}
		}
		for _, n := range x.old {
			if !slices.Contains(x.now, n) {
				return strings.TrimSpace(x.kind+" "+n) + " is gone"
			}
		}
	}
	return ""
}

// liveTableDef is the table's current definition read from the server (what the terminal UI's oldDef holds),
// for the table the edit starts from (old.Name, else new.Name); nil when that table does not exist.
func (ss *session) liveTableDef(ctx context.Context, old, nw *db.TableDef) *db.TableDef {
	sess := ss.o.Sess
	schema, name := nw.Schema, nw.Name
	if old != nil && old.Name != "" {
		schema, name = old.Schema, old.Name
	}
	if schema == "" {
		schema = sess.CurrentSchema()
	}
	exists := false
	if objs, err := sess.Objects(ctx, schema); err == nil {
		for _, o := range objs {
			if o.Name == name && o.Kind == db.KindTable {
				exists = true
			}
		}
	}
	if !exists {
		return nil
	}
	ref := db.ObjRef{Schema: schema, Name: name, Kind: db.KindTable}
	cols, err := sess.Columns(ctx, ref)
	if err != nil {
		return nil
	}
	d := &db.TableDef{Schema: schema, Name: name}
	for _, c := range cols {
		c.OrigName = c.Name
		c.FK = nil
		d.Columns = append(d.Columns, c)
		if c.PK {
			d.PrimaryKey = append(d.PrimaryKey, c.Name)
		}
	}
	caps := sess.Caps()
	if caps.Indexes {
		if ixs, err := sess.Indexes(ctx, ref); err == nil {
			for _, ix := range ixs {
				if !ix.Primary {
					d.Indexes = append(d.Indexes, ix)
				}
			}
		}
	}
	if caps.ForeignKeys {
		if fks, err := sess.ForeignKeys(ctx, ref); err == nil {
			d.ForeignKeys = fks
		}
	}
	return d
}

var columnTypeRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_ ]*(\(\s*\d+(\s*,\s*\d+)?\s*\))?(\[\])?$`)

// validColumnType accepts a plain SQL type name with optional length / precision and array suffix, so a
// client cannot smuggle SQL into CREATE TABLE / ALTER TABLE through a type.
func validColumnType(t string) bool { return len(t) <= 64 && columnTypeRE.MatchString(t) }

var quotedRE = regexp.MustCompile(`'(?:[^']|'')*'`)

// fkActions are the referential actions a foreign key may name; the planners write them into the DDL as they are.
var fkActions = map[string]bool{"": true, "NO ACTION": true, "RESTRICT": true, "CASCADE": true, "SET NULL": true, "SET DEFAULT": true}

// sqlFragment is a client-written piece of SQL the planners embed raw (a default, an index expression or condition):
// it may be an expression, but not end the statement or hide the rest of it, which would slip a second
// statement past the safe-mode gate under the ALTER/CREATE it classifies.
func sqlFragment(what, s string) error {
	s = quotedRE.ReplaceAllString(s, "''") // a ; inside a string literal ('a;b') is data
	if strings.Contains(s, ";") || strings.Contains(s, "--") || strings.Contains(s, "/*") {
		return bad("%s %q may not contain ; -- or /*", what, s)
	}
	return nil
}

// checkTableDef validates every client-supplied part of a definition the planners put into DDL unquoted.
func checkTableDef(d *db.TableDef) error {
	for _, c := range d.Columns {
		if !validColumnType(strings.TrimSpace(c.Type)) {
			return bad("invalid data type %q for column %q", c.Type, c.Name)
		}
		if err := sqlFragment("the default of "+c.Name, c.Default); err != nil {
			return err
		}
		if err := sqlFragment("the extra of "+c.Name, c.Extra); err != nil {
			return err
		}
	}
	for _, fk := range d.ForeignKeys {
		if !fkActions[strings.ToUpper(strings.TrimSpace(fk.OnUpdate))] || !fkActions[strings.ToUpper(strings.TrimSpace(fk.OnDelete))] {
			return bad("foreign key actions must be NO ACTION, RESTRICT, CASCADE, SET NULL or SET DEFAULT")
		}
	}
	for _, ix := range d.Indexes {
		for _, c := range ix.Columns {
			if err := sqlFragment("index column", c); err != nil {
				return err
			}
		}
		if err := sqlFragment("index condition", ix.Condition); err != nil {
			return err
		}
		if err := sqlFragment("index method", ix.Algorithm); err != nil {
			return err
		}
	}
	return nil
}
