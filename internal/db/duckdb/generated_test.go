package duckdb

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
	"manydb/internal/tools"
)

func TestColumnTexts(t *testing.T) {
	var got []string
	for _, c := range columnTexts(`CREATE TABLE b."a (b"(a INTEGER, "c, ""x" INTEGER GENERATED ALWAYS AS(((a + 1) * 2)), "COLLATE" ENUM('a, COLLATE x', 'GENERATED ALWAYS AS('), n DECIMAL(10,2) UNIQUE, ` +
		`s VARCHAR COLLATE NOCASE.NOACCENT DEFAULT('x, COLLATE de)'), d VARCHAR COLLATE "de.nocase" GENERATED ALWAYS AS((upper(s) || ')')), g STRUCT(x INTEGER, "COLLATE" VARCHAR), ` +
		`l VARCHAR COLLATE nocase USING COMPRESSION ZSTD, v VARCHAR DEFAULT('a' COLLATE nocase), h VARCHAR GENERATED ALWAYS AS(s COLLATE de), i INTEGER[3] NOT NULL, CHECK((s COLLATE de != '')), PRIMARY KEY(a));`) {
		if x := strings.Join([]string{c.name, c.collation, c.expr, c.compression}, "|"); !strings.HasSuffix(x, "|||") {
			got = append(got, x)
		}
	}
	want := []string{`c, "x||((a + 1) * 2)|`, `s|NOCASE.NOACCENT||`, `d|"de.nocase"|(upper(s) || ')')|`, `l|nocase||ZSTD`, `h||s COLLATE de|`}
	if !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	for _, x := range []string{"", "CREATE VIEW v AS SELECT 1;", "CREATE TABLE t(a INTEGER", "CREATE TABLE t(a VARCHAR COLLATE", "CREATE TABLE t(a INTEGER GENERATED ALWAYS AS(", "CREATE TABLE t(a USING COMPRESSION", "(", "(,)"} {
		columnTexts(x) // ends
	}
}

const generatedTable = `CREATE TABLE g (a INTEGER, c INT GENERATED ALWAYS AS (a + 1), "the double" INT AS (c * 2), s VARCHAR COLLATE nocase, up AS (upper(s) || ')'), m VARCHAR COLLATE NOCASE.NOACCENT DEFAULT 'x, COLLATE de', p VARCHAR DEFAULT 'y', PRIMARY KEY (a))`

// #970: a generated column was read as one with a default, and a collation not at all.
func TestGeneratedColumnsAndCollations(t *testing.T) {
	s := open(t, false)
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatal(q, err)
		}
		return r
	}
	run(generatedTable)
	read := func(ref db.ObjRef) (out []string) {
		t.Helper()
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cols {
			out = append(out, strings.TrimRight(strings.Join([]string{c.Name, c.Type, c.Default, c.Extra}, "|"), "|"))
		}
		return out
	}
	ref := db.ObjRef{Schema: "main", Name: "g", Kind: db.KindTable}
	want := []string{"a|INTEGER", "c|INTEGER||GENERATED ALWAYS AS ((a + 1)) VIRTUAL", "the double|INTEGER||GENERATED ALWAYS AS ((c * 2)) VIRTUAL", "s|VARCHAR COLLATE nocase",
		"up|VARCHAR COLLATE nocase||GENERATED ALWAYS AS ((upper(s) || ')')) VIRTUAL", "m|VARCHAR COLLATE NOCASE.NOACCENT|'x, COLLATE de'", "p|VARCHAR|'y'"}
	if got := read(ref); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}

	// the definition and a planned table are the table again
	kept := func(name string) string {
		return strings.ReplaceAll(db.FormatValue(run("SELECT sql FROM duckdb_tables() WHERE table_name = '" + name + "'").Rows[0][0]), "TABLE "+name+"(", "TABLE g(")
	}
	text, err := s.DDL(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	was := kept("g")
	cols, _ := s.Columns(ctx, ref)
	run("DROP TABLE g")
	run(text)
	if now := kept("g"); now != was {
		t.Errorf("%s\nis now\n%s", was, now)
	}
	sts, err := s.PlanTable(nil, &db.TableDef{Name: "planned", Columns: cols, PrimaryKey: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, sts); err != nil {
		t.Fatal(err)
	}
	if now := kept("planned"); now != was {
		t.Errorf("%s\nis planned as\n%s", was, now)
	}

	if err := s.Apply(ctx, []db.Statement{{Text: "INSERT INTO g (a, s) VALUES (1, 'Ann'), (5, 'bob')"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: "c", Op: ">", Value: "1", Enabled: true}, {Column: "up", Op: "=", Value: "ann)", Enabled: true}}}, Sort: []db.Sort{{Column: "the double", Desc: true}}, Limit: 10})
	if err != nil || len(rows.Rows) != 1 || fmt.Sprint(rows.Rows[0][2]) != "4" {
		t.Errorf("%v %v", rows, err)
	}
}

