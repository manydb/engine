package cockroach

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A type change rebuilds the table. What the rebuild does not know about must be there afterwards, or stop the change.
func TestIntegrationRebuildLosesNothing(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for _, c := range []struct{ name, cols, refused, also string }{
		{"check", "id INT8 PRIMARY KEY, n INT4 CHECK (n > 0), s STRING, CONSTRAINT short CHECK (length(s) < 9)", "", ""},
		{"indexes", "id INT8 PRIMARY KEY, n INT4, s STRING, INDEX a (s DESC) STORING (n), INDEX b (s) USING HASH, UNIQUE INDEX c (lower(s)), INDEX d (s) WHERE n > 0", "", ""},
		{"hash key", "id INT8 PRIMARY KEY USING HASH, n INT4", "", ""},
		{"no key", "id INT8, n INT4", "", ""},
		{"virtual column", "id INT8 PRIMARY KEY, n INT4, v INT8 AS (id * 2) VIRTUAL", "", ""},
		{"hidden column", "id INT8 PRIMARY KEY, n INT4, h INT8 NOT VISIBLE DEFAULT 7", "NOT VISIBLE of the column h", ""},
		{"collation", "id INT8 PRIMARY KEY, n INT4, co STRING COLLATE en", "COLLATE of the column co", ""},
		{"zone", "id INT8 PRIMARY KEY, n INT4", "the zone configuration", "ALTER TABLE $t CONFIGURE ZONE USING gc.ttlseconds = 600"},
		{"index zone", "id INT8 PRIMARY KEY, n INT4, INDEX i (n)", "the zone configuration", "ALTER INDEX $t@i CONFIGURE ZONE USING gc.ttlseconds = 600"},
		{"comments", "id INT8, n INT4, CONSTRAINT $t_pkey PRIMARY KEY (id), INDEX \"my ix\" (n), CONSTRAINT u UNIQUE (id, n), CONSTRAINT pos CHECK (n > 0)", "", `COMMENT ON TABLE $t IS 'a;b'; COMMENT ON COLUMN $t.n IS 'n';
			COMMENT ON INDEX $t@"my ix" IS 'it''s; an index'; COMMENT ON CONSTRAINT u ON $t IS 'u'; COMMENT ON CONSTRAINT pos ON $t IS 'pos'; COMMENT ON CONSTRAINT $t_pkey ON $t IS 'pk'; COMMENT ON INDEX $t@$t_pkey IS 'pk index'`},
		{"owner", "id INT8 PRIMARY KEY, n INT4", "", `CREATE ROLE IF NOT EXISTS $t_own; CREATE ROLE IF NOT EXISTS $t_app; GRANT SELECT ON $t TO $t_app; GRANT UPDATE ON $t TO $t_app WITH GRANT OPTION; ALTER TABLE $t OWNER TO $t_own`},
		{"views", "id INT8 PRIMARY KEY, n INT4", "", `CREATE ROLE IF NOT EXISTS $t_own; CREATE ROLE IF NOT EXISTS $t_app; CREATE VIEW $t_v AS SELECT id FROM $t; CREATE MATERIALIZED VIEW $t_m AS SELECT id FROM $t; CREATE INDEX mi ON $t_m (id);
			GRANT SELECT ON $t_v TO $t_app; COMMENT ON VIEW $t_v IS 'view'; ALTER VIEW $t_v OWNER TO $t_own; GRANT SELECT ON $t_m TO $t_app`},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := tempName()
			t.Cleanup(func() {
				for _, q := range []string{"DROP TABLE IF EXISTS " + n + " CASCADE", "DROP ROLE IF EXISTS " + n + "_own", "DROP ROLE IF EXISTS " + n + "_app"} {
					if _, err := s.Exec(ctx, q, 0); err != nil {
						t.Error(err)
					}
				}
			})
			must(s.Exec(ctx, strings.ReplaceAll("CREATE TABLE $t ("+c.cols+")", "$t", n), 0))
			must(s.Exec(ctx, "INSERT INTO "+n+" (id, n) VALUES (1, 5), (2, 6)", 0))
			for _, q := range db.Split("postgres", strings.ReplaceAll(c.also, "$t", n)) {
				must(s.Exec(ctx, q.Text, 0))
			}
			// owners, grants, comments and indexes of the table and its views
			around := func() string {
				var out []string
				for _, q := range []string{
					"SELECT relname || ' ' || pg_get_userbyid(relowner) || ' ' || coalesce(obj_description(oid, 'pg_class'), '') FROM pg_class WHERE relname LIKE '$t%' AND relkind IN ('r', 'v', 'm') ORDER BY 1",
					"SELECT table_name || ' ' || grantee || ' ' || privilege_type || ' ' || is_grantable FROM information_schema.role_table_grants WHERE table_name LIKE '$t%' ORDER BY 1",
					"SELECT indexname FROM pg_indexes WHERE tablename = '$t_m' ORDER BY 1",
				} {
					for _, r := range must(s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)).Rows {
						out = append(out, r[0].(string))
					}
				}
				return strings.Join(out, "\n")
			}
			wantAround := around()
			show := func() string {
				return must(s.Exec(ctx, "SELECT create_statement FROM [SHOW CREATE TABLE "+n+"]", 0)).Rows[0][0].(string)
			}
			before := show()
			ref := db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}
			old := &db.TableDef{Schema: "public", Name: n, Columns: must(s.Columns(ctx, ref)), Indexes: must(s.Indexes(ctx, ref))}
			for i := range old.Columns {
				old.Columns[i].OrigName = old.Columns[i].Name
			}
			for _, ix := range old.Indexes {
				if ix.Primary {
					old.PrimaryKey = ix.Columns
				}
			}
			nw := *old
			nw.Columns = append([]db.Column{}, old.Columns...)
			for i := range nw.Columns {
				if nw.Columns[i].Name == "n" {
					nw.Columns[i].Type = "bigint"
				}
			}
			st, err := s.PlanTable(old, &nw)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) {
					t.Fatalf("not refused: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				t.Fatal(err)
			}
			// the order of the constraints and indexes may change
			want := strings.Split(strings.Replace(strings.ReplaceAll(before, ",\n", "\n"), "INT4", "INT8", 1), "\n")
			got := strings.Split(strings.NewReplacer(",\n", "\n", "_manydb_rebuild_pkey", "_pkey").Replace(show()), "\n") // the hidden key is named by the server
			if len(got) != len(want) {
				t.Errorf("got  %s\nwant %s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			for _, l := range want {
				if !strings.Contains(strings.Join(got, "\n"), l) {
					t.Errorf("lost %s", l)
				}
			}
			if got := around(); got != wantAround {
				t.Errorf("around it:\n%s\nwant\n%s", got, wantAround)
			}
			if r := must(s.Exec(ctx, "SELECT count(*) FROM "+n, 0)); r.Rows[0][0] != int64(2) {
				t.Errorf("rows %v", r.Rows)
			}
		})
	}
}
