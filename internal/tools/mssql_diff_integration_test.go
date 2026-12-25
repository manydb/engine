package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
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
	m := thereAndBack(t, s, s, "qa_differ_from", "qa_differ_to")
	for _, st := range append(append([]Step{}, m.Up...), m.Down...) {
		if strings.Contains(st.Text, "same") || strings.HasPrefix(st.Text, "DROP INDEX") && !strings.Contains(st.Text, "[ix]") && !strings.Contains(st.Text, "[cl]") {
			t.Error(st.Text)
		}
	}
	if left := m.Left.Error(); len(m.Left) > 0 && strings.Contains(left, "same") {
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
		"nuq.nuq_k (CLUSTERED here, NONCLUSTERED in the other schema)"} {
		if !strings.Contains(left, want) {
			t.Errorf("%q is not in %q", want, left)
		}
	}
}

// #1150: a primary key that is made anew has the name it has in the other schema, and the down script finds it.
func TestDiffKeyNamesSQLServer(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master"), context.Background()
	forms := []string{"", ", CONSTRAINT %s_k PRIMARY KEY (a)", ", CONSTRAINT %s_k PRIMARY KEY (a, b)", ", CONSTRAINT [%s o]]k] PRIMARY KEY NONCLUSTERED (b DESC)", ", PRIMARY KEY (b, a)", ", PRIMARY KEY (c)"}
	var from, to string
	var names []string
	add := func(side *string, name, form, rows string) {
		if form != "" && strings.Contains(form, "%s") {
			form = fmt.Sprintf(form, name)
		}
		names = append(names, name)
		*side += fmt.Sprintf("CREATE TABLE {s}.%s (a int NOT NULL, b int NOT NULL, c int NOT NULL%s); ", name, form) + rows
	}
	for i, a := range forms {
		for k, b := range forms {
			n := fmt.Sprintf("n%d%d", i, k)
			add(&from, n, a, "INSERT INTO {s}."+n+" VALUES (1, 2, 3), (4, 5, 6); ")
			add(&to, n, b, "")
		}
		add(&from, fmt.Sprint("gone", i), a, "")
		add(&to, fmt.Sprint("new", i), a, "")
	}
	// names that another table has here: one that goes, one that stays, and two that change places
	add(&from, "orders_old", ", CONSTRAINT pk_orders PRIMARY KEY (a)", "")
	add(&to, "orders", ", CONSTRAINT PK_Orders PRIMARY KEY (a)", "")
	add(&from, "x", ", CONSTRAINT one PRIMARY KEY (a)", "")
	add(&to, "x", ", CONSTRAINT two PRIMARY KEY (a, b)", "")
	add(&from, "y", ", CONSTRAINT two PRIMARY KEY (a)", "")
	add(&to, "y", ", CONSTRAINT one PRIMARY KEY (a, b)", "")
	drop := func(schema string) {
		text := ""
		for _, n := range names {
			text += "DROP TABLE IF EXISTS " + schema + "." + n + "; "
		}
		s.Exec(ctx, text, 0)
		s.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema, 0)
	}
	for schema, text := range map[string]string{"qa_kname_from": from, "qa_kname_to": to} {
		drop(schema)
		exec(t, s, "CREATE SCHEMA "+schema)
		t.Cleanup(func() { drop(schema) })
		runScript(t, s, strings.ReplaceAll(text, "{s}", schema))
	}
	keys := func(schema string) map[string]string {
		out := map[string]string{}
		for _, r := range exec(t, s, `SELECT t.name, k.name, k.is_system_named FROM sys.key_constraints k JOIN sys.tables t ON t.object_id = k.parent_object_id WHERE t.schema_id = SCHEMA_ID('`+schema+`')`).Rows {
			if out[fmt.Sprint(r[0])] = fmt.Sprint(r[1]); strings.HasPrefix(fmt.Sprint(r[1]), "PK__") {
				out[fmt.Sprint(r[0])] = "made up"
			}
		}
		return out
	}
	was, goal := keys("qa_kname_from"), keys("qa_kname_to")
	m := thereAndBack(t, s, s, "qa_kname_from", "qa_kname_to")
	if now := keys("qa_kname_from"); !maps.Equal(now, was) {
		t.Errorf("after down the keys are %v, want %v", now, was)
	}
	if err := s.Apply(ctx, statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	goal["orders"], goal["x"], goal["y"] = "PK_orders_2", "PK_x", "PK_y"
	if now := keys("qa_kname_from"); !maps.Equal(now, goal) {
		t.Errorf("after up the keys are %v, want %v", now, goal)
	}
}

