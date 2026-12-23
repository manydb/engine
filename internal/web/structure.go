package web

import (
	"context"
	"manydb/internal/db"
	"net/http"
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
	ctx, cancel := ss.ctx(r)
	defer cancel()
	old := req.Old
	if live := ss.liveTableDef(ctx, req.Old, req.New); live != nil {
		if what := db.ChangedSince(req.Old, live); what != "" { // the draft does not know it, so the plan would drop it or put it back
			return nil, bad("the table was changed since you opened it (%s): press Reload, then make your change again", what)
		}
		old = live // never trust the client's copy of what the table looks like now
	} else if req.Old != nil && req.Old.Name != "" { // an ALTER of a table the server does not have: say so now, not at /apply
		return nil, bad("no table %q to change", req.Old.Name)
	}
	for _, c := range req.New.Columns {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Type) == "" && !untyped(old, c) {
			return nil, bad("every column needs a name and a data type")
		}
	}
	if err := checkTableDef(ss.o.Sess.Caps().Lexer(), req.New, old); err != nil {
		return nil, err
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

// untyped: the column has no type in the table either, which SQLite allows.
func untyped(old *db.TableDef, c db.Column) bool {
	return old != nil && c.OrigName != "" && slices.ContainsFunc(old.Columns, func(o db.Column) bool { return o.Name == c.OrigName && o.Type == "" })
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

// fkActions are the referential actions a foreign key may name; the planners write them into the DDL as they are.
var fkActions = map[string]bool{"": true, "NO ACTION": true, "RESTRICT": true, "CASCADE": true, "SET NULL": true, "SET DEFAULT": true}

// sqlFragment is a client-written piece of SQL the planners embed raw (a default, an index expression or condition): it may be
// any expression, but not end the statement, hide the rest of it, or leave its own place (DEFAULT 0, DROP COLUMN b), which
// would slip something past the preview's reader and the safe-mode gate under the ALTER/CREATE it classifies.
func sqlFragment(dialect, what, s string) error {
	if err := db.CheckFragment(dialect, s); err != nil {
		return bad("%s %q: %v", what, s, err)
	}
	return nil
}

// checkTableDef validates every client-supplied part of a definition the planners put into DDL unquoted. What live, the
// table as the server has it (nil: a new table), says itself needs no check. dialect is Capabilities.Lexer.
func checkTableDef(dialect string, d, live *db.TableDef) error {
	was, wasIx, options := map[string]db.Column{}, map[string]db.Index{}, map[string]bool{"": true}
	if live != nil {
		for _, c := range live.Columns {
			was[c.Name] = c
		}
		for _, x := range live.Indexes {
			wasIx[x.Name] = x
			options[x.Options] = true
		}
		for _, x := range live.ForeignKeys {
			options[x.Options] = true
		}
	}
	for _, c := range d.Columns {
		o, known := was[c.OrigName]
		if !known || c.Type != o.Type {
			if err := db.CheckType(dialect, strings.TrimSpace(c.Type)); err != nil {
				return bad("invalid data type %q for column %q: %v", c.Type, c.Name, err)
			}
		}
		for _, f := range [][3]string{{"default", c.Default, o.Default}, {"extra", c.Extra, o.Extra}} {
			if known && f[1] == f[2] {
				continue
			}
			if err := sqlFragment(dialect, "the "+f[0]+" of "+c.Name, f[1]); err != nil {
				return err
			}
		}
	}
	for _, fk := range d.ForeignKeys {
		if !fkActions[strings.ToUpper(strings.TrimSpace(fk.OnUpdate))] || !fkActions[strings.ToUpper(strings.TrimSpace(fk.OnDelete))] {
			return bad("foreign key actions must be NO ACTION, RESTRICT, CASCADE, SET NULL or SET DEFAULT")
		}
		if !options[fk.Options] { // of any key of the table: it may have a new name
			if err := sqlFragment(dialect, "the options of "+fk.Name, fk.Options); err != nil {
				return err
			}
		}
	}
	for _, ix := range d.Indexes {
		o := wasIx[ix.Name]
		for _, c := range ix.Columns {
			if slices.Contains(o.Columns, c) || isColumn(d, c) {
				continue
			}
			if err := sqlFragment(dialect, "index column", c); err != nil {
				return err
			}
		}
		if ix.Condition != o.Condition {
			if err := sqlFragment(dialect, "index condition", ix.Condition); err != nil {
				return err
			}
		}
		if !options[ix.Options] {
			if err := sqlFragment(dialect, "index options", ix.Options); err != nil {
				return err
			}
		}
		if err := sqlFragment(dialect, "index method", ix.Algorithm); err != nil {
			return err
		}
	}
	return nil
}

// isColumn: the planners quote a name that is a column.
func isColumn(d *db.TableDef, name string) bool {
	return slices.ContainsFunc(d.Columns, func(c db.Column) bool { return c.Name == name })
}
