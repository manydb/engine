package duckdb

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

var ctx = context.Background()

func TestParseSets(t *testing.T) {
	sets, err := parseSets([]byte(`[{"a":1,"a":2,"s":"x\"y","n":null,"b":true,"f":1.5,"big":170141183460469231731687303715884105727,"l":[1, 2],"o":{"k": "v"},"nan":NaN,"inf":-Infinity,"t":"NaN stays"}]
[]
[{"only":9007199254740993}]`))
	if err != nil || len(sets) != 3 {
		t.Fatalf("%v %v", sets, err)
	}
	if !reflect.DeepEqual(sets[0].names, []string{"a", "a", "s", "n", "b", "f", "big", "l", "o", "nan", "inf", "t"}) {
		t.Errorf("names keep order and duplicates: %v", sets[0].names)
	}
	want := []any{int64(1), int64(2), `x"y`, nil, true, 1.5, "170141183460469231731687303715884105727", "[1,2]", `{"k":"v"}`, "NaN", "-Infinity", "NaN stays"}
	if got := sets[0].cells(nil)[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("values\n got %#v\nwant %#v", got, want)
	}
	if len(sets[1].rows) != 0 || sets[2].cells(nil)[0][0] != int64(9007199254740993) {
		t.Errorf("empty set / exact big integer: %v %v", sets[1], sets[2])
	}
	if s, err := parseSets(nil); err != nil || len(s) != 0 {
		t.Errorf("no output: %v %v", s, err)
	}
	for _, bad := range []string{"plain text", `[{"a":1}`, `{"a":1}`, `[1,2]`} {
		if _, err := parseSets([]byte(bad)); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
}

func TestStatementTerminator(t *testing.T) {
	if got := one("SELECT 1 -- note"); got != "SELECT 1 -- note\n;\n" {
		t.Errorf("a trailing comment must not swallow the terminator: %q", got)
	}
	if got := one("  SELECT 1;;  \n"); got != "SELECT 1\n;\n" {
		t.Errorf("%q", got)
	}
}

func TestLiterals(t *testing.T) {
	for v, want := range map[any]string{"it's": "'it''s'", `a\b`: `'a\b'`, int64(-3): "-3", 1.5: "1.5", true: "TRUE", nil: "NULL"} {
		if got := lit(v); got != want {
			t.Errorf("lit(%#v) = %s, want %s", v, got, want)
		}
	}
	if got := lit([]byte{0, 255}); got != "from_hex('00ff')" {
		t.Errorf("blob literal %s", got)
	}
	got, err := sqlbase.Inline(`SELECT '$1', "$2" FROM t WHERE a = $1 AND b = $12 AND c = $2`, []any{"x", int64(2), 3, 4, 5, 6, 7, 8, 9, 10, 11, "twelve"}, dialect.Param, lit)
	if err != nil || got != `SELECT '$1', "$2" FROM t WHERE a = 'x' AND b = 'twelve' AND c = 2` {
		t.Errorf("%q %v", got, err)
	}
	if _, err := sqlbase.Inline("SELECT $1", []any{1, 2}, dialect.Param, lit); err == nil {
		t.Error("an unused value went unnoticed")
	}
}

func TestToolMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: filepath.Join(t.TempDir(), "a.duckdb")}, nil)
	if err == nil || !strings.Contains(err.Error(), "command-line tool") {
		t.Errorf("%v", err)
	}
	if _, err := Tool(config.Connection{Tools: map[string]string{"duckdb": "/no/such/duckdb"}}); err == nil {
		t.Error("a missing tools.duckdb was accepted")
	}
}

