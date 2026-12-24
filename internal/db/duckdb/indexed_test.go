package duckdb

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/tools"
)

func TestIndexParts(t *testing.T) {
	for sql, want := range map[string][2]string{
		`CREATE INDEX i ON s.t("a (b");`:                                              {"art", ""},
		`CREATE UNIQUE INDEX "USING (" ON t(a, (lower(v))) WITH (foo = 3, b = ')' );`: {"art", "WITH (foo = 3, b = ')' )"},
		`CREATE INDEX i ON t USING HNSW (v) WITH (metric = 'cosine' );`:               {"hnsw", "WITH (metric = 'cosine' )"},
		``: {"art", ""}, `CREATE INDEX i ON t(`: {"art", ""},
	} {
		if using, options := indexParts(sql); using != want[0] || options != want[1] {
			t.Errorf("%s: %q %q", sql, using, options)
		}
	}
	to := map[string]string{"a": "b", "b": "a", "s": `x"y`}
	if got := renamedIn(`((a + "B") + a(s.a) + 'a')`, to); got != `(("b" + "a") + a("x""y".a) + 'a')` {
		t.Error(got)
	}
}

// fileWith is a new file after ddl, and the values that a query of it answers.
func fileWith(t *testing.T, ddl string) (s db.Session, one func(q string) string) {
	t.Helper()
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	s, err := (drv{}).Open(ctx, config.Connection{Name: "t", Driver: config.DuckDB, Database: filepath.Join(t.TempDir(), "x.duckdb")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: strings.TrimSuffix(strings.TrimSpace(ddl), ";")}}); err != nil {
		t.Fatal(err)
	}
	return s, func(q string) string {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var out []string
		for _, row := range r.Rows {
			for _, v := range row {
				out = append(out, db.FormatValue(v))
			}
		}
		return strings.Join(out, "|")
	}
}