func TestPlanGeneratedColumns(t *testing.T) {
	s := open(t, false)
	def := func(ddl string) *db.TableDef {
		t.Helper()
		if err := s.Apply(ctx, []db.Statement{{Text: "DROP TABLE IF EXISTS g"}, {Text: ddl}}); err != nil {
			t.Fatal(err)
		}
		ref := db.ObjRef{Schema: "main", Name: "g", Kind: db.KindTable}
		d := &db.TableDef{Schema: "main", Name: "g"}
		var err error
		if d.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if d.Indexes, err = s.Indexes(ctx, ref); err != nil {
			t.Fatal(err)
		}
		for i := range d.Columns {
			d.Columns[i].OrigName = d.Columns[i].Name
		}
		return d
	}
	col := func(d *db.TableDef, name string) *db.Column {
		return &d.Columns[slices.IndexFunc(d.Columns, func(c db.Column) bool { return c.Name == name })]
	}
	drop := func(d *db.TableDef, names ...string) {
		d.Columns = slices.DeleteFunc(d.Columns, func(c db.Column) bool { return slices.Contains(names, c.Name) })
	}
	var before *db.TableDef // read once for all that change nothing
	was := ""
	const chain = "CREATE TABLE g (a INT, c INT AS (a + 1), d INT AS (c * 2), k VARCHAR UNIQUE, s VARCHAR, v VARCHAR)"
	for _, x := range []struct {
		name, ddl string
		edit      func(d *db.TableDef)
		says      string // "" = it is planned and runs
	}{
		{"add", chain, func(d *db.TableDef) {
			d.Columns = append(d.Columns, db.Column{Name: "n", Type: "INTEGER", Nullable: true, Extra: "GENERATED ALWAYS AS (a) VIRTUAL"})
		}, `column "n" is not added`},
		{"stop", chain, func(d *db.TableDef) { col(d, "c").Extra = "" }, `column "c" stays a generated one`},
		{"start", chain, func(d *db.TableDef) { col(d, "v").Extra = "GENERATED ALWAYS AS (a) VIRTUAL" }, `column "v" stays an ordinary one`},
		{"expression", chain, func(d *db.TableDef) { col(d, "c").Extra = "GENERATED ALWAYS AS (a + 2) VIRTUAL" }, `column "c" keeps its expression`},
		{"type", chain, func(d *db.TableDef) { col(d, "c").Type = "BIGINT" }, `column "c" stays as it is`},
		{"type below", chain, func(d *db.TableDef) { col(d, "a").Type = "BIGINT" }, `made from`},
		{"drop below", chain, func(d *db.TableDef) { drop(d, "a") }, `column "a" is not dropped: the generated column "c"`},
		{"type of a key", chain, func(d *db.TableDef) { col(d, "k").Type = "VARCHAR COLLATE nocase" }, `UNIQUE constraint`},
		{"index", chain + "; CREATE INDEX gi ON g (a)", func(d *db.TableDef) { col(d, "s").Type = "VARCHAR COLLATE nocase" }, `drop the index ("gi")`},
		{"index goes", chain + "; CREATE INDEX gi ON g (a)", func(d *db.TableDef) { col(d, "s").Type, d.Indexes = "VARCHAR COLLATE nocase", d.Indexes[:1] }, ""},
		{"drop all", "CREATE TABLE g (a INT, c INT AS (a + 1), d INT AS (c * 2), z INT)", func(d *db.TableDef) { drop(d, "a", "c", "d") }, ""},
		{"rename", chain, func(d *db.TableDef) { col(d, "a").Name = "a2" }, ""},
		{"collation", chain, func(d *db.TableDef) { col(d, "s").Type = "VARCHAR COLLATE de.nocase" }, ""},
		{"no collation", "CREATE TABLE g (s VARCHAR COLLATE nocase)", func(d *db.TableDef) { col(d, "s").Type = "VARCHAR" }, ""},
		{"new collation", chain, func(d *db.TableDef) {
			d.Columns = append(d.Columns, db.Column{Name: "n", Type: "VARCHAR COLLATE nocase", Nullable: true})
		}, ""},
	} {
		if was != x.ddl {
			before, was = def(x.ddl), x.ddl
		}
		old := before
		n := *old
		n.Columns, n.Indexes = slices.Clone(old.Columns), slices.Clone(old.Indexes)
		x.edit(&n)
		sts, err := s.PlanTable(old, &n)
		if x.says == "" {
			was = ""
		}
		if x.says != "" {
			var left db.LeftOut
			if !errors.As(err, &left) || !strings.Contains(err.Error(), x.says) {
				t.Errorf("%s: %v", x.name, err)
			}
			continue
		}
		if err == nil {
			err = s.Apply(ctx, sts)
		}
		if err != nil || len(sts) == 0 {
			t.Errorf("%s: %v %v", x.name, sts, err)
			continue
		}
		cols, _ := s.Columns(ctx, db.ObjRef{Schema: "main", Name: "g", Kind: db.KindTable})
		for i, c := range cols {
			if w := n.Columns[i]; c.Name != w.Name || c.Type != w.Type {
				t.Errorf("%s: %+v, want %+v", x.name, c, w)
			}
		}
	}
}

