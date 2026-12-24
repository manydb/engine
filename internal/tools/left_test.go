package tools

import (
	"errors"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A table that cannot be planned is named, and the others are still compared, in the plan and in both files.
func TestDiffGoesOnWithoutARefusedTable(t *testing.T) {
	col := func(name, typ string) db.Column { return db.Column{Name: name, Type: typ} }
	table := func(name string, cols ...db.Column) db.TableDef {
		return db.TableDef{Schema: "s", Name: name, Columns: cols}
	}
	plan := func(o, n *db.TableDef) ([]db.Statement, error) {
		if o == nil {
			return []db.Statement{{Text: "CREATE " + n.Name}}, nil
		}
		if n.Name == "bad" && len(o.Columns) != len(n.Columns) {
			return nil, errors.New("no way")
		}
		if len(o.Columns) != len(n.Columns) {
			return []db.Statement{{Text: "ALTER " + n.Name}}, nil
		}
		return nil, nil
	}
	child := table("child", col("k", "int"))
	child.ForeignKeys = []db.ForeignKey{{Name: "fk", Columns: []string{"k"}, RefSchema: "s", RefTable: "bad", RefColumns: []string{"k"}}}
	bad := table("bad", col("a", "int"), col("k", "int"))
	bad.PrimaryKey = []string{"k"}
	from := []db.TableDef{table("bad", col("a", "int")), table("good", col("a", "int"))}
	to := []db.TableDef{bad, table("good", col("a", "int"), col("b", "int")), child}
	want := "bad: no way\nchild: a foreign key needs the change of table \"bad\", which is not planned"
	sts, err := SchemaDiff(from, to, plan)
	if left := (NotPlanned)(nil); !errors.As(err, &left) || left.Error() != want || len(sts) != 1 || sts[0].Text != "ALTER good" {
		t.Errorf("%v\n%v", sts, err)
	}
	m, err := PlanMigration(from, to, plan, MigrationOptions{Drops: true})
	if err != nil || len(m.Up) != 1 || len(m.Down) != 1 || !strings.Contains(m.Text(true), "-- NOT PLANNED, still to do by hand: bad: no way\n") {
		t.Fatalf("%v %+v", err, m)
	}
	if _, err := PlanMigration(from[:1], to[:1], plan, MigrationOptions{}); err == nil || err.Error() != "bad: no way\nNothing else differs." {
		t.Errorf("nothing else to do: %v", err)
	}
}