// readDef is what the structure editor has: without the CHECK constraints.
func readDef(t *testing.T, s db.Session, name string) *db.TableDef {
	t.Helper()
	ref := db.ObjRef{Schema: "main", Name: name, Kind: db.KindTable}
	d := &db.TableDef{Schema: "main", Name: name}
	var err error
	if d.Columns, err = s.Columns(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if d.Indexes, err = s.Indexes(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if d.ForeignKeys, err = s.ForeignKeys(ctx, ref); err != nil {
		t.Fatal(err)
	}
	for i := range d.Columns {
		d.Columns[i].OrigName = d.Columns[i].Name
	}
	return d
}

const (
	allIndexes = "SELECT sql FROM duckdb_indexes() ORDER BY index_name"
	state      = "SELECT sql, comment FROM duckdb_tables() UNION ALL SELECT sql, comment FROM duckdb_indexes() ORDER BY 1"
)

// #1093: DuckDB refuses these changes while the table has any index.
func TestChangeColumnsOfAnIndexedTable(t *testing.T) {
	const ddl = `CREATE SEQUENCE sq START 1000;
		CREATE TABLE par (x INT PRIMARY KEY); INSERT INTO par VALUES (1), (2);
		CREATE TABLE t (id INT PRIMARY KEY DEFAULT nextval('sq'), p INT REFERENCES par (x), u INT UNIQUE, b INT CHECK (b >= 0), "m m" INT, g INT AS (id + 1), v VARCHAR DEFAULT 'd', z INT, l VARCHAR USING COMPRESSION zstd NOT NULL);
		INSERT INTO t (id, p, u, b, "m m", v, z, l) SELECT i, 1, i, i, i, 'v' || i, i, 'l' FROM range(1000) r(i);
		CREATE INDEX i1 ON t ("m m") WITH (foo = 3); CREATE UNIQUE INDEX i2 ON t (id, (lower(v) || 'v')); CREATE INDEX i3 ON t (v);
		COMMENT ON INDEX i1 IS 'it''s one'; COMMENT ON TABLE t IS 'the table'; COMMENT ON COLUMN t.z IS 'zed'; CREATE VIEW vw AS SELECT id, l FROM t`
	col := func(d *db.TableDef, name string) *db.Column {
		return &d.Columns[slices.IndexFunc(d.Columns, func(c db.Column) bool { return c.Name == name })]
	}
	drop := func(d *db.TableDef, names ...string) {
		d.Columns = slices.DeleteFunc(d.Columns, func(c db.Column) bool { return slices.Contains(names, c.Name) })
	}
	const i1, i2, i3 = `CREATE INDEX i1 ON t("m m") WITH (foo = 3 );`, `CREATE UNIQUE INDEX i2 ON t(id, ((lower(v) || 'v')));`, `CREATE INDEX i3 ON t(v);`
	for _, x := range []struct {
		name    string
		edit    func(d *db.TableDef)
		indexes []string
		copied  bool
	}{
		{"drop behind", func(d *db.TableDef) { drop(d, "z") }, []string{i1, i2, i3}, false},
		{"drop before", func(d *db.TableDef) { drop(d, "b") }, []string{i1, i2, i3}, true},
		{"drop indexed", func(d *db.TableDef) { drop(d, "v") }, []string{i1}, true},
		{"rename indexed", func(d *db.TableDef) { col(d, "v").Name = `v"2`; col(d, "m m").Name = "v" }, []string{`CREATE INDEX i1 ON t(v) WITH (foo = 3 );`, `CREATE UNIQUE INDEX i2 ON t(id, ((lower("v""2") || 'v')));`, `CREATE INDEX i3 ON t("v""2");`}, false},
		{"type indexed", func(d *db.TableDef) { col(d, "m m").Type = "VARCHAR" }, []string{i1, i2, i3}, true},
		{"rename, type, null", func(d *db.TableDef) {
			col(d, "l").Nullable, col(d, "u").Nullable, col(d, "z").Type, col(d, "z").Name = true, false, "BIGINT", "z 2"
		}, []string{i1, i2, i3}, false},
		{"table", func(d *db.TableDef) { d.Name = "t 2" }, []string{strings.Replace(i1, "ON t", `ON "t 2"`, 1), strings.Replace(i2, "ON t", `ON "t 2"`, 1), strings.Replace(i3, "ON t", `ON "t 2"`, 1)}, false},
		{"table and all", func(d *db.TableDef) {
			drop(d, "b")
			col(d, "z").Name, col(d, "m m").Type, d.Name = "zz", "BIGINT", "t2"
			d.Columns = append(d.Columns, db.Column{Name: "new", Type: "INTEGER", Nullable: true, Default: "7", HasDef: true})
			d.Indexes = append(slices.DeleteFunc(d.Indexes, func(x db.Index) bool { return x.Name == "i3" }), db.Index{Name: "i4", Columns: []string{"new"}})
		}, []string{strings.Replace(i1, "ON t", "ON t2", 1), strings.Replace(i2, "ON t", "ON t2", 1), `CREATE INDEX i4 ON t2("new");`}, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			ddl, keys := ddl, 1
			if strings.HasPrefix(x.name, "table") {
				ddl, keys = strings.Replace(ddl, "p INT REFERENCES par (x)", "p INT", 1), 0
			}
			s, one := fileWith(t, ddl)
			old := readDef(t, s, "t")
			n := *old
			n.Columns, n.Indexes = slices.Clone(old.Columns), slices.Clone(old.Indexes)
			x.edit(&n)
			sum := `SELECT count(*), sum(id), sum(g), count(p) FROM "` + n.Name + `"`
			rows := strings.ReplaceAll(sum, n.Name, "t")
			was := one(rows)
			sts, err := s.PlanTable(old, &n)
			if err != nil {
				t.Fatal(err)
			}
			if copied := slices.ContainsFunc(sts, func(st db.Statement) bool { return strings.HasPrefix(st.Text, "INSERT INTO ") }); copied != x.copied || !strings.Contains(sts[0].Shown(), "/* DuckDB changes no column") {
				t.Errorf("copied %v: %+v", copied, sts)
			}
			before := one(state)
			if err := s.Apply(ctx, append(slices.Clone(sts), db.Statement{Text: "SELECT error('refused')"})); err == nil || one(state) != before || one(rows) != was {
				t.Fatalf("half way: %v\n%s", err, one(state))
			}
			if err := s.Apply(ctx, sts); err != nil {
				t.Fatalf("%v\n%+v", err, sts)
			}
			if got := one(allIndexes); got != strings.Join(x.indexes, "|") {
				t.Errorf("%s", got)
			}
			if got := one(sum); got != was {
				t.Errorf("%s, was %s", got, was)
			}
			now := readDef(t, s, n.Name)
			for i, c := range n.Columns {
				if g := now.Columns[i]; g.Name != c.Name || g.Type != c.Type || g.Nullable != c.Nullable || g.Default != c.Default || g.Extra != c.Extra {
					t.Errorf("%+v, want %+v", g, c)
				}
			}
			if len(now.Columns) != len(n.Columns) || len(now.ForeignKeys) != keys {
				t.Errorf("%+v", now)
			}
			z := slices.IndexFunc(n.Columns, func(c db.Column) bool { return c.OrigName == "z" })
			want := "the table|it's one"
			if z >= 0 {
				want += "|zed"
			}
			if got := one("SELECT comment FROM duckdb_tables() WHERE comment IS NOT NULL UNION ALL SELECT comment FROM duckdb_indexes() WHERE comment IS NOT NULL UNION ALL SELECT comment FROM duckdb_columns() WHERE comment IS NOT NULL"); got != want {
				t.Errorf("comments: %s", got)
			}
			if sql := one("SELECT sql FROM duckdb_tables() WHERE table_name <> 'par'"); !strings.Contains(sql, "USING COMPRESSION ZSTD") {
				t.Error(sql)
			}
			if keys == 0 {
				return
			}
			one("DELETE FROM par WHERE x = 2") // DuckDB keeps the referencing table in the referenced one
			if _, err := s.Exec(ctx, "DELETE FROM par WHERE x = 1", 0); err == nil {
				t.Error("the foreign key is gone")
			}
			one(`UPDATE t SET l = 'q' WHERE id = 3`)
			one("FROM vw LIMIT 1")
		})
	}

	// refused by the rows: nothing has changed
	s, one := fileWith(t, ddl)
	old := readDef(t, s, "t")
	n := *old
	n.Columns = slices.Clone(old.Columns)
	col(&n, "v").Type = "INTEGER"
	before := one(state)
	sts, err := s.PlanTable(old, &n)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, sts); err == nil || !strings.Contains(err.Error(), "Could not convert") || one(state) != before || one("SELECT count(*) FROM t") != "1000" {
		t.Errorf("%v\n%s", err, one(state))
	}
}

