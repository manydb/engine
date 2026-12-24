package tools

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #927: two equal tables with a UNIQUE column gave a DROP INDEX that SQL Server refuses.
func TestDiffSQLServer(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master"), context.Background()
	const same = `CREATE TABLE {s}.same (id int PRIMARY KEY NONCLUSTERED, email varchar(50) UNIQUE, q int CHECK (q > 0), CONSTRAINT two UNIQUE CLUSTERED (q)); `
	ddl := map[string]string{
		"qa_differ_from": same + `CREATE TABLE {s}.t (id int NOT NULL PRIMARY KEY, a int UNIQUE, b int, c int, CONSTRAINT goes UNIQUE (b), CONSTRAINT other UNIQUE (b, c), CONSTRAINT ck CHECK (b > 0)); INSERT INTO {s}.t VALUES (1, 1, 1, 1);
			CREATE TABLE {s}.ix (id int, n int); CREATE INDEX plain ON {s}.ix (id); CREATE INDEX was ON {s}.ix (n DESC) INCLUDE (id) WHERE n > 0 WITH (FILLFACTOR = 70); INSERT INTO {s}.ix VALUES (1, 2); CREATE TABLE {s}.comp (a int NOT NULL, b AS (a + 1), c AS (a + 2) PERSISTED); INSERT INTO {s}.comp VALUES (1); CREATE TABLE {s}.cl (id int, n int); CREATE INDEX kind ON {s}.cl (id)`,
		"qa_differ_to": same + `CREATE TABLE {s}.t (id int NOT NULL PRIMARY KEY, a bigint UNIQUE, b int, c int UNIQUE, CONSTRAINT other UNIQUE (c, b), CONSTRAINT ck CHECK (b > 0 AND c < 9)); CREATE TABLE {s}.n (id int PRIMARY KEY, e int UNIQUE, CHECK (e > id));
			CREATE TABLE {s}.ix (id int, n int); CREATE INDEX plain ON {s}.ix (id DESC) INCLUDE (n) WITH (FILLFACTOR = 80, PAD_INDEX = ON); CREATE INDEX was ON {s}.ix (n) WHERE n > 0; CREATE TABLE {s}.odd (id int, [a "b] int, [c]]d] int); CREATE UNIQUE INDEX carries ON {s}.odd (id) INCLUDE ([a "b], [c]]d]) WITH (IGNORE_DUP_KEY = ON);
			CREATE TABLE {s}.comp (a int NOT NULL, b AS (a + 1) PERSISTED, c AS (a + 2)); CREATE TABLE {s}.cl (id int, n int); CREATE CLUSTERED INDEX kind ON {s}.cl (id)`,
	}
	drop := func(schema string) {
		for _, table := range []string{"same", "t", "n", "ix", "comp", "cl", "odd"} {
			s.Exec(ctx, "DROP TABLE IF EXISTS "+schema+"."+table, 0)
		}
		s.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema, 0)
	}
	for schema, text := range ddl {
		drop(schema)
		exec(t, s, "CREATE SCHEMA "+schema)
		t.Cleanup(func() { drop(schema) })
		runScript(t, s, strings.ReplaceAll(text, "{s}", schema))
	}
	m := thereAndBack(t, s, s, "qa_differ_from", "qa_differ_to", "index settings: cl.kind (nothing here, CLUSTERED in the other schema)")
	for _, st := range append(append([]Step{}, m.Up...), m.Down...) {
		if strings.Contains(st.Text, "same") || strings.HasPrefix(st.Text, "DROP INDEX") && !strings.Contains(st.Text, "[ix]") {
			t.Error(st.Text)
		}
	}
	// the structure editor: delete the constraint in the index list
	ref := db.ObjRef{Schema: "qa_differ_from", Name: "same", Kind: db.KindTable}
	old := read(t, s, "qa_differ_from")
	for _, d := range old {
		if d.Name != ref.Name {
			continue
		}
		nd := withOrig(d)
		nd.Indexes = filter(d.Indexes, func(ix db.Index) bool { return ix.Primary || ix.Name == "two" })
		sts, err := s.PlanTable(&d, &nd)
		if err != nil || len(sts) != 1 || !strings.Contains(sts[0].Text, "DROP CONSTRAINT") {
			t.Fatal(sts, err)
		}
		if err := s.Apply(ctx, sts); err != nil {
			t.Fatal(err)
		}
	}
}
