package tools

import (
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