// What DuckDB cannot do at all is said before anything is sent, and each of these it does refuse.
func TestPlanSaysWhatStaysOfAnIndexedTable(t *testing.T) {
	const ddl = `CREATE TABLE par (x INT PRIMARY KEY, q INT); CREATE INDEX pi ON par (q);
		CREATE TABLE t (a INT, u INT UNIQUE, p INT REFERENCES PAR (x), k INT, k2 INT, CHECK (k > k2), z INT); CREATE INDEX i ON t (z);
		CREATE TABLE me (id INT PRIMARY KEY, up INT REFERENCES me (id), m INT, z INT); CREATE INDEX mi ON me (m);
		CREATE TABLE tr (a INT, b INT); CREATE TRIGGER trg AFTER INSERT ON tr REFERENCING NEW TABLE AS n FOR EACH STATEMENT INSERT INTO par SELECT a, b FROM n`
	s, _ := fileWith(t, ddl)
	for _, x := range []struct{ table, change, says string }{
		{"t", `DROP COLUMN a`, `stands before one of a primary key, UNIQUE constraint or foreign key ("u")`}, {"t", `DROP COLUMN u`, "cannot drop a column of a primary key"},
		{"t", `DROP COLUMN p`, "or foreign key"}, {"t", `DROP COLUMN k`, "CHECK constraint that is on other columns"},
		{"t", `RENAME COLUMN p TO p2`, "cannot rename a column of a foreign key"}, {"t", `ALTER COLUMN p TYPE BIGINT`, "or foreign key"}, {"t", `ALTER COLUMN k TYPE BIGINT`, "CHECK constraint"},
		{"par", `DROP COLUMN q`, `foreign key of another one ("t")`}, {"par", `RENAME COLUMN q TO q2`, `foreign key of another one ("t")`}, {"par", `ALTER COLUMN q SET NOT NULL`, `foreign key of another one ("t")`},
		{"par", `RENAME TO par2`, "keeps its name"}, {"t", `RENAME TO t9`, "leave the old one in the tables that its foreign keys reference"}, {"me", `DROP COLUMN m`, "references itself"}, {"me", `ALTER COLUMN m TYPE BIGINT`, "references itself"}, {"me", `RENAME COLUMN id TO i2`, "foreign key"},
		{"tr", `RENAME COLUMN b TO b2`, `has a trigger ("trg")`}, {"me", `DROP COLUMN z`, ""},
	} {
		old := readDef(t, s, x.table)
		n := *old
		n.Columns = slices.Clone(old.Columns)
		w := strings.Fields(x.change)
		at := slices.IndexFunc(n.Columns, func(c db.Column) bool { return len(w) > 2 && c.Name == w[2] })
		switch {
		case w[0] == "DROP":
			n.Columns = slices.Delete(n.Columns, at, at+1)
		case w[1] == "TO":
			n.Name = w[2]
		case w[0] == "RENAME":
			n.Columns[at].Name = w[4]
		case w[3] == "TYPE":
			n.Columns[at].Type = w[4]
		default:
			n.Columns[at].Nullable = false
		}
		sts, err := s.PlanTable(old, &n)
		if x.says == "" {
			if err == nil {
				err = s.Apply(ctx, sts)
			}
			if err != nil {
				t.Errorf("%s: %v", x.change, err)
			}
			continue
		}
		var left db.LeftOut
		if err == nil || !errors.As(err, &left) && w[1] != "TO" || !strings.Contains(err.Error(), x.says) {
			t.Errorf("%s of %s: %v %v", x.change, x.table, sts, err)
		}
		if _, err := s.Exec(ctx, "ALTER TABLE "+x.table+" "+x.change, 0); err == nil {
			t.Errorf("DuckDB does %s of %s", x.change, x.table)
		}
	}
}

