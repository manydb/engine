package tools

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #927: SQL Server makes up another name for an unnamed constraint in every schema.
func TestUnnamedUniqueConstraints(t *testing.T) {
	uq := func(name string, auto bool, cols ...string) db.Index {
		return db.Index{Name: name, Columns: cols, Unique: true, Constraint: "UNIQUE NONCLUSTERED", AutoName: auto}
	}
	def := func(ixs ...db.Index) db.TableDef {
		return db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}, {Name: "b", Type: "int"}}, Indexes: ixs}
	}
	for _, c := range []struct {
		o, t db.TableDef
		want string
	}{
		{def(uq("UQ__t__1", true, "a")), def(uq("UQ__t__2", true, "a")), "UQ__t__1"},
		{def(uq("mine", false, "a")), def(uq("UQ__t__2", true, "a")), "mine"},
		{def(uq("mine", false, "a")), def(uq("yours", false, "a")), "yours"}, // two names that people gave
		{def(uq("UQ__t__1", true, "b")), def(uq("UQ__t__2", true, "a")), "UQ__t__2"},
		{def(db.Index{Name: "ix", Columns: []string{"a"}, Unique: true}), def(uq("UQ__t__2", true, "a")), "UQ__t__2"},
	} {
		if got := align(c.o, c.t).Indexes[0].Name; got != c.want {
			t.Errorf("%v against %v: %s, want %s", c.o.Indexes, c.t.Indexes, got, c.want)
		}
	}
}

// #1132: the settings of a key go by its name, which is another one in every schema when the server made it up.
func TestKeySettings(t *testing.T) {
	type key struct {
		name, kind, def string
		auto            bool
		cols            []string
	}
	schema := func(name string, keys ...key) Schema {
		s, t := Schema{Name: name}, db.TableDef{Schema: name, Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}, {Name: "b", Type: "int"}}}
		for _, k := range keys {
			ix := db.Index{Name: k.name, Columns: k.cols, Unique: true, Primary: k.kind == "", AutoName: k.auto}
			if k.kind == "" {
				t.PrimaryKey, ix.Algorithm = k.cols, "clustered"
				if k.def == "NONCLUSTERED" {
					ix.Algorithm = "nonclustered"
				}
			} else {
				ix.Constraint, ix.Algorithm = "UNIQUE "+k.kind, strings.ToLower(k.kind)
			}
			t.Indexes = append(t.Indexes, ix)
			s.Objects = append(s.Objects, db.SchemaObject{Kind: "index settings", Table: "t", Name: k.name, Def: k.def, Setting: true})
		}
		s.Tables = []db.TableDef{t}
		return s
	}
	a, b, cl, non := []string{"a"}, []string{"b"}, "CLUSTERED", "NONCLUSTERED"
	for _, c := range []struct {
		from, to Schema
		want     NotPlanned
	}{
		{schema("x", key{"PK__1", "", non, true, a}, key{"UQ__1", non, "FILLFACTOR 70", true, b}), schema("y", key{"PK__2", "", non, true, a}, key{"UQ__2", non, "FILLFACTOR 70", true, b}), nil},
		{schema("x", key{"mine", "", non, false, a}), schema("y", key{"PK__2", "", non, true, a}), nil},
		{schema("x", key{"PK__1", "", "", true, a}), schema("y", key{"PK__2", "", non, true, a}), NotPlanned{"index settings: t.PK__1 (nothing here, NONCLUSTERED in the other schema)"}},
		{schema("x", key{"UQ__1", cl, "", true, a}), schema("y", key{"UQ__2", non, "FILLFACTOR 70", true, a}), NotPlanned{"index settings: t.UQ__1 (CLUSTERED here, NONCLUSTERED, FILLFACTOR 70 in the other schema)"}},
		{schema("x", key{"uq", cl, "", false, a}), schema("y", key{"uq", non, "", false, a}), NotPlanned{"index settings: t.uq (CLUSTERED here, NONCLUSTERED in the other schema)"}},
		{schema("x", key{"uq", cl, "", false, a}), schema("y", key{"uq", non, "", false, b}), nil}, // planned
		{schema("x", key{"UQ__1", cl, "", true, a}, key{"UQ__2", non, "", true, a}), schema("y", key{"UQ__3", non, "", true, a}, key{"UQ__4", cl, "", true, a}), nil},
		{schema("x", key{"u1", cl, "", false, a}), schema("y", key{"u1", cl, "", false, a}, key{"u2", non, "", false, b}), nil},
		{schema("x", key{"pk", "", "", false, a}), schema("y", key{"pk", "", non, false, a}, key{"UQ__2", cl, "", true, b}), NotPlanned{"index settings: t.pk (nothing here, NONCLUSTERED in the other schema), t.UQ__2 (nothing here, CLUSTERED in the other schema)"}}, // no room for a second one
	} {
		if got := restDiff(c.from, c.to); !slices.Equal(got, c.want) {
			t.Errorf("%+v against %+v: %q, want %q", c.from.Objects, c.to.Objects, got, c.want)
		}
	}
}

