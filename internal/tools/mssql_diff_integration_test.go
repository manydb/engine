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
	if left := m.Left.Error(); strings.Contains(left, "same") {
		t.Error(left)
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

// #1132: a key with a name that the server made up is the same key in another schema, also when it is not of the usual kind.
func TestDiffKeysSQLServer(t *testing.T) {
	s := openURL(t, "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master")
	const same = `CREATE TABLE {s}.pc (id int PRIMARY KEY CLUSTERED); CREATE TABLE {s}.pn (id int PRIMARY KEY NONCLUSTERED);
		CREATE TABLE {s}.npc (id int CONSTRAINT npc_k PRIMARY KEY CLUSTERED); CREATE TABLE {s}.npn (id int CONSTRAINT npn_k PRIMARY KEY NONCLUSTERED);
		CREATE TABLE {s}.comp (a int, b int, PRIMARY KEY NONCLUSTERED (b, a DESC) WITH (FILLFACTOR = 70)); CREATE TABLE {s}.ncomp (a int, b int, CONSTRAINT ncomp_k PRIMARY KEY NONCLUSTERED (b, a));
		CREATE TABLE {s}.u (a int NOT NULL, b int NOT NULL, c int NOT NULL, d int NOT NULL, UNIQUE CLUSTERED (a), UNIQUE NONCLUSTERED (b), UNIQUE NONCLUSTERED (b, c) WITH (FILLFACTOR = 60), CONSTRAINT u_n UNIQUE NONCLUSTERED (d));
		CREATE TABLE {s}.nu (a int NOT NULL, b int NOT NULL, CONSTRAINT nu_c UNIQUE CLUSTERED (a, b)); CREATE TABLE {s}.twice (a int NOT NULL, UNIQUE CLUSTERED (a), UNIQUE NONCLUSTERED (a));
		CREATE TABLE {s}.refs (x int, y int, CONSTRAINT r1 FOREIGN KEY (x) REFERENCES {s}.pc (id), CONSTRAINT r2 FOREIGN KEY (x) REFERENCES {s}.pn (id), CONSTRAINT r3 FOREIGN KEY (x) REFERENCES {s}.npc (id), CONSTRAINT r4 FOREIGN KEY (x) REFERENCES {s}.npn (id),
			CONSTRAINT r5 FOREIGN KEY (x, y) REFERENCES {s}.comp (b, a), CONSTRAINT r6 FOREIGN KEY (x, y) REFERENCES {s}.ncomp (b, a), CONSTRAINT r7 FOREIGN KEY (x) REFERENCES {s}.u (a), CONSTRAINT r8 FOREIGN KEY (x) REFERENCES {s}.u (b),
			CONSTRAINT r9 FOREIGN KEY (x, y) REFERENCES {s}.u (b, c), CONSTRAINT r10 FOREIGN KEY (x) REFERENCES {s}.u (d), CONSTRAINT r11 FOREIGN KEY (x, y) REFERENCES {s}.nu (a, b)); `
	ddl := map[string]string{"qa_keys_a": same, "qa_keys_b": same,
		"qa_keys_from": `CREATE TABLE {s}.pk (id int PRIMARY KEY); CREATE TABLE {s}.npk (id int CONSTRAINT npk_k PRIMARY KEY NONCLUSTERED); CREATE TABLE {s}.uq (id int NOT NULL, a int NOT NULL, b int, UNIQUE CLUSTERED (a), UNIQUE (b));
			CREATE TABLE {s}.nuq (a int NOT NULL, CONSTRAINT nuq_k UNIQUE CLUSTERED (a)); CREATE TABLE {s}.fill (a int NOT NULL, UNIQUE (a)); CREATE TABLE {s}.refs (x int, CONSTRAINT to_uq FOREIGN KEY (x) REFERENCES {s}.uq (a), CONSTRAINT to_pk FOREIGN KEY (x) REFERENCES {s}.pk (id));
			INSERT INTO {s}.pk VALUES (1); INSERT INTO {s}.uq VALUES (1, 1, 1); INSERT INTO {s}.refs VALUES (1)`,
		"qa_keys_to": `CREATE TABLE {s}.pk (id int PRIMARY KEY NONCLUSTERED); CREATE TABLE {s}.npk (id int CONSTRAINT npk_k PRIMARY KEY CLUSTERED); CREATE TABLE {s}.uq (id int NOT NULL, a int NOT NULL, b int, UNIQUE NONCLUSTERED (a), UNIQUE CLUSTERED (id, b));
			CREATE TABLE {s}.nuq (a int NOT NULL, CONSTRAINT nuq_k UNIQUE NONCLUSTERED (a)); CREATE TABLE {s}.fill (a int NOT NULL, UNIQUE (a) WITH (FILLFACTOR = 50)); CREATE TABLE {s}.refs (x int, CONSTRAINT to_uq FOREIGN KEY (x) REFERENCES {s}.uq (a), CONSTRAINT to_pk FOREIGN KEY (x) REFERENCES {s}.pk (id))`,
	}
	ctx := context.Background()
	drop := func(schema string) {
		for _, table := range []string{"refs", "pc", "pn", "npc", "npn", "comp", "ncomp", "u", "nu", "twice", "pk", "npk", "uq", "nuq", "fill"} {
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
	a, b := schemaOf(t, s, "qa_keys_a"), schemaOf(t, s, "qa_keys_b")
	for _, c := range [][2]Schema{{a, b}, {b, a}} {
		if sts, left := compared(t, s, c[0], c[1]); len(sts) > 0 || len(left) > 0 {
			t.Errorf("two equal schemas: %q, left out %q", texts(sts), left)
		}
	}
	m := thereAndBack(t, s, s, "qa_keys_from", "qa_keys_to", "index settings: ")
	left := m.Left.Error()
	for _, want := range []string{"pk.PK__pk__", " (nothing here, NONCLUSTERED in the other schema)", "npk.npk_k (NONCLUSTERED here, nothing in the other schema)", "uq.UQ__uq__", " (CLUSTERED here, NONCLUSTERED in the other schema)",
		"uq.UQ__uq__", " (nothing here, CLUSTERED in the other schema)",
		"nuq.nuq_k (CLUSTERED here, NONCLUSTERED in the other schema)", "fill.UQ__fill__", " (nothing here, FILLFACTOR 50 in the other schema)"} {
		if !strings.Contains(left, want) {
			t.Errorf("%q is not in %q", want, left)
		}
	}
}