// Up, and there is nothing more to do; down, and the tables are as they were.
func TestSchemaDiffOfIndexedTables(t *testing.T) {
	const one, two = "CREATE INDEX i ON t (m)", "CREATE INDEX i ON t (m) WITH (foo = 1); CREATE UNIQUE INDEX j ON t (id, (lower(v)))"
	const own = "CREATE INDEX i ON t (z)" // goes with column m, which only the first schema has it on too
	var from, to strings.Builder
	n := 0
	for _, x := range [][2]string{{one, "DROP COLUMN z"}, {two, "DROP COLUMN a"}, {own, "DROP COLUMN m"}, {two, "RENAME COLUMN a TO aa"}, {one, "ALTER COLUMN a TYPE BIGINT"}, {two, "ALTER COLUMN m TYPE VARCHAR"}, {"", "DROP COLUMN a"}, {one, "ADD COLUMN g INT"}} {
		n++
		mine := func(indexes string) string {
			return strings.NewReplacer("INDEX ", fmt.Sprintf("INDEX x%d", n), "ON t ", fmt.Sprintf("ON t%d ", n)).Replace(indexes)
		}
		table := fmt.Sprintf("CREATE TABLE t%d (id INT PRIMARY KEY, u INT UNIQUE, a INT, m INT, v VARCHAR USING COMPRESSION zstd, z INT, CHECK (id >= 0));\n", n)
		fmt.Fprintf(&from, "%sINSERT INTO t%d SELECT i, i, i, i, i, i FROM range(10) r(i);\n%s;\n", table, n, mine(x[0]))
		if x[0] == own {
			from.WriteString(mine("CREATE INDEX k ON t (m)") + ";\n")
		}
		if x[1] == "RENAME COLUMN a TO aa" { // a down script finds the order of the up script
			table = strings.Replace(table, "a INT, m INT", "m INT, a INT", 1)
		}
		fmt.Fprintf(&to, "%sALTER TABLE t%d %s;\n%s;\n", table, n, x[1], mine(x[0]))
	}
	s, ask := fileWith(t, from.String())
	other, _ := fileWith(t, to.String())
	read := func(s db.Session) tools.Schema {
		t.Helper()
		sc, err := tools.ReadSchema(ctx, s, "main", nil)
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}
	a, b := read(s), read(other)
	m, err := tools.Migrate(a, b, s.PlanTable, tools.MigrationOptions{Dialect: "duckdb"})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Left) > 0 {
		t.Error(m.Left)
	}
	for _, x := range []struct {
		steps []tools.Step
		want  tools.Schema
	}{{m.Up, b}, {m.Down, a}} {
		var sts []db.Statement
		for _, st := range x.steps {
			sts = append(sts, st.Statement)
		}
		if err := s.Apply(ctx, sts); err != nil {
			t.Fatal(err)
		}
		if k, d, err := tools.Compare(read(s), x.want, s.PlanTable, "duckdb"); len(k)+len(d) > 0 {
			t.Fatalf("%v %v %v", k, d, err)
		}
		if got := ask("SELECT count(*), sum(id) FROM (SELECT id FROM t1 UNION ALL SELECT id FROM t2 UNION ALL SELECT id FROM t6)"); got != "30|135" {
			t.Error(got)
		}
	}
	if got := ask("SELECT count(*) FROM duckdb_tables() WHERE contains(sql, 'USING COMPRESSION ZSTD') AND table_name LIKE 't%'"); got != fmt.Sprint(n) {
		t.Errorf("%s of %d tables have their compression", got, n)
	}
}