func TestOpenRefusals(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]config.Connection{
		"empty path": {Name: "x"}, "memory": {Name: "x", Database: ":memory:"}, "folder": {Name: "x", Database: dir},
		"missing folder": {Name: "x", Database: filepath.Join(dir, "no", "a.db")}, "read-only missing": {Name: "x", Database: filepath.Join(dir, "a.db"), ReadOnly: true},
	} {
		if _, err := (drv{}).Open(ctx, c, nil); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

const seed = `
CREATE TABLE authors (id INTEGER PRIMARY KEY, name VARCHAR NOT NULL, email VARCHAR UNIQUE, born DATE, bio VARCHAR DEFAULT 'none');
CREATE TABLE books (id INTEGER PRIMARY KEY, author_id INTEGER NOT NULL REFERENCES authors(id), title VARCHAR NOT NULL, price DECIMAL(10,2) DEFAULT 9.99,
  cover BLOB, published TIMESTAMP, big HUGEINT, tags VARCHAR[], meta STRUCT(k VARCHAR, n INTEGER), ok BOOLEAN, seen TIMESTAMPTZ);
CREATE INDEX books_author ON books (author_id, title);
CREATE VIEW cheap_books AS SELECT id, title FROM books WHERE price < 10;
CREATE SEQUENCE book_seq;
CREATE SCHEMA other;
CREATE TABLE other.things (a INTEGER, b VARCHAR);
CREATE TABLE "odd ""name" ("a b" VARCHAR, "select" INTEGER);
CREATE TABLE nokey (a VARCHAR, b INTEGER);
INSERT INTO authors (id, name, email, born) VALUES (1, 'Ann', 'ann@x.io', '1970-01-02'), (2, 'Bob', NULL, NULL), (3, '100% _real_', 'p@x.io', '2000-12-31'), (4, 'Del', NULL, NULL);
INSERT INTO books VALUES
  (1, 1, 'Alpha', 5, '\x00\xFF'::BLOB, '2020-01-02 03:04:05', 170141183460469231731687303715884105727, ['a','b'], {'k': 'v', 'n': 1}, true, '2020-01-01 00:00:00+00'),
  (2, 1, 'Beta', 20.5, NULL, NULL, NULL, NULL, NULL, NULL, NULL), (3, 2, 'Gamma''s', 9.5, NULL, '2021-06-01 00:00:00', 1, [], NULL, false, NULL);
INSERT INTO nokey VALUES ('dup', 1), ('dup', 1), (NULL, 2);
INSERT INTO "odd ""name" VALUES ('é ü 漢字', 1);
`

func open(t *testing.T, readOnly bool) db.Session {
	t.Helper()
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	c := config.Connection{Name: "t", Driver: config.DuckDB, Database: filepath.Join(t.TempDir(), "t est.duckdb")}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	var st []db.Statement
	for _, x := range db.Split("duckdb", seed) {
		st = append(st, db.Statement{Text: x.Text})
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if readOnly {
		c.ReadOnly = true
		if s, err = (drv{}).Open(ctx, c, nil); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestCatalog(t *testing.T) {
	s := open(t, false)
	if !strings.HasPrefix(s.ServerInfo(), "DuckDB v") || s.CurrentDatabase() != "t est" || s.CurrentSchema() != "main" {
		t.Errorf("info %q db %q schema %q", s.ServerInfo(), s.CurrentDatabase(), s.CurrentSchema())
	}
	if _, ok := s.(db.Pinner); ok {
		t.Error("a process per call cannot hold a transaction: must not be a Pinner")
	}
	sc, err := s.Schemas(ctx)
	if err != nil || !reflect.DeepEqual(sc, []string{"main", "other"}) {
		t.Errorf("schemas %v %v", sc, err)
	}
	for schema, view := range map[string]string{"pg_catalog": "pg_class", "information_schema": "tables"} { // DuckDB keeps them in another database
		own, err := db.SystemSchemas(ctx, s)
		if err != nil || !slices.Contains(own, schema) {
			t.Errorf("system schemas %v %v", own, err)
		}
		ref := db.ObjRef{Schema: schema, Name: view, Kind: db.KindView}
		objs, err := s.Objects(ctx, schema)
		if err != nil || !slices.ContainsFunc(objs, func(o db.Object) bool { return o.ObjRef == ref }) {
			t.Errorf("%s lists %v %v", schema, objs, err)
		}
		if cols, err := s.Columns(ctx, ref); err != nil || len(cols) == 0 {
			t.Errorf("columns of %s.%s: %v %v", schema, view, cols, err)
		}
		if _, err := s.DDL(ctx, ref); err != nil {
			t.Error(err)
		}
	}
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]db.Kind{}
	for _, o := range objs {
		kinds[o.Name] = o.Kind
	}
	if len(kinds) != 6 || kinds["cheap_books"] != db.KindView || kinds["book_seq"] != db.KindSequence || kinds[`odd "name`] != db.KindTable {
		t.Errorf("objects %v", kinds)
	}
	if o, _ := s.Objects(ctx, "other"); len(o) != 1 || o[0].Name != "things" || o[0].Schema != "other" {
		t.Errorf("other schema %v", o)
	}
	if o, _ := s.Objects(ctx, "nope"); len(o) != 0 {
		t.Errorf("unknown schema %v", o)
	}
	cols, err := s.Columns(ctx, db.ObjRef{Name: "books"})
	if err != nil || len(cols) != 11 {
		t.Fatalf("%v %v", cols, err)
	}
	if !cols[0].PK || cols[0].Nullable || cols[1].FK == nil || cols[1].FK.RefTable != "authors" || cols[3].Default != "9.99" || cols[7].Type != "VARCHAR[]" {
		t.Errorf("columns %+v", cols)
	}
	if c, _ := s.Columns(ctx, db.ObjRef{Schema: "other", Name: "things"}); len(c) != 2 {
		t.Errorf("schema-qualified columns %v", c)
	}
	ix, _ := s.Indexes(ctx, db.ObjRef{Name: "books"})
	var names []string
	for _, i := range ix {
		names = append(names, i.Name)
		if i.Name == "books_author" && !reflect.DeepEqual(i.Columns, []string{"author_id", "title"}) {
			t.Errorf("index columns %v", i.Columns)
		}
	}
	if len(ix) != 2 || !ix[0].Primary {
		t.Errorf("indexes %v", names)
	}
	if aix, _ := s.Indexes(ctx, db.ObjRef{Name: "authors"}); len(aix) != 2 || !aix[1].Unique {
		t.Errorf("unique constraint shows as an index: %+v", aix)
	}
	if fk, _ := s.ForeignKeys(ctx, db.ObjRef{Name: "books"}); len(fk) != 1 || fk[0].RefColumns[0] != "id" {
		t.Errorf("fks %+v", fk)
	}
	d, err := s.DDL(ctx, db.ObjRef{Name: "books", Kind: db.KindTable})
	if err != nil || !strings.Contains(d, "CREATE TABLE \"main\".books") || !strings.Contains(d, "CREATE INDEX books_author") {
		t.Errorf("ddl %q %v", d, err)
	}
	if _, err := s.DDL(ctx, db.ObjRef{Name: "ghost"}); err == nil {
		t.Error("ddl of a missing table")
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}}, true); err != nil || n.N != 3 {
		t.Errorf("estimate %+v %v", n, err)
	}
}

func TestRowsAndValues(t *testing.T) {
	s := open(t, false)
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Limit: 10})
	if err != nil || len(r.Rows) != 3 || len(r.Columns) != 11 {
		t.Fatalf("%+v %v", r, err)
	}
	if r.Columns[3].Type != "DECIMAL(10,2)" || r.Columns[10].Type != "TIMESTAMP WITH TIME ZONE" {
		t.Errorf("column types %+v", r.Columns)
	}
	row := r.Rows[0]
	if row[0] != int64(1) || row[3] != "5.00" || row[6] != "170141183460469231731687303715884105727" || row[7] != `["a","b"]` || row[8] != `{"k":"v","n":1}` || row[9] != true {
		t.Errorf("row %#v", row)
	}
	if row[10] != "2020-01-01 00:00:00+00" {
		t.Errorf("timestamptz prints in UTC whatever the local zone: %v", row[10])
	}
	if r.Rows[1][4] != nil || r.Rows[2][7] != "[]" {
		t.Errorf("NULL blob / empty list: %v %v", r.Rows[1][4], r.Rows[2][7])
	}
	empty, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: "id", Op: "=", Value: "99", Enabled: true}}}})
	if err != nil || len(empty.Rows) != 0 || len(empty.Columns) != 11 {
		t.Errorf("an empty result keeps its columns: %+v %v", empty, err)
	}
	f := func(col, op, val string) int {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: val, Enabled: true}}}})
		if err != nil {
			t.Fatalf("%s %s %s: %v", col, op, val, err)
		}
		return len(r.Rows)
	}
	for _, c := range []struct {
		col, op, val string
		want         int
	}{
		{"name", "=", "Ann", 1}, {"email", "IS NULL", "", 2}, {"id", "IN", "1, 3", 2}, {"id", "BETWEEN", "2 and 3", 2},
		{"name", "Contains", "%", 1}, {"name", "Contains", "_real_", 1}, {"name", "Contains", "ANN", 1}, {"name", "ILIKE", "a%", 1},
		{"name", "Has prefix", "100%", 1}, {"id", "Contains", "1", 1}, {db.AnyColumn, "Contains", "x.io", 2},
		{"name", "=", "x' OR '1'='1", 0}, {"name", "=", `back\slash`, 0}, {db.RawColumn, "", "id > 1 AND email IS NOT NULL", 1},
	} {
		if got := f(c.col, c.op, c.val); got != c.want {
			t.Errorf("filter %q %s %q: %d rows, want %d", c.col, c.op, c.val, got, c.want)
		}
	}
	odd, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: `odd "name`}, Sort: []db.Sort{{Column: "a b", Desc: true}}})
	if err != nil || odd.Rows[0][0] != "é ü 漢字" {
		t.Errorf("quoted names and unicode: %v %v", odd, err)
	}
	p, _ := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Limit: 2, Offset: 3})
	if len(p.Rows) != 1 || p.Rows[0][0] != int64(4) {
		t.Errorf("second page ordered by the key: %v", p.Rows)
	}
}

