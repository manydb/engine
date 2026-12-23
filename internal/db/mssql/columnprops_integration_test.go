package mssql

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

// A change of the type or NULL keeps the data mask, the collation and SPARSE, and Extra shows them.
func TestIntegrationTypeChangeKeepsProperties(t *testing.T) {
	s := open(t, nil)
	if _, err := s.Exec(ctx, `CREATE TABLE props (id int IDENTITY(1,1) PRIMARY KEY, code varchar(10) COLLATE Latin1_General_BIN NOT NULL,
		email varchar(50) MASKED WITH (FUNCTION = 'partial(1,"it''s",0)') NULL, sp int SPARSE NULL,
		full_one varchar(20) COLLATE Latin1_General_BIN SPARSE MASKED WITH (FUNCTION = 'email()') NULL)`, 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: "props", Kind: db.KindTable}
	read := func() *db.TableDef {
		t.Helper()
		d := &db.TableDef{Name: "props"}
		var err error
		if d.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		d.Indexes, _ = s.Indexes(ctx, ref)
		for i := range d.Columns {
			d.Columns[i].OrigName = d.Columns[i].Name
		}
		return d
	}
	old := read()
	want := []string{"IDENTITY(1,1)", "COLLATE Latin1_General_BIN", `MASKED WITH (FUNCTION = 'partial(1,"it''s",0)')`, "SPARSE", "COLLATE Latin1_General_BIN SPARSE MASKED WITH (FUNCTION = 'email()')"}
	check := func(when string, d *db.TableDef) {
		t.Helper()
		for i, c := range d.Columns {
			if !strings.EqualFold(strings.ReplaceAll(c.Extra, " ", ""), strings.ReplaceAll(want[i], " ", "")) {
				t.Errorf("%s: %s has %q, want %q", when, c.Name, c.Extra, want[i])
			}
		}
	}
	check("as created", old)
	next := *old
	next.Columns = append([]db.Column(nil), old.Columns...)
	next.Columns[1].Type, next.Columns[2].Type, next.Columns[3].Type, next.Columns[4].Type = "varchar(30)", "varchar(80)", "bigint", "nvarchar(40)"
	next.Columns[1].Nullable = true
	st, err := s.PlanTable(old, &next)
	if err != nil || len(st) != 4 {
		t.Fatalf("%v %v", st, err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	got := read()
	check("after the change", got)
	if got.Columns[1].Type != "varchar(30)" || !got.Columns[1].Nullable || got.Columns[3].Type != "bigint" || got.Columns[4].Type != "nvarchar(40)" {
		t.Errorf("types %+v", got.Columns)
	}
	// the mask alone can be edited in Extra, the identity cannot
	edit := *got
	edit.Columns = append([]db.Column(nil), got.Columns...)
	edit.Columns[2].Extra = "MASKED WITH (FUNCTION = 'default()')"
	if st, err = s.PlanTable(got, &edit); err != nil || len(st) != 1 {
		t.Fatalf("%v %v", st, err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	want[2] = "MASKED WITH (FUNCTION = 'default()')"
	check("after the mask was edited", read())
	edit.Columns[0].Extra = "IDENTITY(5,1)"
	if _, err = s.PlanTable(got, &edit); err == nil {
		t.Error("an identity cannot be changed in place")
	}
	// what CREATE TABLE is rebuilt from keeps them too
	ddl, err := s.DDL(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "DROP TABLE props", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, ddl, 0); err != nil {
		t.Fatalf("%v\n%s", err, ddl)
	}
	check("made again from its DDL", read())
}