// Every INSERT that the program writes leaves a generated column out, and a file with the structure makes the same table.
func TestInsertsLeaveGeneratedColumnsOut(t *testing.T) {
	s, empty := open(t, false), open(t, false)
	do := func(s db.Session, q string) string {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%.300s: %v", q, err)
		}
		return fmt.Sprint(r.Rows)
	}
	do(s, generatedTable)
	do(s, "INSERT INTO g (a, s, m) VALUES (1, 'Ann', 'é'), (2, 'bob', NULL)")
	ref := db.ObjRef{Schema: "main", Name: "g", Kind: db.KindTable}
	cols, err := s.Columns(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	const rows, def = "FROM g ORDER BY a", "SELECT sql FROM duckdb_tables() WHERE table_name = 'g'"

	ddl, _ := s.DDL(ctx, ref)
	var b bytes.Buffer
	if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "sql", Dialect: "duckdb", Schema: "main", Table: "g", Structure: true, DDL: ddl}, &b, nil); err != nil {
		t.Fatal(err)
	}
	for _, st := range db.Split("duckdb", b.String()) {
		do(empty, st.Text)
	}
	if x, y := do(s, rows), do(empty, rows); x != y || do(s, def) != do(empty, def) {
		t.Errorf("%s\n%s\n%s", x, y, b.String())
	}

	b.Reset() // a CSV has the values of all columns
	if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "csv", Dialect: "duckdb"}, &b, nil); err != nil {
		t.Fatal(err)
	}
	do(empty, "DELETE FROM g")
	if err := importer.Run(ctx, empty, &b, importer.Options{Source: "csv", Header: true, Table: ref}, nil); err != nil {
		t.Fatal(err)
	}
	if x, y := do(s, "SELECT * EXCLUDE m "+rows), do(empty, "SELECT * EXCLUDE m "+rows); x != y {
		t.Errorf("%s\n%s", x, y)
	}

	from, err := empty.Exec(ctx, "FROM g WHERE a = 1", 0)
	if err != nil {
		t.Fatal(err)
	}
	to, _ := s.Exec(ctx, "SELECT * REPLACE (CASE a WHEN 1 THEN 'Eve' ELSE s END AS s, CASE a WHEN 1 THEN 'EVE)' ELSE up END AS up) FROM g", 0)
	diff, _, err := tools.DataDiffChecked(from, to, []string{"a"}, "duckdb", cols)
	if err != nil || len(diff) != 2 {
		t.Fatalf("%+v %v", diff, err)
	}
	fake, err := tools.FakeFor(ctx, empty, ref, cols, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	do(empty, "DELETE FROM g WHERE a = 2")
	for i := range diff {
		diff[i].ObjRef = ref
	}
	sts, err := empty.Plan(append(diff, fake...))
	if err == nil {
		err = empty.Apply(ctx, sts)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := do(empty, "SELECT count(*), count(*) FILTER (c = a + 1 AND up = upper(s) || ')'), max(up) FILTER (a = 1) FROM g"); got != "[[5 5 EVE)]]" {
		t.Error(got)
	}
}