func TestExec(t *testing.T) {
	s := open(t, false)
	r, err := s.Exec(ctx, "SELECT id, title FROM books ORDER BY id", 2)
	if err != nil || len(r.Rows) != 2 || !r.Truncated || r.Columns[1].Type != "VARCHAR" {
		t.Fatalf("%+v %v", r, err)
	}
	if r, _ := s.Exec(ctx, "SELECT id FROM books -- trailing comment", 3); len(r.Rows) != 3 || r.Truncated {
		t.Errorf("exactly limit rows, statement ending in a comment: %+v", r)
	}
	r, err = s.Exec(ctx, "SELECT 1 AS a, 2 AS a, 'nan'::DOUBLE AS n, NULL AS z", 0)
	if err != nil || len(r.Columns) != 4 || r.Rows[0][1] != int64(2) || r.Rows[0][2] != "NaN" || r.Rows[0][3] != nil {
		t.Errorf("duplicate names and NaN: %+v %v", r, err)
	}
	r, err = s.Exec(ctx, "UPDATE books SET price = 1 WHERE id = 1", 0)
	if err != nil || r.HasRows || r.Message == "" {
		t.Errorf("update %+v %v", r, err)
	}
	r, err = s.Exec(ctx, "WITH c AS (SELECT 77 a) DELETE FROM nokey WHERE b = (SELECT a FROM c)", 0)
	if err != nil || r.HasRows || r.Message != "OK" {
		t.Errorf("WITH ... DELETE %+v %v", r, err)
	}
	r, err = s.Exec(ctx, "DELETE FROM nokey WHERE b = 2 RETURNING a, b", 0)
	if err != nil || !r.HasRows || len(r.Rows) != 1 || r.Rows[0][1] != int64(2) {
		t.Errorf("RETURNING %+v %v", r, err)
	}
	_, err = s.Exec(ctx, "SELECT nope FROM books", 0)
	if err == nil || !strings.Contains(err.Error(), "nope") || strings.Contains(err.Error(), "DESCRIBE") {
		t.Errorf("the error names the statement, not the DESCRIBE that follows it: %v", err)
	}
	if _, err := s.Exec(ctx, "INSERT INTO books (id, author_id, title) VALUES (9, 999, 'orphan')", 0); err == nil {
		t.Error("foreign key not enforced")
	}
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.Exec(cctx, "SELECT count(*) FROM range(100000000000) a, range(1000) b", 0); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("a long statement was not cancelled: %v after %s", err, time.Since(start))
	}
	if r, err := s.Exec(ctx, "SELECT count(*) FROM books", 0); err != nil || r.Rows[0][0] != int64(3) {
		t.Errorf("the file is usable after a cancelled statement: %v %v", r, err)
	}
	q := db.ExplainStatement(s.Caps().ExplainMode(), "SELECT * FROM books WHERE id = 1")
	plan, err := s.Exec(ctx, q, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tree, err := db.ExplainTree(s.Caps().ExplainMode(), plan); err != nil || len(tree) == 0 || !strings.Contains(tree[len(tree)-1].Label, "books") {
		t.Errorf("plan %+v %v", tree, err)
	}
}

