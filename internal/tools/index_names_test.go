package tools

import (
	"context"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/duckdb"
)

// TestIndexesOnOddNames: a table and its indexes whose columns have names that need quotes keep them through the structure
// editor: what was changed is read back as it was asked for, and nothing else is changed.
func TestIndexesOnOddNames(t *testing.T) {
	names := []string{"id", "name", "order", "a b", `a"b`, "Ünï", "select", "a,b"}
	ctx := context.Background()
	check := func(t *testing.T, s db.Session, table string) {
		def := &db.TableDef{Schema: s.CurrentSchema(), Name: table, PrimaryKey: []string{"id"}}
		for _, n := range names {
			def.Columns = append(def.Columns, db.Column{Name: n, Type: "INTEGER", Nullable: n != "id", PK: n == "id"})
			if n != "id" {
				def.Indexes = append(def.Indexes, db.Index{Name: table + " on " + n, Columns: []string{n}})
			}
		}
		def.Indexes = append(def.Indexes, db.Index{Name: table + " all", Columns: names[1:], Unique: true})
		ref := db.ObjRef{Schema: def.Schema, Name: table, Kind: db.KindTable}
		apply := func(old, new *db.TableDef) {
			t.Helper()
			st, err := s.PlanTable(old, new)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				t.Fatalf("%v\n%+v", err, st)
			}
		}
		read := func() *db.TableDef {
			t.Helper()
			cols, err := s.Columns(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			d := &db.TableDef{Schema: ref.Schema, Name: table}
			for _, c := range cols {
				if c.OrigName = c.Name; c.PK {
					d.PrimaryKey = append(d.PrimaryKey, c.Name)
				}
				d.Columns = append(d.Columns, c)
			}
			if d.Indexes, err = s.Indexes(ctx, ref); err != nil {
				t.Fatal(err)
			}
			for i, ix := range d.Indexes { // as the editor shows and reads them
				is := func(n string) bool { return slices.ContainsFunc(cols, func(c db.Column) bool { return c.Name == n }) }
				d.Indexes[i].Columns = db.SplitKeys(db.JoinKeys(ix.Columns, is), is)
			}
			return d
		}
		on := func(d *db.TableDef) map[string][]string {
			m := map[string][]string{}
			for _, ix := range d.Indexes {
				if !ix.Primary {
					m[ix.Name] = ix.Columns
				}
			}
			return m
		}
		apply(nil, def)
		want := on(def)
		if got := on(read()); !reflect.DeepEqual(got, want) {
			t.Fatalf("made\n%q\nreads as\n%q", want, got)
		}
		for _, n := range []string{" on name", " on a b", " on a,b", " all"} { // renamed
			old, next := read(), read()
			i := slices.IndexFunc(next.Indexes, func(x db.Index) bool { return x.Name == table+n })
			next.Indexes[i].Name += " 2"
			want[table+n+" 2"] = want[table+n]
			delete(want, table+n)
			apply(old, next)
			if got := on(read()); !reflect.DeepEqual(got, want) {
				t.Fatalf("after renaming%s\nwant %q\ngot  %q", n, want, got)
			}
		}
		if s.Caps().Dialect == "duckdb" { // an indexed column cannot be renamed there
			return
		}
		old, next := read(), read() // a column renamed to another odd name
		next.Columns[2].Name = `group "x"`
		apply(old, next)
		for k, cols := range want {
			want[k] = slices.Clone(cols)
			for i := range cols {
				if cols[i] == "order" {
					want[k][i] = `group "x"`
				}
			}
		}
		if got := on(read()); !reflect.DeepEqual(got, want) {
			t.Fatalf("after renaming a column\nwant %q\ngot  %q", want, got)
		}
	}
	onEngines(t, func(t *testing.T, s db.Session, table, _ string) { check(t, s, table) })
	t.Run("duckdb", func(t *testing.T) {
		if _, err := osexec.LookPath("duckdb"); err != nil {
			t.Skip("the duckdb command-line tool is not installed")
		}
		d, _ := db.Lookup(config.DuckDB)
		s, err := d.Open(ctx, config.Connection{Driver: config.DuckDB, Database: filepath.Join(t.TempDir(), "t.duckdb")}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		check(t, s, "odd")
	})
}
