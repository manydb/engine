package tools

import (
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