// DuckDB 2 warns about an OFFSET on rows without a fixed order, on stdout: the warning must not end up in the result.
func TestUnorderedRowsStayRows(t *testing.T) {
	s := open(t, false)
	for _, q := range []string{"SELECT id % 2 AS g, count(*) AS n FROM books GROUP BY 1", "SELECT a.id, b.id FROM books a JOIN books b USING (id)",
		"SELECT DISTINCT id, title FROM books", "SELECT id, title FROM books UNION SELECT id, name FROM authors", "SELECT id, count(*) AS n FROM books GROUP BY 1 LIMIT 5 OFFSET 1"} {
		if r, err := s.Exec(ctx, q, 100); err != nil || len(r.Columns) != 2 || len(r.Rows) < 2 || r.Columns[0].Type == "" {
			t.Errorf("%s: %+v %v", q, r, err)
		}
	}
	if _, err := s.Exec(ctx, "CREATE VIEW per_author AS SELECT author_id, count(*) AS n FROM books GROUP BY 1", 0); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "per_author"}, Limit: 1, Offset: 1}); err != nil || len(r.Columns) != 2 || len(r.Rows) != 1 {
		t.Errorf("second page of a view: %+v %v", r, err)
	}
}

func TestPlanApply(t *testing.T) {
	s := open(t, false)
	ref := db.ObjRef{Name: "authors"}
	odd := "a\\b 'c' \"d\"\n漢 %_ ; $1 -- x"
	st, err := s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: "10"}, {Col: "name", Val: odd}, {Col: "email", Val: db.Null}, {Col: "bio", Val: db.Default}, {Col: "born", Val: db.Expr("DATE '2001-02-03'")}}},
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(3)}}, Set: []db.KeyVal{{Col: "email", Val: db.Empty}}}, // DuckDB refuses to update a row a foreign key points at
		{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(4)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Exec(ctx, "SELECT name, email, bio, born FROM authors ORDER BY id", 0)
	if len(r.Rows) != 4 || r.Rows[3][0] != odd || r.Rows[3][1] != nil || r.Rows[3][2] != "none" || r.Rows[3][3] != "2001-02-03" || r.Rows[2][1] != "" {
		t.Errorf("after apply %#v", r.Rows)
	}
	bad, _ := s.Plan([]db.Change{
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(3)}}, Set: []db.KeyVal{{Col: "name", Val: "changed"}}},
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(10)}}, Set: []db.KeyVal{{Col: "name", Val: "also"}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: int64(11)}, {Col: "name", Val: db.Null}}},
	})
	err = s.Apply(ctx, bad)
	if err == nil || !strings.Contains(err.Error(), "statement 3") {
		t.Fatalf("the error names the statement that failed: %v", err)
	}
	if r, _ := s.Exec(ctx, "SELECT name FROM authors WHERE id = 3", 0); r.Rows[0][0] != "100% _real_" {
		t.Error("the batch was not rolled back")
	}
	blob, _ := s.Plan([]db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Name: "books"}, Key: []db.KeyVal{{Col: "id", Val: int64(2)}}, Set: []db.KeyVal{{Col: "cover", Val: []byte{1, 2, 255}}}}})
	if err := s.Apply(ctx, blob); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Exec(ctx, "SELECT octet_length(cover) FROM books WHERE id = 2", 0); r.Rows[0][0] != int64(3) {
		t.Errorf("blob write: %v", r.Rows)
	}
}

