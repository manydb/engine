package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #1155: a truncate with Cascade names the other tables that it empties, and what it names is what the server empties.
func TestIntegrationTruncateCascade(t *testing.T) {
	const parts = "CREATE TABLE $s.p (id int PRIMARY KEY) PARTITION BY RANGE (id)|CREATE TABLE $s.p1 PARTITION OF $s.p FOR VALUES FROM (0) TO (10)|CREATE TABLE $s.p2 PARTITION OF $s.p FOR VALUES FROM (10) TO (20)|" +
		"CREATE TABLE $s.c (id int PRIMARY KEY, p int REFERENCES $s.p) PARTITION BY RANGE (id)|CREATE TABLE $s.c1 PARTITION OF $s.c FOR VALUES FROM (0) TO (10)|CREATE TABLE $s.c2 PARTITION OF $s.c FOR VALUES FROM (10) TO (20)|" +
		"CREATE TABLE $s.g (id int PRIMARY KEY, c int REFERENCES $s.c)|INSERT INTO $s.p VALUES (1), (11)|INSERT INTO $s.c VALUES (1, 1), (2, 11), (11, 11)|INSERT INTO $s.g VALUES (1, 11)"
	for _, c := range []struct {
		name, setup, table string
		opts               map[string]string
		names              string // what the plan names
		emptied            string // the tables without rows afterwards
	}{
		{"one", "CREATE TABLE $s.p (id int PRIMARY KEY)|CREATE TABLE $s.c (id int PRIMARY KEY, p int REFERENCES $s.p)|INSERT INTO $s.p VALUES (1)|INSERT INTO $s.c VALUES (1, 1)", "p", nil, `"$s"."c" (1 row)`, "c p"},
		{"restart too", "CREATE TABLE $s.p (id serial PRIMARY KEY)|CREATE TABLE $s.c (p int REFERENCES $s.p)|INSERT INTO $s.p DEFAULT VALUES|INSERT INTO $s.c VALUES (1), (1)", "p", map[string]string{"restart_identity": "true"}, `"$s"."c" (2 rows)`, "c p"},
		{"nothing refers to it", "CREATE TABLE $s.p (id int PRIMARY KEY, up int REFERENCES $s.p)|CREATE TABLE $s.x (id int)|INSERT INTO $s.p VALUES (1, 1)|INSERT INTO $s.x VALUES (1)", "p", nil, "", "p"},
		{"a circle, and an odd name", `CREATE TABLE $s.p (id int PRIMARY KEY, a int)|CREATE TABLE $s."a */ ""b" (id int PRIMARY KEY, p int REFERENCES $s.p)|ALTER TABLE $s.p ADD FOREIGN KEY (a) REFERENCES $s."a */ ""b"|INSERT INTO $s.p VALUES (1)|INSERT INTO $s."a */ ""b" VALUES (1, 1)`,
			"p", nil, `"$s"."a */ ""b" (1 row)`, `a */ "b p`},
		{"partitions", parts, "p", nil, `"$s"."c" (3 rows), "$s"."g" (1 row)`, "c c1 c2 g p p1 p2"},
		{"one partition", parts, "p1", nil, `"$s"."c" (3 rows), "$s"."g" (1 row)`, "c c1 c2 g p1"}, // also the rows that refer to the other partition
		{"a partition with a key of its own", "CREATE TABLE $s.p (id int PRIMARY KEY)|CREATE TABLE $s.c (id int, p int) PARTITION BY RANGE (id)|CREATE TABLE $s.c1 PARTITION OF $s.c FOR VALUES FROM (0) TO (10)|CREATE TABLE $s.c2 PARTITION OF $s.c FOR VALUES FROM (10) TO (20)|" +
			"ALTER TABLE $s.c1 ADD FOREIGN KEY (p) REFERENCES $s.p|INSERT INTO $s.p VALUES (1)|INSERT INTO $s.c VALUES (1, 1), (11, 1)", "p", nil, `"$s"."c1" (1 row)`, "c1 p"},
		{"inherited", "CREATE TABLE $s.p (id int PRIMARY KEY)|CREATE TABLE $s.kid (PRIMARY KEY (id)) INHERITS ($s.p)|CREATE TABLE $s.k (id int REFERENCES $s.kid)|CREATE TABLE $s.r (id int REFERENCES $s.p)|CREATE TABLE $s.stays () INHERITS ($s.r)|" +
			"INSERT INTO $s.p VALUES (1)|INSERT INTO $s.kid VALUES (2)|INSERT INTO $s.k VALUES (2)|INSERT INTO $s.r VALUES (1)|INSERT INTO $s.stays VALUES (7), (8)", "p", nil, `"$s"."k" (1 row), "$s"."kid" (1 row), "$s"."r" (1 row)`, "k kid p"},
	} {
		for _, analyzed := range []bool{false, true} {
			t.Run(fmt.Sprint(c.name, analyzed), func(t *testing.T) {
				s, ctx, schema := openTest(t), context.Background(), tempName()
				run := func(q string) *db.Result {
					t.Helper()
					r, err := s.Exec(ctx, strings.ReplaceAll(q, "$s", schema), 0)
					if err != nil {
						t.Fatalf("%v\n%s", err, q)
					}
					return r
				}
				run("CREATE SCHEMA $s")
				t.Cleanup(func() { s.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE", 0) })
				for _, q := range strings.Split(c.setup, "|") {
					run(q)
				}
				var tables []string
				for _, r := range run("SELECT relname::text FROM pg_class WHERE relnamespace = '$s'::regnamespace AND relkind IN ('r', 'p') ORDER BY relname COLLATE \"C\"").Rows {
					tables = append(tables, fmt.Sprint(r[0]))
					if analyzed {
						run("ANALYZE $s." + ident(tables[len(tables)-1]))
					}
				}
				opts := map[string]string{"cascade": "true"}
				for k, v := range c.opts {
					opts[k] = v
				}
				ref := db.ObjRef{Schema: schema, Name: c.table, Kind: db.KindTable}
				plan := must(s.PlanAdmin(db.OpTruncate, ref, opts))
				want := strings.ReplaceAll(c.names, "$s", schema)
				if got := strings.Join(plan[0].Empties, ", "); len(plan) != 1 || got != want {
					t.Errorf("the plan names %s, want %s", got, want)
				}
				if want != "" {
					want = db.Remark("also empties " + want)
				}
				if !strings.HasSuffix(plan[0].Text, " CASCADE"+want) {
					t.Errorf("statement %s", plan[0].Text)
				}
				if only := must(s.PlanAdmin(db.OpTruncate, ref, c.opts)); only[0].Empties != nil || strings.Contains(only[0].Text, "/*") {
					t.Errorf("without Cascade: %+v", only)
				}
				if err := s.Apply(ctx, plan); err != nil {
					t.Fatalf("%v\n%v", err, plan)
				}
				empty := slices.DeleteFunc(tables, func(name string) bool {
					return fmt.Sprint(run("SELECT count(*) FROM $s." + ident(name)).Rows[0][0]) != "0"
				})
				if got := strings.Join(empty, " "); got != c.emptied {
					t.Errorf("the server emptied %s, want %s", got, c.emptied)
				}
			})
		}
	}
}