// #1149: a foreign key, and the settings of one and of a CHECK, whose name the server made up.
func TestUnnamedForeignKeys(t *testing.T) {
	type key struct {
		name, ref, del string
		auto           bool
	}
	schema := func(name string, set map[string]string, keys ...key) Schema {
		d := db.TableDef{Schema: name, Name: "c", Columns: []db.Column{{Name: "x", Type: "int"}}, Checks: []db.Check{{Name: "CK__" + name, Def: "CHECK ([x]>(0))"}}}
		for _, k := range keys {
			d.ForeignKeys = append(d.ForeignKeys, db.ForeignKey{Name: k.name, Columns: []string{"x"}, RefSchema: name, RefTable: k.ref, RefColumns: []string{"id"}, OnDelete: k.del, AutoName: k.auto})
		}
		s := Schema{Name: name, Tables: []db.TableDef{d}}
		for _, c := range slices.Sorted(maps.Keys(set)) {
			s.Objects = append(s.Objects, db.SchemaObject{Kind: "constraint settings", Table: "c", Name: c, Def: set[c], Setting: true})
		}
		return s
	}
	off := func(names ...string) map[string]string {
		m := map[string]string{}
		for _, n := range names {
			m[n] = "DISABLED"
		}
		return m
	}
	for i, c := range []struct {
		from, to Schema
		names    []string // of the keys of to
		left     NotPlanned
	}{
		{schema("a", off("CK__a", "FK__1"), key{"FK__1", "p", "", true}), schema("b", off("CK__b", "FK__2"), key{"FK__2", "p", "NO ACTION", true}), []string{"FK__1"}, nil},
		{schema("a", nil, key{"mine", "p", "", false}), schema("b", off("FK__2"), key{"FK__2", "p", "", true}), []string{"mine"}, NotPlanned{"constraint settings: c.mine (nothing here, DISABLED in the other schema)"}},
		{schema("a", nil, key{"FK__1", "p", "", true}), schema("b", nil, key{"yours", "p", "", false}), []string{"FK__1"}, nil},
		{schema("a", nil, key{"mine", "p", "", false}), schema("b", nil, key{"yours", "p", "", false}), []string{"yours"}, nil}, // two names that people gave
		{schema("a", nil, key{"FK__1", "p", "", true}), schema("b", nil, key{"FK__2", "p", "CASCADE", true}), []string{"FK__2"}, nil},
		{schema("a", nil, key{"FK__1", "p", "", true}), schema("b", nil, key{"FK__2", "q", "", true}), []string{"FK__2"}, nil},
		{schema("a", nil, key{"FK__1", "p", "", true}, key{"FK__2", "p", "", true}), schema("b", nil, key{"FK__3", "p", "", true}, key{"FK__4", "p", "", true}, key{"FK__5", "p", "", true}), []string{"FK__1", "FK__2", "FK__5"}, nil},
		{schema("a", nil, key{"mine", "p", "", false}), schema("b", nil, key{"FK__2", "p", "", true}, key{"mine", "p", "", false}), []string{"FK__2", "mine"}, nil},
	} {
		var got []string
		for _, fk := range align(c.from.Tables[0], inSchema(c.from, c.to)[0]).ForeignKeys {
			got = append(got, fk.Name)
		}
		if left := restDiff(c.from, c.to); !slices.Equal(got, c.names) || !slices.Equal(left, c.left) {
			t.Errorf("case %d: %q, want %q; left out %q, want %q", i, got, c.names, left, c.left)
		}
	}
}