func TestPlanTableAndAdmin(t *testing.T) {
	s := open(t, false)
	def := &db.TableDef{Name: "things", Columns: []db.Column{{Name: "id", Type: "INTEGER", PK: true}, {Name: "label", Type: "VARCHAR", Default: "'x'", HasDef: true}, {Name: "n", Type: "INTEGER", Nullable: true}}} // no index: DuckDB refuses to alter a table that an index depends on
	st, err := s.PlanTable(nil, def)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(st[0].Text, `CREATE TABLE "main"."things"`) {
		t.Errorf("create in the current schema: %s", st[0].Text)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	cur, _ := s.Columns(ctx, db.ObjRef{Name: "things"})
	old := &db.TableDef{Name: "things", Columns: cur}
	old.Indexes, _ = s.Indexes(ctx, db.ObjRef{Name: "things"})
	next := &db.TableDef{Name: "things", Indexes: old.Indexes, Columns: []db.Column{
		{Name: "id", OrigName: "id", Type: "INTEGER", PK: true},
		{Name: "label", OrigName: "label", Type: "VARCHAR", Default: "'y'", HasDef: true},
		{Name: "amount", OrigName: "n", Type: "BIGINT"},
		{Name: "note", Type: "VARCHAR", Nullable: true},
	}}
	st, err = s.PlanTable(old, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		var all []string
		for _, x := range st {
			all = append(all, x.Text)
		}
		t.Fatalf("alter: %v\n%s", err, strings.Join(all, "\n"))
	}
	got, _ := s.Columns(ctx, db.ObjRef{Name: "things"})
	if len(got) != 4 || got[2].Name != "amount" || got[2].Type != "BIGINT" || got[2].Nullable || got[1].Default != "'y'" {
		t.Errorf("altered %+v", got)
	}
	if _, err := s.PlanTable(old, &db.TableDef{Name: "things", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "INTEGER"}}}); err == nil {
		t.Error("dropping the primary key was planned")
	}
	for _, c := range []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
	}{
		{db.OpClone, db.ObjRef{Name: "nokey", Kind: db.KindTable}, map[string]string{"new_name": "copy", "with_data": "true"}},
		{db.OpTruncate, db.ObjRef{Name: "copy", Kind: db.KindTable}, nil},
		{db.OpRenameObject, db.ObjRef{Name: "copy", Kind: db.KindTable}, map[string]string{"new_name": "copy2"}},
		{db.OpDropObject, db.ObjRef{Name: "copy2", Kind: db.KindTable}, nil},
		{db.OpDropObject, db.ObjRef{Name: "cheap_books", Kind: db.KindView}, nil},
		{db.OpDropObject, db.ObjRef{Name: "book_seq", Kind: db.KindSequence}, nil},
		{db.OpCreateSchema, db.ObjRef{Name: "fresh"}, nil},
		{db.OpDropSchema, db.ObjRef{Schema: "other"}, map[string]string{"cascade": "true"}},
	} {
		st, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil {
			t.Fatalf("%s: %v", c.op, err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%s (%s): %v", c.op, st[0].Text, err)
		}
	}
	sc, _ := s.Schemas(ctx)
	if !reflect.DeepEqual(sc, []string{"fresh", "main"}) {
		t.Errorf("schemas after admin: %v", sc)
	}
	if _, err := s.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: "d"}, nil); err == nil || !s.Caps().NoDatabases {
		t.Errorf("create database: %v, offered: %v", err, !s.Caps().NoDatabases)
	}
}

