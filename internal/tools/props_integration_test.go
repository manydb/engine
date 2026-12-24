package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// #806: a column's collation was left out of CREATE TABLE, and a difference in it, its storage, compression or comment was not
// mentioned. Every pair is planned, applied, planned again (nothing is left), and taken back by the down script.
func TestColumnPropsDiff(t *testing.T) {
	const ci = `CREATE COLLATION "c i" (provider = icu, locale = 'und-u-ks-level2', deterministic = false);`
	const rows = `INSERT INTO t (id, a) VALUES (1, 'x'), (2, 'Y');`
	const parts = `CREATE TABLE t (id int, a text, b text) PARTITION BY LIST (id); CREATE TABLE t1 PARTITION OF t FOR VALUES IN (1); CREATE TABLE t2 PARTITION OF t FOR VALUES IN (2);`
	const heirs = `CREATE TABLE t (id int, a text); CREATE TABLE c (z int) INHERITS (t);`
	for name, c := range map[string]struct {
		from, to string
		order    string // of a after up
	}{
		"new": {"", `CREATE TABLE t (id int, a text COLLATE "C" DEFAULT 'q' NOT NULL, b varchar(9) COLLATE "POSIX", g text COLLATE "C" GENERATED ALWAYS AS (lower(b)) STORED); CREATE UNIQUE INDEX t_a ON t (a COLLATE "POSIX");
			ALTER TABLE t ALTER a SET STORAGE EXTERNAL, ALTER b SET COMPRESSION lz4; COMMENT ON COLUMN t.b IS 'it''s; b';`, "[]"},
		"collation":     {`CREATE TABLE t (id int, a text DEFAULT 'q'); CREATE INDEX t_a ON t (a);` + rows, `CREATE TABLE t (id int, a text COLLATE "C" DEFAULT 'q'); CREATE INDEX t_a ON t (a);`, "[[Y] [x]]"},
		"its own":       {ci + `CREATE TABLE t (id int, a text UNIQUE);` + rows, ci + `CREATE TABLE t (id int, a varchar(20) COLLATE "c i" UNIQUE); CREATE TABLE n (a text COLLATE "c i");`, "[[x] [Y]]"},
		"with the type": {`CREATE TABLE t (id int, a text COLLATE "C"); ALTER TABLE t ALTER a SET STORAGE EXTERNAL, ALTER a SET COMPRESSION lz4;` + rows, `CREATE TABLE t (id int, a varchar(20) COLLATE "POSIX"); ALTER TABLE t ALTER a SET STORAGE EXTERNAL, ALTER a SET COMPRESSION lz4;`, "[[Y] [x]]"},
		"to another":    {`CREATE TABLE t (id int, a text COLLATE "C");` + rows, `CREATE TABLE t (id int, a varchar(20));`, "[[x] [Y]]"},
		"a key":         {`CREATE TABLE t (id int, a text PRIMARY KEY); CREATE TABLE k (a text REFERENCES t);` + rows, `CREATE TABLE t (id int, a text COLLATE "C" PRIMARY KEY); CREATE TABLE k (a text COLLATE "C" REFERENCES t);`, "[[Y] [x]]"},
		"the rest":      {`CREATE TABLE t (id int, a text); COMMENT ON COLUMN t.id IS 'old'; ALTER TABLE t ALTER a SET STORAGE MAIN;` + rows, `CREATE TABLE t (id int, a text, b text); COMMENT ON COLUMN t.a IS 'new'; ALTER TABLE t ALTER a SET COMPRESSION lz4, ALTER b SET STORAGE EXTERNAL; COMMENT ON COLUMN t.b IS 'b';`, "[[x] [Y]]"},
		"partitions": {parts + rows + `COMMENT ON COLUMN t1.b IS 'own'`, strings.Replace(parts, "a text", `a text COLLATE "C"`, 1) + `CREATE TABLE t3 PARTITION OF t FOR VALUES IN (3); ALTER TABLE t ALTER a SET STORAGE EXTERNAL, ALTER b SET COMPRESSION lz4; COMMENT ON COLUMN t.b IS 'all';
			ALTER TABLE t2 ALTER b SET STORAGE MAIN; CREATE TABLE t4 PARTITION OF t FOR VALUES IN (4); COMMENT ON COLUMN t4.a IS 'four';`, "[[Y] [x]]"},
		"heirs": {heirs + rows, strings.Replace(heirs, "a text", `a text COLLATE "C"`, 1) + `ALTER TABLE t ALTER a SET STORAGE EXTERNAL; COMMENT ON COLUMN c.a IS 'c'; CREATE TABLE d (y text COLLATE "POSIX") INHERITS (t); ALTER TABLE d ALTER a SET COMPRESSION lz4; COMMENT ON COLUMN d.a IS 'd';`, "[[Y] [x]]"},
	} {
		t.Run(name, func(t *testing.T) {
			s, ctx := pgPair(t, c.from, c.to), context.Background()
			goal := func() []db.TableDef { g := read(t, s, "diff_to"); Rebase(g, "diff_from"); return g }
			before := read(t, s, "diff_from")
			m, err := PlanMigration(before, goal(), s.PlanTable, MigrationOptions{Dialect: "postgres", Drops: true})
			if err != nil || len(m.Left) > 0 {
				t.Fatal(err, m)
			}
			t.Logf("%s\n%s", m.Text(false), m.Text(true))
			if err := s.Apply(ctx, statements(m.Up)); err != nil {
				t.Fatal(err)
			}
			if d := diffText(t, s, read(t, s, "diff_from"), goal()); d != "" {
				t.Fatalf("still to do:\n%s", d)
			}
			catalog := func(schema string) string { // asks the server, not our reader
				return strings.ReplaceAll(fmt.Sprint(exec(t, s, `SELECT c.relname::text, a.attname::text, a.attcollation::regcollation::text, a.attstorage::text, a.attcompression::text, coalesce(col_description(c.oid, a.attnum), '') FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
					WHERE c.relnamespace = '`+schema+`'::regnamespace AND c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped ORDER BY 1, 2`).Rows), "diff_to.", "")
			}
			if got, want := catalog("diff_from"), catalog("diff_to"); got != want {
				t.Errorf("the server has\n%s\nwant\n%s", got, want)
			}
			if got := fmt.Sprint(exec(t, s, "SELECT a FROM diff_from.t ORDER BY a").Rows); got != c.order {
				t.Errorf("rows %s", got)
			}
			if err := s.Apply(ctx, statements(m.Down)); err != nil {
				t.Fatalf("down: %v", err)
			}
			if d := diffText(t, s, read(t, s, "diff_from"), before); d != "" {
				t.Errorf("down leaves:\n%s", d)
			}
		})
	}
}

