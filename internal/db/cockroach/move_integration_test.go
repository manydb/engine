package cockroach

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #1046: a new column is only added, wherever the draft has it. A column that is moved makes the table again, which keeps the
// rows, the next number of an identity and what an index and a check say.
func TestIntegrationAddAndMoveColumn(t *testing.T) {
	s, ctx, n := openTest(t), context.Background(), tempName()
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0) })
	run := func(q string) string {
		t.Helper()
		return fmt.Sprint(must(s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)).Rows)
	}
	run("CREATE TABLE $t (id INT8 GENERATED ALWAYS AS IDENTITY PRIMARY KEY, a STRING, b INT4 CHECK (b > 0), INDEX by_a (a))")
	run("INSERT INTO $t (a, b) VALUES ('x', 1), ('y', 2)")
	ref := db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}
	change := func(edit func([]db.Column) []db.Column) (plan, order string) {
		t.Helper()
		cols := must(s.Columns(ctx, ref))
		for i := range cols {
			cols[i].OrigName = cols[i].Name
		}
		old := &db.TableDef{Schema: "public", Name: n, Columns: cols, Indexes: must(s.Indexes(ctx, ref)), PrimaryKey: []string{"id"}}
		nw := *old
		nw.Columns = edit(slices.Clone(cols))
		st := must(s.PlanTable(old, &nw))
		for _, x := range st {
			plan += x.Shown() + "\n"
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%v\n%s", err, plan)
		}
		for _, c := range must(s.Columns(ctx, ref)) {
			order += c.Name + " "
		}
		return plan, order
	}
	plan, order := change(func(c []db.Column) []db.Column {
		return slices.Insert(c, 1, db.Column{Name: "nn", Type: "bigint", Nullable: true})
	})
	if strings.Contains(plan, "CREATE TABLE") || !strings.Contains(plan, "at the end of the table") || order != "id a b nn " {
		t.Errorf("added: %s\n%s", order, plan)
	}
	plan, order = change(func(c []db.Column) []db.Column { c[1], c[2] = c[2], c[1]; return c })
	if !strings.Contains(plan, "/* the table is rebuilt and all its rows are copied") || order != "id b a nn " {
		t.Errorf("moved: %s\n%s", order, plan)
	}
	if got := run("INSERT INTO $t (a, b) VALUES ('z', 3) RETURNING id") + run("SELECT id, a, b, nn FROM $t ORDER BY id"); got != "[[3]][[1 x 1 <nil>] [2 y 2 <nil>] [3 z 3 <nil>]]" {
		t.Errorf("rows %s", got)
	}
	if ddl := run("SHOW CREATE TABLE $t"); !strings.Contains(ddl, "INDEX by_a (a ASC)") || !strings.Contains(ddl, "CHECK (b > ") || !strings.Contains(ddl, "b INT4") {
		t.Errorf("lost something: %s", ddl)
	}
}