func TestReadOnly(t *testing.T) {
	s := open(t, true)
	if r, err := s.Exec(ctx, "SELECT count(*) FROM books", 0); err != nil || r.Rows[0][0] != int64(3) {
		t.Fatalf("%v %v", r, err)
	}
	if _, err := s.Exec(ctx, "DELETE FROM books", 0); err == nil {
		t.Error("read_only ran a delete")
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM nokey", ReadOnly: true}}); err == nil {
		t.Error("the file is not opened read-only: a statement mislabelled as a read wrote")
	}
}

func TestConcurrent(t *testing.T) {
	s := open(t, false)
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		go func(i int) {
			if i%3 == 0 {
				_, err := s.Exec(ctx, "INSERT INTO nokey VALUES ('c', 1)", 0)
				errs <- err
				return
			}
			_, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Limit: 5})
			errs <- err
		}(i)
	}
	for i := 0; i < 12; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err) // "Conflicting lock" if two processes had the file open at once
		}
	}
}

func TestBootstrapAndEnv(t *testing.T) {
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	os.Setenv("AI_AGENT", "1") // the tool switches to another output format for agents unless told not to
	defer os.Unsetenv("AI_AGENT")
	p := filepath.Join(t.TempDir(), "b.duckdb")
	s, err := (drv{}).Open(ctx, config.Connection{Name: "b", Database: p, Bootstrap: []string{"CREATE TABLE IF NOT EXISTS boot (a INTEGER)"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := s.Objects(ctx, ""); len(o) != 1 || o[0].Name != "boot" {
		t.Errorf("bootstrap did not run: %v", o)
	}
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "b", Database: p, Bootstrap: []string{"NOT SQL"}}, nil); err == nil {
		t.Error("a failing bootstrap went unnoticed")
	}
}
