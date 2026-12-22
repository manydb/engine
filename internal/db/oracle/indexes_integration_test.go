package oracle

import (
	"slices"
	"testing"

	"manydb/internal/db"
)

func TestIntegrationIndexExpressions(t *testing.T) {
	s := open(t, nil)
	for _, q := range []string{`CREATE TABLE stuff (id NUMBER, name VARCHAR2(9), "low er" NUMBER)`, `CREATE INDEX stuff_i ON stuff (UPPER(name), id DESC, "low er")`} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
	ix, err := s.Indexes(ctx, ref)
	if err != nil || len(ix) != 1 || !slices.Equal(ix[0].Columns, []string{`UPPER("NAME")`, `"ID" DESC`, "low er"}) {
		t.Fatalf("%+v %v", ix, err)
	}
	// the definition read is one the planner can write again
	def := &db.TableDef{Schema: ref.Schema, Name: "THINGS", Columns: []db.Column{{Name: "ID", Type: "NUMBER"}, {Name: "NAME", Type: "VARCHAR2(9)"}, {Name: "low er", Type: "NUMBER"}}}
	ix[0].Name = "THINGS_I"
	def.Indexes = ix
	st, err := s.PlanTable(nil, def)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Error(err)
	}
}