// #1149: the server makes up the name of a foreign key too. Two equal schemas are equal, and a real difference is planned.
func TestDiffForeignKeysSQLServer(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master"), context.Background()
	const parents = `CREATE TABLE {s}.p (id int PRIMARY KEY, a int NOT NULL, b int NOT NULL, UNIQUE (a, b)); CREATE TABLE {s}.q (id int PRIMARY KEY); INSERT INTO {s}.p VALUES (1, 1, 1); INSERT INTO {s}.q VALUES (1); `
	const same = parents + `CREATE TABLE {s}.c (x int REFERENCES {s}.p (id), y int); ALTER TABLE {s}.c WITH NOCHECK ADD CHECK (y > 0);
		CREATE TABLE {s}.two (x int, y int, FOREIGN KEY (x, y) REFERENCES {s}.p (a, b) ON DELETE CASCADE ON UPDATE CASCADE, FOREIGN KEY (x) REFERENCES {s}.q (id), FOREIGN KEY (x) REFERENCES {s}.q (id), CONSTRAINT two_n FOREIGN KEY (y) REFERENCES {s}.q (id));
		CREATE TABLE {s}.own (id int PRIMARY KEY, x int REFERENCES {s}.own (id), y int, CHECK (y > 0)); ALTER TABLE {s}.own NOCHECK CONSTRAINT ALL; `
	ddl := map[string]string{"qa_fk_a": same, "qa_fk_b": same,
		"qa_fk_from": parents + `CREATE TABLE {s}.c (x int REFERENCES {s}.p (id), y int REFERENCES {s}.q (id), z int, w int CONSTRAINT mine REFERENCES {s}.q (id), v int REFERENCES {s}.q (id)); INSERT INTO {s}.c VALUES (1, 1, 1, 1, 1)`,
		"qa_fk_to":   parents + `CREATE TABLE {s}.c (x int REFERENCES {s}.p (id) ON DELETE CASCADE, y int REFERENCES {s}.p (id), z int REFERENCES {s}.q (id), w int REFERENCES {s}.q (id), v int); CREATE TABLE {s}.c2 (id int PRIMARY KEY); CREATE TABLE {s}.n (x int REFERENCES {s}.c2 (id))`,
	}
	drop := func(schema string) {
		for _, table := range []string{"n", "c2", "own", "two", "c", "q", "p"} {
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
	a, b := schemaOf(t, s, "qa_fk_a"), schemaOf(t, s, "qa_fk_b")
	for _, c := range [][2]Schema{{a, b}, {b, a}} {
		if sts, left := compared(t, s, c[0], c[1]); len(sts) > 0 || len(left) > 0 {
			t.Errorf("two equal schemas: %q, left out %q", texts(sts), left)
		}
	}
	keys := func() string {
		return fmt.Sprint(exec(t, s, `SELECT OBJECT_NAME(k.parent_object_id), c.name, OBJECT_NAME(k.referenced_object_id), k.delete_referential_action, k.is_not_trusted FROM sys.foreign_keys k
			JOIN sys.foreign_key_columns f ON f.constraint_object_id = k.object_id JOIN sys.columns c ON c.object_id = f.parent_object_id AND c.column_id = f.parent_column_id WHERE k.schema_id = SCHEMA_ID('qa_fk_from') ORDER BY 1, 2`).Rows)
	}
	was := keys()
	m := thereAndBack(t, s, s, "qa_fk_from", "qa_fk_to")
	if now := keys(); now != was {
		t.Errorf("after down the keys are %s, and were %s", now, was)
	}
	for _, steps := range [][]Step{m.Up, m.Down} { // w has the same key on both sides, with a name on one
		for _, st := range steps {
			if strings.Contains(st.Text, "([w])") || strings.Contains(st.Text, "[mine]") {
				t.Error(st.Text)
			}
		}
	}
	if err := s.Apply(ctx, statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	if now, want := keys(), "[[c w q 0 false] [c x p 1 false] [c y p 0 false] [c z q 0 false] [n x c2 0 false]]"; now != want {
		t.Errorf("after up the keys are %s, want %s", now, want)
	}
}

// #971: what a table has besides, into each other and into nothing, with rows; and what is made with a new table.
func TestDiffSettingsSQLServer(t *testing.T) {
	s, ctx := openURL(t, "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master"), context.Background()
	describe := func(level, text string) string {
		return "EXEC sys.sp_addextendedproperty N'MS_Description', N'" + text + "', N'SCHEMA', N'{s}', N'TABLE', N'%[1]s'" + level + "; "
	}
	groups := [][]string{
		{"", "ALTER TABLE {s}.%[1]s REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = PAGE)", "ALTER TABLE {s}.%[1]s REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = ROW)"},
		{"", describe("", "it''s one") + describe(", N'COLUMN', N'a b'", "col"), describe("", "two")},
		{"", "ALTER INDEX %[1]s_n ON {s}.%[1]s DISABLE", "ALTER INDEX %[1]s_n ON {s}.%[1]s DISABLE; ALTER TABLE {s}.%[1]s REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = PAGE)"},
		{"", "ALTER INDEX %[1]s_pk ON {s}.%[1]s REBUILD WITH (FILLFACTOR = 70, PAD_INDEX = ON); ALTER INDEX %[1]s_u ON {s}.%[1]s REBUILD WITH (FILLFACTOR = 60, DATA_COMPRESSION = PAGE)", "ALTER INDEX %[1]s_u ON {s}.%[1]s REBUILD WITH (FILLFACTOR = 50)"},
		{"", "DROP INDEX %[1]s_n ON {s}.%[1]s; CREATE INDEX %[1]s_n ON {s}.%[1]s (n) WITH (DATA_COMPRESSION = PAGE)", "DROP INDEX %[1]s_n ON {s}.%[1]s; CREATE INDEX %[1]s_n ON {s}.%[1]s (n) WITH (DATA_COMPRESSION = ROW, FILLFACTOR = 80)"},
	}
	const table = `CREATE TABLE {s}.%[1]s (id int NOT NULL CONSTRAINT %[1]s_pk PRIMARY KEY, n int NOT NULL, [a b] varchar(9), CONSTRAINT %[1]s_u UNIQUE (id, n)); CREATE INDEX %[1]s_n ON {s}.%[1]s (n); `
	const heap = `CREATE TABLE {s}.%[1]s (id int NOT NULL, n int NOT NULL, CONSTRAINT %[1]s_pk PRIMARY KEY NONCLUSTERED (id DESC)); `
	var from, to string
	var names []string
	add := func(side *string, name, def, form string) {
		names = append(names, name)
		*side += fmt.Sprintf(def+form+"; ", name)
	}
	for g, forms := range groups {
		for i, a := range forms {
			for k, b := range forms {
				if g == 2 && i > 0 && k > 0 && i != k {
					continue // the server does not change the table of a disabled index and keep it so: the plan does, below
				}
				n := fmt.Sprintf("s%d%d%d", g, i, k)
				add(&from, n, table, a)
				from += "INSERT INTO {s}." + n + " VALUES (1, 2, 'x'); "
				add(&to, n, table, b)
			}
			add(&from, fmt.Sprintf("gone%d%d", g, i), table, a)
			add(&to, fmt.Sprintf("new%d%d", g, i), table, a)
		}
	}
	kinds := []string{"CREATE INDEX %[1]s_c ON {s}.%[1]s (n)", "CREATE CLUSTERED INDEX %[1]s_c ON {s}.%[1]s (n DESC)", "CREATE UNIQUE CLUSTERED INDEX %[1]s_c ON {s}.%[1]s (n) WITH (FILLFACTOR = 70); ALTER TABLE {s}.%[1]s REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = PAGE)"}
	for i, a := range kinds {
		for k, b := range kinds {
			n := fmt.Sprintf("k%d%d", i, k)
			add(&from, n, heap, a)
			from += "INSERT INTO {s}." + n + " VALUES (1, 2), (2, 3); "
			add(&to, n, heap, b)
		}
		add(&to, fmt.Sprint("newk", i), heap, a)
	}
	// a disabled index next to other changes, a primary key made anew, and no room for a clustered index
	add(&from, "offs", table, "ALTER INDEX %[1]s_n ON {s}.%[1]s DISABLE")
	add(&to, "offs", table, "ALTER INDEX %[1]s_n ON {s}.%[1]s DISABLE; ALTER TABLE {s}.%[1]s ADD more int; ALTER TABLE {s}.%[1]s REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = PAGE); ALTER INDEX %[1]s_n ON {s}.%[1]s DISABLE")
	add(&from, "rekey", heap, "INSERT INTO {s}.%[1]s VALUES (1, 2)")
	add(&to, "rekey", "CREATE TABLE {s}.%[1]s (id int NOT NULL, n int NOT NULL, PRIMARY KEY NONCLUSTERED (n DESC, id) WITH (FILLFACTOR = 55, IGNORE_DUP_KEY = ON)); CREATE CLUSTERED INDEX %[1]s_c ON {s}.%[1]s (id); ", "")
	add(&to, "newkey", "CREATE TABLE {s}.%[1]s (id int NOT NULL, n int NOT NULL, PRIMARY KEY NONCLUSTERED (n DESC, id) WITH (FILLFACTOR = 55, IGNORE_DUP_KEY = ON, DATA_COMPRESSION = ROW)); ", "")
	add(&from, "room", "CREATE TABLE {s}.%[1]s (id int PRIMARY KEY, n int); CREATE INDEX room_c ON {s}.%[1]s (n); ", "INSERT INTO {s}.%[1]s VALUES (1, 2)")
	add(&to, "room", "CREATE TABLE {s}.%[1]s (id int PRIMARY KEY NONCLUSTERED, n int); CREATE CLUSTERED INDEX room_c ON {s}.%[1]s (n); ", "")
	drop := func(schema string) {
		text := ""
		for _, n := range names {
			text += "DROP TABLE IF EXISTS " + schema + "." + n + "; "
		}
		s.Exec(ctx, text, 0)
		s.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema, 0)
	}
	for schema, text := range map[string]string{"qa_set_from": from, "qa_set_to": to} {
		drop(schema)
		exec(t, s, "CREATE SCHEMA "+schema)
		t.Cleanup(func() { drop(schema) })
		runScript(t, s, strings.ReplaceAll(text, "{s}", schema))
	}
	rows := func() (out string) {
		for _, n := range []string{"s001", "s010", "s020", "s230", "s301", "k01", "k12", "k20", "rekey", "room"} {
			if slices.Contains(names, n) {
				out += fmt.Sprint(n, exec(t, s, "SELECT * FROM qa_set_from."+n+" ORDER BY 1").Rows)
			}
		}
		return out
	}
	was := rows()
	m := thereAndBack(t, s, s, "qa_set_from", "qa_set_to", `room: its index "room_c"`, "index settings: room.PK__room")
	if now := rows(); now != was {
		t.Errorf("the rows were %s and are %s", was, now)
	}
	if err := s.Apply(ctx, statements(m.Up)); err != nil {
		t.Fatal(err)
	}
	if now := rows(); now != was {
		t.Errorf("after up the rows are %s", now)
	}
	const state = `SELECT t.name, CASE WHEN i.is_primary_key = 1 THEN 'pk' ELSE i.name END, i.type, i.is_disabled, i.is_padded, i.ignore_dup_key, i.fill_factor % 100, (SELECT MAX(p.data_compression) FROM sys.partitions p WHERE p.object_id = i.object_id AND p.index_id = i.index_id)
		FROM sys.indexes i JOIN sys.tables t ON t.object_id = i.object_id WHERE t.schema_id = SCHEMA_ID('$') AND t.name NOT IN ('room') ORDER BY 1, 2, 3`
	a, b := exec(t, s, strings.ReplaceAll(state, "$", "qa_set_from")).Rows, exec(t, s, strings.ReplaceAll(state, "$", "qa_set_to")).Rows
	for i := range min(len(a), len(b)) {
		if fmt.Sprint(a[i]) != fmt.Sprint(b[i]) {
			t.Errorf("%v, want %v", a[i], b[i])
		}
	}
	if len(a) != len(b) {
		t.Errorf("%d indexes, want %d", len(a), len(b))
	}
}
