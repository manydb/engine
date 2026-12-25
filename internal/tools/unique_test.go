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

// #1150: a primary key keeps the name that somebody gave it, unless another table has that name while the plan runs. The down script knows
// the name that the up script used.
func TestKeyNameOfAnotherTable(t *testing.T) {
	table := func(name, key string, cols ...string) db.TableDef {
		return db.TableDef{Schema: "s", Name: name, PrimaryKey: cols, Columns: []db.Column{{Name: "a", Type: "int"}, {Name: "b", Type: "int"}}, Indexes: []db.Index{{Name: key, Primary: true, Unique: true, Columns: cols}}}
	}
	plan := func(o, n *db.TableDef) (out []db.Statement, err error) {
		switch {
		case o == nil:
			out = []db.Statement{{Text: "CREATE " + n.Name + " " + n.Indexes[0].Name}}
		case !slices.Equal(o.PrimaryKey, n.PrimaryKey):
			out = []db.Statement{{Text: "DROP " + o.Indexes[0].Name}, {Text: "ADD " + n.Indexes[0].Name}}
		}
		return out, nil
	}
	from := []db.TableDef{table("k", "kk", "a"), table("old", "PK_Orders", "a"), table("x", "one", "a"), table("y", "two", "a")}
	to := []db.TableDef{table("k", "kk", "a", "b"), table("orders", "pk_orders", "a"), table("x", "two", "a", "b"), table("y", "one", "a", "b"), table("PK_x", "free", "a")}
	m, err := PlanMigration(from, to, plan, MigrationOptions{Dialect: "mssql", Drops: true})
	if err != nil {
		t.Fatal(err)
	}
	up, down := texts(statements(m.Up)), texts(statements(m.Down))
	if want := []string{"CREATE PK_x free", "CREATE orders PK_orders_2", "DROP kk", "ADD kk", "DROP one", "ADD PK_x_2", "DROP two", "ADD PK_y", "DROP TABLE [s].[old]"}; !slices.Equal(up, want) {
		t.Errorf("up %q", up)
	}
	if want := []string{"CREATE old PK_Orders", "DROP kk", "ADD kk", "DROP PK_x_2", "ADD one", "DROP PK_y", "ADD two", "DROP TABLE [s].[orders]", "DROP TABLE [s].[PK_x]"}; !slices.Equal(down, want) {
		t.Errorf("down %q", down)
	}
	if to[1].Indexes[0].Name != "pk_orders" {
		t.Error("the schema that was read is changed")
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
