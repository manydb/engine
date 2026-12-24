package mssql

import (
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// #971: what an index carries and its options are made with it, and a computed column becomes a stored one in place.
func TestIndexOptionsAndPersisted(t *testing.T) {
	s := &sqlbase.Session{E: engine}
	table := func(options, key, extra string) *db.TableDef {
		return &db.TableDef{Schema: "dbo", Name: "t", Exact: true, Columns: []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "c]d", OrigName: "c]d", Type: "int"}, {Name: "x", OrigName: "x", Type: "int", Nullable: true, Extra: extra}},
			Indexes: []db.Index{{Name: "ix", Columns: []string{key}, Condition: "[a]>(0)", Options: options}}}
	}
	row := func(name string, primary, unique bool, col string, desc, included bool, fill int64) []any {
		return []any{name, unique || primary, primary, "NONCLUSTERED", "([a]>(0))", col, unique, nil, desc, included, fill, false, false, nil}
	}
	read := readIndexes([][]any{row("pk", true, false, "a", true, false, 90), row("columns", false, false, "a", false, true, 0), row("ix", false, false, "a", true, false, 80), row("ix", false, false, "c]d", false, true, 80), row("ix", false, false, "x", false, true, 80),
		row("plain", false, false, "x", false, false, 0), row("uq", false, true, "a", true, false, 70)})
	if len(read) != 4 || read[0].Columns[0] != "a" || read[0].Options != "" || read[2].Options != "" || read[3].Columns[0] != "a DESC" || read[3].Options != "" || read[3].Constraint != "UNIQUE NONCLUSTERED" {
		t.Fatalf("%+v", read)
	}
	carries := read[1].Options
	const made = "CREATE INDEX [ix] ON [dbo].[t] ([a] DESC) INCLUDE ([c]]d], [x]) WHERE [a]>(0) WITH (FILLFACTOR = 80)"
	for _, c := range []struct {
		old, new *db.TableDef
		want     string
	}{
		{table("", "a", "AS ([a]+(1))"), table(carries, "a DESC", "AS ([a]+(1))"), "DROP INDEX [ix] ON [dbo].[t]|" + made},
		{table(carries, "a DESC", ""), table(carries, "a DESC", ""), ""},
	} {
		sts, err := s.PlanTable(c.old, c.new)
		var got []string
		for _, st := range sts {
			got = append(got, st.Text)
		}
		if err != nil || strings.Join(got, "|") != c.want {
			t.Errorf("%q %v, want %q", got, err, c.want)
		}
	}
	// a form does not know the options: an index with other columns keeps them
	form := table("", "x", "")
	form.Exact = false
	if sts, err := s.PlanTable(table(carries, "a DESC", ""), form); err != nil || len(sts) != 2 || !strings.HasSuffix(sts[1].Text, "([x]) INCLUDE ([c]]d]) WHERE [a]>(0) WITH (FILLFACTOR = 80)") {
		t.Error(sts, err)
	}
	for _, c := range [][3]string{{"AS (1)", "AS (1) PERSISTED", " ADD PERSISTED"}, {"AS (1) PERSISTED", "AS (1)", " DROP PERSISTED"}, {"AS (1)", "AS (1)", ""}} {
		got := alterColumn("[t]", db.Column{Name: "x", Extra: c[0]}, db.Column{Name: "x", Extra: c[1], Nullable: true})
		if want := "ALTER TABLE [t] ALTER COLUMN [x]" + c[2]; c[2] == "" && got != "" || c[2] != "" && got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if engine.DDLRules.FixedExtra("AS (1) PERSISTED") != "AS (1)" {
		t.Error("an expression counts as another one when it is stored")
	}
}