// A new table that references one that changes is made after the change; the down script has it in the way.
func TestSchemaDiffWithANewReference(t *testing.T) {
	const p = "CREATE TABLE p (x INT PRIMARY KEY, y INT, z INT); CREATE INDEX pi ON p (y);"
	s, _ := fileWith(t, p)
	other, _ := fileWith(t, p+"ALTER TABLE p ADD COLUMN w INT; DROP INDEX pi; ALTER TABLE p DROP COLUMN z; CREATE INDEX pi ON p (y); CREATE TABLE a_child (x INT REFERENCES p (x))")
	a, err := tools.ReadSchema(ctx, s, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := tools.ReadSchema(ctx, other, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := tools.Migrate(a, b, s.PlanTable, tools.MigrationOptions{Dialect: "duckdb"})
	if err != nil || len(m.Left) != 1 || !strings.Contains(m.Left[0], `the down script: DuckDB drops, renames and changes no column of a table that a foreign key of another one ("a_child") references`) {
		t.Errorf("%+v %v", m, err)
	}
	keep, _, err := tools.Compare(a, b, s.PlanTable, "duckdb")
	if err == nil {
		err = s.Apply(ctx, keep)
	}
	if err != nil || len(keep) != 5 {
		t.Errorf("%+v %v", keep, err)
	}
}

// #1136: the sidebar's rename. DuckDB renames a table with a foreign key and then refuses every DELETE from the table it references.
func TestRenameFromTheSidebar(t *testing.T) {
	const ddl = `CREATE TABLE p (x INT PRIMARY KEY, y INT); INSERT INTO p VALUES (1, 1), (2, 2);
		CREATE TABLE c (id INT PRIMARY KEY, f INT REFERENCES p (x)); INSERT INTO c VALUES (1, 1); CREATE INDEX ci ON c (id);
		CREATE TABLE me (id INT PRIMARY KEY, up INT REFERENCES me (id)); CREATE TABLE plain (a INT);
		CREATE SCHEMA s; CREATE TABLE s.t (a INT, b INT); INSERT INTO s.t VALUES (1, 2); CREATE INDEX i ON s.t (b); CREATE UNIQUE INDEX j ON s.t ((a + b)); COMMENT ON INDEX s.i IS 'why'`
	s, one := fileWith(t, ddl)
	rename := func(schema, name, to string) ([]db.Statement, error) {
		return s.PlanAdmin(db.OpRenameObject, db.ObjRef{Schema: schema, Name: name, Kind: db.KindTable}, map[string]string{"new_name": to})
	}
	before := one(state)
	for name, says := range map[string]string{"c": "foreign keys reference", "me": "foreign keys reference", "p": `foreign key of another one ("c")`, "gone": "not found"} {
		if sts, err := rename("main", name, "other"); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %+v %v", name, sts, err)
		}
	}
	if sts, err := rename("main", "plain", "plain 2"); err != nil || len(sts) != 1 || sts[0].Text != `ALTER TABLE "main"."plain" RENAME TO "plain 2"` {
		t.Errorf("%+v %v", sts, err)
	}
	sts, err := rename("s", "t", "t 2")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, append(slices.Clone(sts), db.Statement{Text: "SELECT error('refused')"})); err == nil || one(state) != before {
		t.Fatalf("half way: %v\n%s", err, one(state))
	}
	if err := s.Apply(ctx, sts); err != nil {
		t.Fatalf("%v\n%+v", err, sts)
	}
	if got := one(`SELECT sql, comment FROM duckdb_indexes() WHERE schema_name = 's' ORDER BY index_name`); got != `CREATE INDEX i ON s."t 2"(b);|why|CREATE UNIQUE INDEX j ON s."t 2"(((a + b)));|NULL` {
		t.Error(got)
	}
	if got := one(`FROM s."t 2"`); got != "1|2" {
		t.Error(got)
	}
	one("DELETE FROM p WHERE x = 2")
}
