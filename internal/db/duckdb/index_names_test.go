package duckdb

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestIndexNames(t *testing.T) {
	s := open(t, false)
	names := []string{"id", "name", "order", "a b", `a"b`, "Ünï", "select", "a,b", "it's", "[x]", "Up", "(p)", "x DESC"}
	def := &db.TableDef{Name: "odd names", PrimaryKey: []string{"id"}}
	for _, n := range names {
		def.Columns = append(def.Columns, db.Column{Name: n, Type: "INTEGER", Nullable: n != "id", PK: n == "id"})
		def.Indexes = append(def.Indexes, db.Index{Name: "on " + n, Columns: []string{n}})
	}
	def.Indexes = append(def.Indexes, db.Index{Name: "all", Columns: names, Unique: true}, db.Index{Name: "expr", Columns: []string{`(lower(CAST("a b" AS VARCHAR) || ', x'))`, "name"}})
	ref := db.ObjRef{Schema: "main", Name: def.Name, Kind: db.KindTable}
	apply := func(old, new *db.TableDef) []db.Statement {
		t.Helper()
		st, err := s.PlanTable(old, new)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	read := func() *db.TableDef {
		t.Helper()
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		d := &db.TableDef{Schema: "main", Name: ref.Name, PrimaryKey: []string{"id"}}
		for _, c := range cols {
			c.OrigName = c.Name
			d.Columns = append(d.Columns, c)
		}
		if d.Indexes, err = s.Indexes(ctx, ref); err != nil {
			t.Fatal(err)
		}
		return d
	}
	index := func(d *db.TableDef, name string) *db.Index {
		t.Helper()
		i := slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == name })
		if i < 0 {
			t.Fatalf("no index %s in %+v", name, d.Indexes)
		}
		return &d.Indexes[i]
	}
	apply(nil, def)
	old := read()
	for _, n := range names {
		if got := index(old, "on "+n).Columns; !reflect.DeepEqual(got, []string{n}) {
			t.Errorf("index on %s reads as %q", n, got)
		}
	}
	if got := index(old, "all").Columns; !reflect.DeepEqual(got, names) {
		t.Errorf("read as %q", got)
	}
	// renamed, one after the other: only that one is made again, on the same columns
	for _, name := range []string{"on name", "on a,b", "all", "expr"} {
		old, next := read(), read()
		ix := index(next, name)
		was := slices.Clone(ix.Columns)
		ix.Name += " 2"
		if st := apply(old, next); len(st) != 2 {
			t.Errorf("renaming %s: %+v", name, st)
		}
		if got := index(read(), name+" 2").Columns; !reflect.DeepEqual(got, was) {
			t.Errorf("%s was on %q and is on %q", name, was, got)
		}
	}
	res, err := s.Exec(ctx, "SELECT count(*) FROM duckdb_indexes() WHERE sql LIKE '%(''%'", 0)
	if err != nil || res.Rows[0][0] != int64(0) {
		t.Errorf("indexes on a constant: %v %v", res.Rows, err)
	}
	for _, c := range []string{`'name'`, `('"name"')`} {
		old, next := read(), read()
		next.Indexes = append(next.Indexes, db.Index{Name: "bad", Columns: []string{c, "id"}})
		if st, err := s.PlanTable(old, next); err == nil || !strings.Contains(err.Error(), "not a column") {
			t.Errorf("%s: %v %v", c, st, err)
		}
	}
}

func TestOddNamesEverywhere(t *testing.T) {
	s := open(t, false)
	do := func(st []db.Statement, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%v\n%+v", err, st)
		}
	}
	names := []string{"name", "order", "a b", `a"b`, "Ünï", "select"}
	for _, n := range names {
		do(s.PlanAdmin(db.OpCreateSchema, db.ObjRef{Name: n}, nil))
		def := &db.TableDef{Schema: n, Name: n}
		c := db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Schema: n, Name: n}}
		for _, col := range names {
			def.Columns = append(def.Columns, db.Column{Name: col, Type: "INTEGER", Nullable: col != n, PK: col == n})
			c.Set = append(c.Set, db.KeyVal{Col: col, Val: int64(1)})
		}
		do(s.PlanTable(nil, def))
		do(s.Plan([]db.Change{c}))
		c.ObjRef.Kind = db.KindTable
		do(s.PlanAdmin(db.OpClone, c.ObjRef, map[string]string{"new_name": n + " copy", "with_data": "true"}))
		do(s.PlanAdmin(db.OpRenameObject, db.ObjRef{Schema: n, Name: n + " copy", Kind: db.KindTable}, map[string]string{"new_name": n + " 2"}))
		copied := db.ObjRef{Schema: n, Name: n + " 2", Kind: db.KindTable}
		cols, err := s.Columns(ctx, copied)
		if err != nil || len(cols) != len(names) {
			t.Fatalf("%s: %+v %v", n, cols, err)
		}
		old, next := &db.TableDef{Schema: n, Name: copied.Name, Columns: cols}, &db.TableDef{Schema: n, Name: copied.Name}
		for _, col := range cols { // renamed, given another type and a default
			nc := col
			nc.OrigName, nc.Name = col.Name, col.Name+"!"
			nc.Type, nc.Default, nc.HasDef = "BIGINT", "7", true
			next.Columns = append(next.Columns, nc)
		}
		do(s.PlanTable(old, next))
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: copied, Sort: []db.Sort{{Column: n + "!"}}, Filters: db.FilterSet{Filters: []db.Filter{{Column: n + "!", Op: "=", Value: "1", Enabled: true}}}})
		if err != nil || len(res.Rows) != 1 || res.Columns[0].Name != "name!" {
			t.Fatalf("%s: %+v %v", n, res, err)
		}
		if keys, err := s.Indexes(ctx, c.ObjRef); err != nil || len(keys) != 1 || !reflect.DeepEqual(keys[0].Columns, []string{n}) {
			t.Errorf("key of %s: %+v %v", n, keys, err)
		}
	}
}