func TestColumnPropsLeftOut(t *testing.T) {
	s := pgPair(t, `CREATE TABLE t (id int, a text) PARTITION BY LIST (a); CREATE TABLE o (a text)`, `CREATE TABLE t (id int, a text COLLATE "C") PARTITION BY LIST (a); CREATE TABLE o (a text COLLATE "C")`)
	to := read(t, s, "diff_to")
	Rebase(to, "diff_from")
	sts, err := SchemaDiff(read(t, s, "diff_from"), to, s.PlanTable, "postgres")
	if no := (NotPlanned)(nil); !errors.As(err, &no) || len(no) != 1 || !strings.Contains(no[0], `t: `) || len(sts) != 1 {
		t.Fatal(sts, err)
	}
	g, err := guard.Wrap(s, config.Connection{Name: "t", Driver: config.Postgres, Mask: []string{"a"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if d := read(t, g, "diff_to"); d[0].Columns[0].Props.Collation != `pg_catalog."C"` {
		t.Errorf("a wrapped connection does not say it: %+v", d[0].Columns)
	}
}

// CockroachDB takes a collation for a new table, and names the column it cannot change.
func TestCollationDiffCockroach(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"), context.Background()
	ddl := []string{"CREATE TABLE a (id int PRIMARY KEY, n string)", "CREATE TABLE a (id int PRIMARY KEY, n string COLLATE en); CREATE TABLE b (id int PRIMARY KEY, n string COLLATE en NOT NULL)"}
	for i, schema := range []string{"qa_props_from", "qa_props_to"} {
		runScript(t, s, "DROP SCHEMA IF EXISTS "+schema+" CASCADE; CREATE SCHEMA "+schema)
		t.Cleanup(func() { s.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE", 0) })
		if err := s.(db.SchemaSetter).SetSchema(ctx, schema); err != nil {
			t.Fatal(err)
		}
		runScript(t, s, ddl[i])
	}
	diff := func() ([]db.Statement, NotPlanned) {
		to := read(t, s, "qa_props_to")
		Rebase(to, "qa_props_from")
		sts, err := SchemaDiff(read(t, s, "qa_props_from"), to, s.PlanTable, "postgres")
		no := (NotPlanned)(nil)
		if errors.As(err, &no); err != nil && no == nil {
			t.Fatal(err)
		}
		return sts, no
	}
	sts, left := diff()
	if len(left) != 1 || !strings.Contains(left[0], `column "n" has the collation the default here and en in the other schema`) || !slices.ContainsFunc(sts, func(s db.Statement) bool { return strings.Contains(s.Text, "COLLATE en") }) {
		t.Fatal(sts, left)
	}
	if err := s.Apply(ctx, sts); err != nil {
		t.Fatal(err)
	}
	if sts, left = diff(); len(sts) > 0 {
		t.Fatal(sts, left)
	}
}
