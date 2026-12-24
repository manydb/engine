package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

const seed = `
CREATE TABLE authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, email TEXT UNIQUE, born DATE, bio TEXT DEFAULT 'none');
CREATE TABLE books (
  id INTEGER PRIMARY KEY, author_id INTEGER NOT NULL REFERENCES authors(id) ON DELETE CASCADE ON UPDATE NO ACTION,
  title TEXT NOT NULL, price NUMERIC DEFAULT 9.99, cover BLOB, published DATETIME, pages INTEGER,
  slug TEXT GENERATED ALWAYS AS (lower(title)) VIRTUAL);
CREATE INDEX books_author ON books (author_id);
CREATE UNIQUE INDEX books_title_cheap ON books (title) WHERE price < 10;
CREATE VIEW cheap_books AS SELECT id, title FROM books WHERE price < 10;
CREATE TRIGGER books_touch AFTER UPDATE OF title ON books BEGIN UPDATE books SET pages = pages WHERE id = NEW.id; END;
CREATE TABLE "odd ""name" ("a b" TEXT, "select" INTEGER);
CREATE TABLE nokey (a TEXT, b INTEGER);
CREATE TABLE pair (x INTEGER, y INTEGER, v TEXT, PRIMARY KEY (y, x));
INSERT INTO authors (name, email, born) VALUES ('Ann', 'ann@x.io', '1970-01-02'), ('Bob', NULL, NULL), ('100% _real_', 'p@x.io', '2000-12-31');
INSERT INTO books (id, author_id, title, price, cover, published, pages) VALUES
  (1, 1, 'Alpha', 5, x'00ff10', '2020-01-02 03:04:05', 100), (2, 1, 'Beta', 20.5, NULL, NULL, NULL), (3, 2, 'Gamma''s', 9.5, NULL, '2021-06-01 00:00:00', 9223372036854775807);
INSERT INTO nokey VALUES ('dup', 1), ('dup', 1), (NULL, 2);
INSERT INTO pair VALUES (1, 1, 'a'), (2, 1, 'b'), (1, 2, 'c');
INSERT INTO "odd ""name" VALUES ('é ü 漢字', 1);
`

func open(t *testing.T, mutate func(*config.Connection)) (db.Session, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t est.db")
	c := config.Connection{Name: "t", Driver: config.SQLite, Database: path}
	s, err := drv{}.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range db.Split("sqlite", seed) {
		if _, err := s.Exec(context.Background(), st.Text, 0); err != nil {
			t.Fatalf("seed %q: %v", st.Text, err)
		}
	}
	if mutate != nil {
		s.Close()
		mutate(&c)
		if s, err = (drv{}).Open(context.Background(), c, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

var ctx = context.Background()

func TestOpenErrors(t *testing.T) {
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Driver: config.SQLite}, nil); err == nil || !strings.Contains(err.Error(), "path") {
		t.Errorf("empty path: %v", err)
	}
	dir := t.TempDir()
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: dir}, nil); err == nil || !strings.Contains(err.Error(), "folder") {
		t.Errorf("a folder: %v", err)
	}
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: filepath.Join(dir, "nope", "a.db")}, nil); err == nil {
		t.Error("missing folder accepted")
	}
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: filepath.Join(dir, "missing.db"), ReadOnly: true}, nil); err == nil {
		t.Error("read_only created a missing file")
	}
	junk := filepath.Join(dir, "junk.db")
	os.WriteFile(junk, []byte(strings.Repeat("this is not a database ", 100)), 0o600)
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: junk}, nil); err == nil {
		t.Error("a text file opened as a database")
	}
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: filepath.Join(dir, "b.db"), Bootstrap: []string{"NOT SQL"}}, nil); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Errorf("bad bootstrap: %v", err)
	}
	s, err := (drv{}).Open(ctx, config.Connection{Name: "x", Database: ":memory:"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Exec(ctx, "CREATE TABLE m (a)", 0); err != nil {
		t.Fatal(err)
	}
	if o, err := s.Objects(ctx, ""); err != nil || len(o) != 1 { // one shared in-memory database, not one per pooled connection
		t.Errorf("memory objects: %v %v", o, err)
	}
	if !strings.HasPrefix(s.ServerInfo(), "SQLite 3.") || s.CurrentDatabase() != "main" {
		t.Errorf("info %q db %q", s.ServerInfo(), s.CurrentDatabase())
	}
}

func TestHomePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	p, err := Path(config.Connection{Database: "~/a/b.db"})
	if err != nil || p != filepath.Join(home, "a", "b.db") {
		t.Errorf("%q %v", p, err)
	}
	if p, _ := Path(config.Connection{Database: " rel.db "}); p != "rel.db" {
		t.Errorf("relative: %q", p)
	}
}

func TestCatalog(t *testing.T) {
	s, _ := open(t, nil)
	if c := s.Caps(); c.Schemas || !c.Transactions || c.Dialect != "sqlite" || len(db.DataTypesOf(s)) == 0 {
		t.Errorf("caps %+v", c)
	}
	dbs, _ := s.Databases(ctx)
	if len(dbs) != 1 || dbs[0] != "t est.db" {
		t.Errorf("databases %v", dbs)
	}
	if err := s.UseDatabase(ctx, "other"); err == nil {
		t.Error("switched database")
	}
	if err := s.UseDatabase(ctx, "t est.db"); err != nil {
		t.Errorf("using the current database: %v", err)
	}
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]db.Kind{}
	for _, o := range objs {
		got[o.Name] = o.Kind
	}
	if len(got) != 6 || got["authors"] != db.KindTable || got["cheap_books"] != db.KindView || got[`odd "name`] != db.KindTable {
		t.Errorf("objects %v", got)
	}
	if _, ok := got["sqlite_sequence"]; ok {
		t.Error("internal table listed")
	}

	cols, err := s.Columns(ctx, db.ObjRef{Name: "books"})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]db.Column{}
	for _, c := range cols {
		by[c.Name] = c
	}
	if len(cols) != 8 || !by["id"].PK || by["id"].Nullable || by["author_id"].Nullable || !by["cover"].Nullable {
		t.Errorf("columns %+v", cols)
	}
	if d := by["price"]; !d.HasDef || d.Default != "9.99" {
		t.Errorf("default %+v", d)
	}
	if fk := by["author_id"].FK; fk == nil || fk.RefTable != "authors" || fk.OnDelete != "CASCADE" || fk.RefColumns[0] != "id" {
		t.Errorf("fk %+v", fk)
	}
	if !strings.HasPrefix(by["slug"].Extra, "GENERATED") {
		t.Errorf("generated column %+v", by["slug"])
	}
	acols, _ := s.Columns(ctx, db.ObjRef{Name: "authors"})
	if acols[0].Extra != "AUTOINCREMENT" || acols[4].Default != "'none'" {
		t.Errorf("authors %+v", acols)
	}
	if c, err := s.Columns(ctx, db.ObjRef{Name: "missing"}); err != nil || len(c) != 0 {
		t.Errorf("columns of a missing table: %v %v", c, err)
	}
	pc, _ := s.Columns(ctx, db.ObjRef{Name: "pair"})
	if !pc[0].PK || !pc[1].PK || pc[2].PK {
		t.Errorf("composite key %+v", pc)
	}

	ix, err := s.Indexes(ctx, db.ObjRef{Name: "books"})
	if err != nil {
		t.Fatal(err)
	}
	ixs := map[string]db.Index{}
	for _, i := range ix {
		ixs[i.Name] = i
	}
	if a := ixs["books_author"]; a.Unique || len(a.Columns) != 1 || a.Columns[0] != "author_id" {
		t.Errorf("index %+v", a)
	}
	if c := ixs["books_title_cheap"]; !c.Unique || c.Condition != "price < 10" {
		t.Errorf("partial index %+v", c)
	}
	pix, _ := s.Indexes(ctx, db.ObjRef{Name: "pair"})
	if len(pix) != 1 || !pix[0].Primary || strings.Join(pix[0].Columns, ",") != "y,x" {
		t.Errorf("primary index keeps the key order: %+v", pix)
	}

	tr, err := s.Triggers(ctx, db.ObjRef{Name: "books"})
	if err != nil || len(tr) != 1 || tr[0].Timing != "AFTER" || tr[0].Event != "UPDATE OF TITLE" {
		t.Errorf("triggers %+v %v", tr, err)
	}
	fks, _ := s.ForeignKeys(ctx, db.ObjRef{Name: "books"})
	if len(fks) != 1 || fks[0].Name == "" {
		t.Errorf("fks %+v", fks)
	}
	if fk, _ := s.ForeignKeys(ctx, db.ObjRef{Name: "authors"}); len(fk) != 0 {
		t.Errorf("authors has no fks: %+v", fk)
	}

	d, err := s.DDL(ctx, db.ObjRef{Name: "books", Kind: db.KindTable})
	if err != nil || !strings.Contains(d, "CREATE TABLE books") || !strings.Contains(d, "CREATE INDEX books_author") || !strings.Contains(d, "CREATE TRIGGER books_touch") {
		t.Errorf("ddl %q %v", d, err)
	}
	if v, _ := s.DDL(ctx, db.ObjRef{Name: "cheap_books", Kind: db.KindView}); !strings.HasPrefix(v, "CREATE VIEW cheap_books") {
		t.Errorf("view ddl %q", v)
	}
	if _, err := s.DDL(ctx, db.ObjRef{Name: "missing"}); err == nil {
		t.Error("ddl of a missing table")
	}
	for kind, want := range map[db.ScriptKind]string{db.ScriptDrop: `DROP TABLE "books";`, db.ScriptTruncate: `DELETE FROM "books";`, db.ScriptSelectTop: `SELECT * FROM "books" LIMIT 100;`} {
		if got, err := s.Script(ctx, kind, db.ObjRef{Name: "books", Kind: db.KindTable}); err != nil || got != want {
			t.Errorf("script %s: %q %v", kind, got, err)
		}
	}
}

func rows(t *testing.T, s db.Session, q db.RowQuery) [][]any {
	t.Helper()
	r, err := s.Rows(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	return r.Rows
}

func TestRowsFiltersPaging(t *testing.T) {
	s, _ := open(t, nil)
	all := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Limit: 50})
	if len(all) != 3 || all[0][0] != int64(1) || all[2][6] != int64(9223372036854775807) {
		t.Fatalf("rows %v", all)
	}
	if b, ok := all[0][4].([]byte); !ok || len(b) != 3 || b[1] != 0xff {
		t.Errorf("blob %T %v", all[0][4], all[0][4])
	}
	if _, ok := all[0][5].(time.Time); !ok {
		t.Errorf("datetime is %T", all[0][5])
	}
	if all[1][4] != nil || all[1][5] != nil {
		t.Errorf("NULLs %v", all[1])
	}
	if a := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}}); a[0][3] != "1970-01-02" {
		t.Errorf("DATE stays text: %T %v", a[0][3], a[0][3])
	}
	// paging is stable: ordered by the key when no sort is given
	p1 := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "pair"}, Limit: 2})
	p2 := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "pair"}, Limit: 2, Offset: 2})
	if len(p1) != 2 || len(p2) != 1 || p1[0][2] != "a" || p1[1][2] != "c" || p2[0][2] != "b" {
		t.Errorf("pages %v %v", p1, p2)
	}
	if far := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "pair"}, Limit: 2, Offset: 99}); len(far) != 0 {
		t.Errorf("past the end: %v", far)
	}
	desc := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Sort: []db.Sort{{Column: "price", Desc: true}}, Columns: []string{"title"}})
	if len(desc[0]) != 1 || desc[0][0] != "Beta" {
		t.Errorf("sort+columns %v", desc)
	}
	f := func(col, op, val string) int {
		t.Helper()
		return len(rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: val, Enabled: true}}}}))
	}
	for _, c := range []struct {
		col, op, val string
		want         int
	}{
		{"name", "=", "Ann", 1}, {"name", "<>", "Ann", 2}, {"email", "IS NULL", "", 1}, {"email", "IS NOT NULL", "", 2},
		{"id", "IN", "1, 3", 2}, {"id", "NOT IN", "1,3", 1}, {"id", "BETWEEN", "2 and 3", 2}, {"name", "LIKE", "A%", 1},
		{"name", "Contains", "%", 1},      // a literal percent sign, not "anything"
		{"name", "Contains", "_real_", 1}, // literal underscores
		{"name", "Contains", "_", 1},
		{"name", "Has prefix", "100%", 1}, {"name", "Has suffix", "nn", 1}, {"name", "Not contains", "o", 2},
		{db.AnyColumn, "Contains", "x.io", 2}, {db.AnyColumn, "=", "Bob", 1}, {db.AnyColumn, "Contains", "zzz", 0},
		{db.AnyColumn, "Not contains", "x.io", 1}, {db.AnyColumn, "<>", "Bob", 2}, // no column contains it, NULLs included
		{db.RawColumn, "", "id > 1 AND email IS NOT NULL", 1}, {"name", "=", "x' OR '1'='1", 0},
	} {
		if got := f(c.col, c.op, c.val); got != c.want {
			t.Errorf("filter %q %s %q: %d rows, want %d", c.col, c.op, c.val, got, c.want)
		}
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: "id", Op: "BETWEEN", Value: "1", Enabled: true}}}}); err == nil {
		t.Error("BETWEEN with one value")
	}
	or := db.FilterSet{Or: true, Filters: []db.Filter{{Column: "name", Op: "=", Value: "Ann", Enabled: true}, {Column: "name", Op: "=", Value: "Bob", Enabled: true}, {Column: "name", Op: "=", Value: "off", Enabled: false}}}
	if n := len(rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Filters: or})); n != 2 {
		t.Errorf("OR filters: %d", n)
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "missing"}}); err == nil {
		t.Error("rows of a missing table")
	}
	odd := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: `odd "name`}, Sort: []db.Sort{{Column: "a b"}}})
	if len(odd) != 1 || odd[0][0] != "é ü 漢字" {
		t.Errorf("quoted names and unicode: %v", odd)
	}

	n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}}, true)
	if err != nil || n.N != 3 || !n.Exact {
		t.Errorf("count %+v %v", n, err)
	}
	n, _ = s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "Contains", Value: "x.io", Enabled: true}}}}, false)
	if n.N != 2 {
		t.Errorf("filtered count %+v", n)
	}
	if _, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "missing"}}, false); err == nil {
		t.Error("count of a missing table")
	}
}

func TestExec(t *testing.T) {
	s, _ := open(t, nil)
	r, err := s.Exec(ctx, "SELECT id, title, NULL AS n, 1.5 AS f, x'ab' AS b FROM books ORDER BY id", 2)
	if err != nil || !r.HasRows || len(r.Rows) != 2 || !r.Truncated || len(r.Columns) != 5 || r.Columns[2].Name != "n" {
		t.Fatalf("%+v %v", r, err)
	}
	if r.Rows[0][2] != nil || r.Rows[0][3] != 1.5 {
		t.Errorf("values %v", r.Rows[0])
	}
	r, _ = s.Exec(ctx, "SELECT id FROM books", 3)
	if r.Truncated {
		t.Error("exactly limit rows is not truncated")
	}
	r, _ = s.Exec(ctx, "SELECT id FROM books WHERE 1 = 0", 10)
	if !r.HasRows || len(r.Rows) != 0 || len(r.Columns) != 1 {
		t.Errorf("empty set keeps its columns: %+v", r)
	}
	r, err = s.Exec(ctx, "UPDATE books SET pages = 1 WHERE id IN (1, 2)", 0)
	if err != nil || r.HasRows || r.Affected != 2 || r.Message != "2 rows affected" {
		t.Errorf("update %+v %v", r, err)
	}
	r, _ = s.Exec(ctx, "DELETE FROM books WHERE id = 999", 0)
	if r.Affected != 0 || r.Message != "0 rows affected" {
		t.Errorf("no-op delete %+v", r)
	}
	r, err = s.Exec(ctx, "INSERT INTO nokey VALUES ('r', 9) RETURNING a, b", 0)
	if err != nil || !r.HasRows || len(r.Rows) != 1 || r.Rows[0][0] != "r" {
		t.Errorf("RETURNING %+v %v", r, err)
	}
	r, err = s.Exec(ctx, "/* note */ -- more\n  PRAGMA table_info(books)", 0)
	if err != nil || len(r.Rows) != 7 {
		t.Errorf("pragma after comments %+v %v", r, err)
	}
	if _, err := s.Exec(ctx, "SELEC 1", 0); err == nil {
		t.Error("syntax error accepted")
	}
	if _, err := s.Exec(ctx, "INSERT INTO books (id, author_id, title) VALUES (50, 999, 'orphan')", 0); err == nil {
		t.Error("foreign keys are not enforced")
	}
	if _, err := s.Exec(ctx, "INSERT INTO authors (name, email) VALUES ('dup', 'ann@x.io')", 0); err == nil {
		t.Error("unique constraint ignored")
	}
	// a cancelled context stops the statement
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(cctx, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c", 0); err == nil {
		t.Error("endless query was not cancelled")
	}
	// columns are re-read after DDL run from the editor
	if _, err := s.Columns(ctx, db.ObjRef{Name: "nokey"}); err != nil {
		t.Fatal(err)
	}
	s.Exec(ctx, "ALTER TABLE nokey ADD COLUMN c TEXT", 0)
	if n := len(rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "nokey"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "=", Value: "dup", Enabled: true}}}})); n != 2 {
		t.Errorf("any-column filter after ALTER: %d", n)
	}
}

// SQLite keeps the last row count after a statement that has none, so DROP TABLE used to say "3 rows affected".
func TestStatementsWithoutARowCount(t *testing.T) {
	s, _ := open(t, nil)
	for _, st := range []struct {
		sql  string
		want int64
	}{{"UPDATE authors SET bio = 'x'", 3}, {"CREATE TABLE fresh (a)", 0}, {"-- note\nDELETE FROM nokey WHERE a = 'dup'", 2}, {"DROP TABLE fresh", 0}, {"ANALYZE", 0}} {
		r, err := s.Exec(ctx, st.sql, 0)
		if err != nil || r.Affected != st.want {
			t.Errorf("%s: %d rows affected, want %d (%v)", st.sql, r.Affected, st.want, err)
		}
	}
}

func TestPlanApply(t *testing.T) {
	s, _ := open(t, nil)
	ref := db.ObjRef{Name: "authors"}
	st, err := s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "name", Val: "O'Hara"}, {Col: "email", Val: db.Null}, {Col: "bio", Val: db.Default}, {Col: "born", Val: db.Expr("date('2001-02-03')")}}},
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(2)}}, Set: []db.KeyVal{{Col: "email", Val: db.Empty}, {Col: "name", Val: "Bobby"}}},
		{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(3)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st[0].Text, "bio") || !strings.Contains(st[0].Text, "date('2001-02-03')") || st[0].Display != `INSERT INTO "authors" ("name", "email", "born") VALUES ('O''Hara', NULL, date('2001-02-03'))` {
		t.Errorf("insert %q / %q", st[0].Text, st[0].Display)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	got := rows(t, s, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "id"}}})
	if len(got) != 3 || got[1][1] != "Bobby" || got[1][2] != "" || got[2][1] != "O'Hara" || got[2][2] != nil || got[2][4] != "none" || got[2][3] != "2001-02-03" {
		t.Errorf("after apply %v", got)
	}

	// a failing batch leaves nothing behind
	bad, _ := s.Plan([]db.Change{
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "name", Val: "changed"}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "name", Val: db.Null}}},
	})
	err = s.Apply(ctx, bad)
	if err == nil || !strings.Contains(err.Error(), "statement 2") {
		t.Fatalf("batch error %v", err)
	}
	if rows(t, s, db.RowQuery{ObjRef: ref, Limit: 1})[0][1] != "Ann" {
		t.Error("the batch was not rolled back")
	}

	// rows without a key are matched on every original value, NULLs included
	nk := db.ObjRef{Name: "nokey"}
	st, err = s.Plan([]db.Change{{Kind: db.Update, ObjRef: nk, Key: []db.KeyVal{{Col: "a", Val: db.Null}, {Col: "b", Val: int64(2)}}, Set: []db.KeyVal{{Col: "a", Val: "was null"}}}})
	if err != nil || !strings.Contains(st[0].Text, `"a" IS NULL`) {
		t.Fatalf("%v %v", st, err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: nk, Filters: db.FilterSet{Filters: []db.Filter{{Column: "a", Op: "=", Value: "was null", Enabled: true}}}}, false); n.N != 1 {
		t.Errorf("NULL-keyed update hit %d rows", n.N)
	}
	for _, c := range []db.Change{
		{Kind: db.Update, ObjRef: nk, Set: []db.KeyVal{{Col: "a", Val: "x"}}},
		{Kind: db.Delete, ObjRef: nk},
		{Kind: db.Update, ObjRef: nk, Key: []db.KeyVal{{Col: "b", Val: int64(1)}}},
		{Kind: db.Update, ObjRef: nk, Key: []db.KeyVal{{Col: "b", Val: int64(1)}}, Set: []db.KeyVal{{Col: "a", Val: db.Default}}},
	} {
		if _, err := s.Plan([]db.Change{c}); err == nil {
			t.Errorf("planned %+v", c)
		}
	}
	// an insert with nothing set uses DEFAULT VALUES
	st, _ = s.Plan([]db.Change{{Kind: db.Insert, ObjRef: nk}})
	if st[0].Text != `INSERT INTO "nokey" DEFAULT VALUES` || s.Apply(ctx, st) != nil {
		t.Errorf("default insert %q", st[0].Text)
	}
	if err := s.Apply(ctx, nil); err != nil {
		t.Errorf("empty batch: %v", err)
	}
	// values with quotes, backslashes, newlines and unicode round-trip through parameters
	odd := "a\\b 'c' \"d\"\n漢 %_ ; -- x"
	st, _ = s.Plan([]db.Change{{Kind: db.Insert, ObjRef: nk, Set: []db.KeyVal{{Col: "a", Val: odd}, {Col: "b", Val: "77"}}}})
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Exec(ctx, "SELECT a, typeof(b) FROM nokey WHERE b = 77", 0)
	if len(r.Rows) != 1 || r.Rows[0][0] != odd || r.Rows[0][1] != "integer" {
		t.Errorf("round trip %v", r.Rows)
	}
}

func TestPlanTable(t *testing.T) {
	s, _ := open(t, nil)
	def := &db.TableDef{Name: "things", Columns: []db.Column{
		{Name: "id", Type: "INTEGER", PK: true}, {Name: "label", Type: "TEXT", Default: "'x'", HasDef: true}, {Name: "owner", Type: "INTEGER", Nullable: true}},
		Indexes:     []db.Index{{Name: "things_label", Columns: []string{"label"}, Unique: true}, {Name: "things_part", Columns: []string{"owner"}, Condition: "owner > 0"}},
		ForeignKeys: []db.ForeignKey{{Name: "fk_owner", Columns: []string{"owner"}, RefTable: "authors", RefColumns: []string{"id"}, OnDelete: "SET NULL"}}}
	st, err := s.PlanTable(nil, def)
	if err != nil || len(st) != 3 {
		t.Fatalf("%v %v", st, err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("create: %v\n%s", err, st[0].Text)
	}
	back, _ := s.Columns(ctx, db.ObjRef{Name: "things"})
	if len(back) != 3 || !back[0].PK || back[1].Default != "'x'" || back[2].FK == nil {
		t.Errorf("created %+v", back)
	}
	// rename a column, add one, drop one, rename the table
	old := &db.TableDef{Name: "things", Columns: back}
	old.Indexes, _ = s.Indexes(ctx, db.ObjRef{Name: "things"})
	old.ForeignKeys, _ = s.ForeignKeys(ctx, db.ObjRef{Name: "things"})
	next := *old
	next.Name = "stuff"
	next.Columns = []db.Column{
		{Name: "id", OrigName: "id", Type: "INTEGER", PK: true},
		{Name: "title", OrigName: "label", Type: "TEXT", Default: "'x'", HasDef: true},
		{Name: "owner", OrigName: "owner", Type: "INTEGER", Nullable: true, FK: back[2].FK},
		{Name: "note", Type: "TEXT", Nullable: true},
	}
	next.Indexes = []db.Index{old.Indexes[0], old.Indexes[1], {Name: "stuff_note", Columns: []string{"note"}}}
	for i := range next.Indexes {
		if next.Indexes[i].Name == "things_label" {
			next.Indexes[i].Columns = []string{"title"}
		}
	}
	st, err = s.PlanTable(old, &next)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, x := range st {
		texts = append(texts, x.Text)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{`RENAME COLUMN "label" TO "title"`, `ADD COLUMN "note" TEXT`, `CREATE INDEX "stuff_note"`, `RENAME TO "stuff"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
	if texts[len(texts)-1] != `ALTER TABLE "things" RENAME TO "stuff"` {
		t.Errorf("the rename goes last:\n%s", joined)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("alter: %v\n%s", err, joined)
	}
	if c, _ := s.Columns(ctx, db.ObjRef{Name: "stuff"}); len(c) != 4 || c[1].Name != "title" {
		t.Errorf("altered %+v", c)
	}
	// what SQLite cannot alter is refused with a reason instead of a broken statement
	cur := &db.TableDef{Name: "nokey", Columns: []db.Column{{Name: "a", Type: "TEXT", Nullable: true}, {Name: "b", Type: "INTEGER", Nullable: true}}}
	for name, n := range map[string]*db.TableDef{
		"type":        {Name: "nokey", Columns: []db.Column{{Name: "a", OrigName: "a", Type: "INTEGER", Nullable: true}, {Name: "b", OrigName: "b", Type: "INTEGER", Nullable: true}}},
		"primary key": {Name: "nokey", Columns: []db.Column{{Name: "a", OrigName: "a", Type: "TEXT", Nullable: true, PK: true}, {Name: "b", OrigName: "b", Type: "INTEGER", Nullable: true}}},
		"foreign key": {Name: "nokey", Columns: []db.Column{{Name: "a", OrigName: "a", Type: "TEXT", Nullable: true}, {Name: "b", OrigName: "b", Type: "INTEGER", Nullable: true}}, ForeignKeys: []db.ForeignKey{{Name: "f", Columns: []string{"b"}, RefTable: "authors", RefColumns: []string{"id"}}}},
	} {
		if _, err := s.PlanTable(cur, n); err == nil || !strings.Contains(err.Error(), "SQLite") {
			t.Errorf("%s change: %v", name, err)
		}
	}
	for _, bad := range []*db.TableDef{nil, {Name: "", Columns: cur.Columns}, {Name: "x"}, {Name: "x", Columns: []db.Column{{Name: "a"}}},
		{Name: "x", Columns: []db.Column{{Name: "a", Type: "TEXT"}}, Indexes: []db.Index{{Name: "i"}}}} {
		if _, err := s.PlanTable(nil, bad); err == nil {
			t.Errorf("planned %+v", bad)
		}
	}
	if _, err := s.PlanTable(cur, &db.TableDef{Name: "nokey", Columns: []db.Column{{Name: "z", OrigName: "ghost", Type: "TEXT"}}}); err == nil {
		t.Error("renamed from a column that does not exist")
	}
}

func TestPlanAdmin(t *testing.T) {
	s, _ := open(t, nil)
	run := func(op db.AdminOp, ref db.ObjRef, opts map[string]string) {
		t.Helper()
		st, err := s.PlanAdmin(op, ref, opts)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%s: %v (%s)", op, err, st[0].Text)
		}
	}
	tbl := db.ObjRef{Name: "nokey", Kind: db.KindTable}
	run(db.OpClone, tbl, map[string]string{"new_name": "copy1", "with_data": "true"})
	run(db.OpClone, tbl, map[string]string{"new_name": "copy0"})
	if a, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "copy1"}}, false); a.N != 3 {
		t.Errorf("clone with data: %d", a.N)
	}
	if a, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "copy0"}}, false); a.N != 0 {
		t.Errorf("clone without data: %d", a.N)
	}
	run(db.OpTruncate, db.ObjRef{Name: "copy1", Kind: db.KindTable}, nil)
	if a, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "copy1"}}, false); a.N != 0 {
		t.Errorf("truncate left %d", a.N)
	}
	run(db.OpRenameObject, db.ObjRef{Name: "copy1", Kind: db.KindTable}, map[string]string{"new_name": `re "named`})
	run(db.OpDropObject, db.ObjRef{Name: `re "named`, Kind: db.KindTable}, nil)
	run(db.OpDropObject, db.ObjRef{Name: "cheap_books", Kind: db.KindView}, nil)
	objs, _ := s.Objects(ctx, "")
	for _, o := range objs {
		if o.Name == "cheap_books" || strings.HasPrefix(o.Name, "re ") || o.Name == "copy1" {
			t.Errorf("%s still there", o.Name)
		}
	}
	for name, f := range map[string]func() ([]db.Statement, error){
		"clone without a name": func() ([]db.Statement, error) { return s.PlanAdmin(db.OpClone, tbl, nil) },
		"clone a view": func() ([]db.Statement, error) {
			return s.PlanAdmin(db.OpClone, db.ObjRef{Name: "v", Kind: db.KindView}, map[string]string{"new_name": "x"})
		},
		"rename without a name": func() ([]db.Statement, error) { return s.PlanAdmin(db.OpRenameObject, tbl, nil) },
		"truncate cascade": func() ([]db.Statement, error) {
			return s.PlanAdmin(db.OpTruncate, tbl, map[string]string{"cascade": "true"})
		},
		"create database": func() ([]db.Statement, error) { return s.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: "d"}, nil) },
		"create schema":   func() ([]db.Statement, error) { return s.PlanAdmin(db.OpCreateSchema, db.ObjRef{Name: "d"}, nil) },
		"drop a type": func() ([]db.Statement, error) {
			return s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: "d", Kind: db.KindType}, nil)
		},
		"unknown op": func() ([]db.Statement, error) { return s.PlanAdmin("explode", tbl, nil) },
	} {
		if _, err := f(); err == nil {
			t.Errorf("%s was planned", name)
		}
	}
	if !s.Caps().NoDatabases {
		t.Error("the menus offer to create a database, which is refused")
	}
}

// A clone is the same table under another name, not only its rows.
func TestCloneKeepsKeysDefaultsAndIndexes(t *testing.T) {
	s, _ := open(t, nil)
	for _, st := range []string{"create table [we ird](id integer primary key, a text default 'x(y' check (a <> ''))", "create index wi /* why */ on [we ird] (lower(a))"} {
		if _, err := s.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	for src, dst := range map[string]string{"books": "books copy", "pair": `p"2`, `odd "name`: "odd2", "we ird": "weird2", "authors": "authors2"} {
		ref, cp := db.ObjRef{Name: src, Kind: db.KindTable}, db.ObjRef{Name: dst, Kind: db.KindTable}
		st, err := s.PlanAdmin(db.OpClone, ref, map[string]string{"new_name": dst, "with_data": "true"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		a, _ := s.Columns(ctx, ref)
		b, _ := s.Columns(ctx, cp)
		for i := range a {
			a[i].FK = nil
		}
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s: columns\n%+v\n%+v", src, a, b)
		}
		ia, _ := s.Indexes(ctx, ref)
		ib, _ := s.Indexes(ctx, cp)
		if len(ia) != len(ib) {
			t.Errorf("%s: %d indexes, the copy has %d", src, len(ia), len(ib))
		}
		if x, y := rows(t, s, db.RowQuery{ObjRef: ref}), rows(t, s, db.RowQuery{ObjRef: cp}); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: rows\n%v\n%v", src, x, y)
		}
	}
}

// A copy made to keep rows must keep them when their parents go.
func TestCloneLeavesForeignKeysOut(t *testing.T) {
	s, _ := open(t, nil)
	must := func(sql string) {
		t.Helper()
		if _, err := s.Exec(ctx, sql, 0); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	must("CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER REFERENCES tree(id) ON DELETE CASCADE)")
	must("INSERT INTO tree VALUES (1, NULL), (2, 1)")
	for _, src := range []string{"books", "tree"} {
		st, err := s.PlanAdmin(db.OpClone, db.ObjRef{Name: src, Kind: db.KindTable}, map[string]string{"new_name": src + "_backup", "with_data": "true"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	before := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "books_backup"}})
	must("DELETE FROM authors WHERE id = 1")
	must("DELETE FROM tree WHERE id = 1")
	if now := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "books_backup"}}); len(before) != 3 || !reflect.DeepEqual(now, before) {
		t.Errorf("the copy had %d rows, %d are left after its author was deleted", len(before), len(now))
	}
	if n := len(rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "tree_backup"}})); n != 2 {
		t.Errorf("%d rows of the tree's copy are left, want 2", n)
	}
}

func TestWithoutForeignKeys(t *testing.T) {
	for in, want := range map[string]string{
		"(id integer primary key, a text)": "(id integer primary key, a text)",
		"(a int references p, b)":          "(a int, b)",
		"(a int constraint fk REFERENCES p (id, x) ON DELETE SET NULL on update no action MATCH simple NOT DEFERRABLE INITIALLY DEFERRED NOT NULL default 1, b)": "(a int NOT NULL default 1, b)",
		"(a int NOT NULL REFERENCES \"p,(\"(\"i)d\") on delete cascade CHECK (a > 0), b)":                                                                        "(a int NOT NULL CHECK (a > 0), b)",
		"(a, b, foreign key (a) references p(id), unique (b))":                                                                                                   "(a, b, unique (b))",
		"(a, b, CONSTRAINT [f k] FOREIGN KEY (a, b) REFERENCES `p`(x, y) ON DELETE CASCADE) STRICT":                                                              "(a, b) STRICT",
		"(a, b, unique (a) foreign key (b) references p(id) deferrable, check (b <> 'references p'))":                                                            "(a, b, unique (a), check (b <> 'references p'))",
		"(a int, -- references p\n b text default 'x, foreign key' /* foreign key (a) references p */)":                                                          "(a int, -- references p\n b text default 'x, foreign key' /* foreign key (a) references p */)",
		"(\"references\" int, [foreign] int, a int -- the parent\n references p(id) -- gone\n)":                                                                  "(\"references\" int, [foreign] int, a int -- gone\n)",
		"(a int references p(id), b int references q(id) on delete restrict, primary key (a, b)) without rowid":                                                  "(a int, b int, primary key (a, b)) without rowid",
	} {
		if got := withoutForeignKeys(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestReadOnly(t *testing.T) {
	s, path := open(t, func(c *config.Connection) { c.ReadOnly = true })
	if _, err := s.Exec(ctx, "SELECT count(*) FROM books", 0); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"PRAGMA table_info(books)", "PRAGMA main.table_xinfo('books')", "PRAGMA index_list(books)", "PRAGMA foreign_keys", "PRAGMA integrity_check", "PRAGMA user_version", "PRAGMA journal_mode"} {
		if res, err := s.Exec(ctx, r, 0); err != nil || !res.HasRows {
			t.Errorf("read_only refused %q: %v", r, err)
		}
	}
	for _, w := range []string{"DELETE FROM books", "DROP TABLE books", "PRAGMA journal_mode = DELETE", "PRAGMA user_version = 4", "PRAGMA foreign_keys(0)", "PRAGMA wal_checkpoint", "PRAGMA optimize", "WITH x AS (SELECT 1) DELETE FROM books", "SELECT 1; DELETE FROM books"} {
		if _, err := s.Exec(ctx, w, 0); err == nil {
			t.Errorf("read_only ran %q", w)
		}
	}
	st, _ := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Name: "books"}, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}}})
	if err := s.Apply(ctx, st); err == nil {
		t.Error("read_only applied a delete")
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM books", ReadOnly: true}}); err == nil {
		t.Error("the file itself is not opened read-only: a statement mislabelled as a read wrote")
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}}, false); n.N != 3 {
		t.Errorf("rows changed: %d", n.N)
	}
	_ = path
}

func TestPinnedTransaction(t *testing.T) {
	s, _ := open(t, nil)
	p, ok := s.(db.Pinner)
	if !ok {
		t.Fatal("not a Pinner")
	}
	tx, err := p.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"BEGIN", "DELETE FROM nokey"} {
		if _, err := tx.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	if r, _ := tx.Exec(ctx, "SELECT count(*) FROM nokey", 0); r.Rows[0][0] != int64(0) {
		t.Errorf("inside the transaction: %v", r.Rows)
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "nokey"}}, false); n.N != 3 {
		t.Errorf("uncommitted delete visible outside: %d", n.N)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK", 0); err != nil {
		t.Fatal(err)
	}
	// closing a pinned session with an open transaction rolls it back and leaves the parent usable
	tx.Exec(ctx, "BEGIN", 0)
	tx.Exec(ctx, "DELETE FROM nokey", 0)
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT 1", 0); err == nil {
		t.Error("a closed pinned session still runs")
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "nokey"}}, false); err != nil || n.N != 3 {
		t.Errorf("after closing the pin: %d %v", n.N, err)
	}
}

// Staged edits sent from a tab with an open transaction join it; a batch that fails takes only itself back.
func TestApplyInsideTransaction(t *testing.T) {
	s, _ := open(t, nil)
	tx, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	run := func(q string) *db.Result {
		t.Helper()
		r, err := tx.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	ids := func() string { return fmt.Sprint(run("SELECT id FROM pinned ORDER BY id").Rows) }
	ins := func(ids ...string) (out []db.Statement) {
		for _, id := range ids {
			out = append(out, db.Statement{Text: "INSERT INTO pinned VALUES (" + id + ")"})
		}
		return out
	}
	run("CREATE TABLE pinned (id INTEGER PRIMARY KEY)")
	run("BEGIN")
	run("INSERT INTO pinned VALUES (1)")
	if err := tx.Apply(ctx, ins("2")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Apply(ctx, ins("3", "3")); err == nil || ids() != "[[1] [2]]" {
		t.Errorf("after a failed batch: %v %s", err, ids())
	}
	run("ROLLBACK")
	if ids() != "[]" {
		t.Errorf("after ROLLBACK: %s", ids())
	}
	if err := tx.Apply(ctx, ins("4")); err != nil { // no transaction open: the batch is one of its own
		t.Fatal(err)
	}
	if err := tx.Apply(ctx, ins("5", "5")); err == nil {
		t.Error("a duplicate key was accepted")
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "pinned"}}, false); err != nil || n.N != 1 {
		t.Errorf("committed %d %v, want 1", n.N, err)
	}
}

func TestConcurrentUse(t *testing.T) {
	s, _ := open(t, nil)
	errs := make(chan error, 40)
	for i := 0; i < 40; i++ {
		go func(i int) {
			if i%4 == 0 {
				st, _ := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "nokey"}, Set: []db.KeyVal{{Col: "b", Val: int64(i)}}}})
				errs <- s.Apply(ctx, st)
				return
			}
			_, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Limit: 10})
			errs <- err
		}(i)
	}
	for i := 0; i < 40; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "nokey"}}, false); n.N != 13 {
		t.Errorf("rows after concurrent inserts: %d", n.N)
	}
}

func TestExplainAndPage(t *testing.T) {
	s, _ := open(t, nil)
	q := db.ExplainStatement(s.Caps().ExplainMode(), "SELECT * FROM books WHERE author_id = 1")
	r, err := s.Exec(ctx, q, 0)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := db.ExplainTree(s.Caps().ExplainMode(), r)
	if err != nil || len(tree) == 0 || !strings.Contains(tree[0].Label, "books") {
		t.Errorf("plan %+v %v", tree, err)
	}
	w, ok := db.PageStatement("sqlite", "SELECT * FROM books", 2, 1)
	if !ok {
		t.Fatal("not pageable")
	}
	if r, err := s.Exec(ctx, w, 0); err != nil || len(r.Rows) != 2 {
		t.Errorf("paged %v %v", r, err)
	}
}

// Only the key that is the rowid gets a value by itself; SQLite stores NULL in the others that are not NOT NULL.
func TestWhichKeySQLiteFills(t *testing.T) {
	s, _ := open(t, nil)
	for def, want := range map[string]bool{
		"id INTEGER PRIMARY KEY": true, "id integer primary key AUTOINCREMENT": true, "id INTEGER, PRIMARY KEY (id)": true, "id INTEGER PRIMARY KEY, u TEXT UNIQUE": true,
		"id INTEGER PRIMARY KEY DESC": false, "id INT PRIMARY KEY": false, "id TEXT PRIMARY KEY": false, "id INTEGER, b INTEGER, PRIMARY KEY (id, b)": false,
	} {
		if _, err := s.Exec(ctx, "DROP TABLE IF EXISTS k", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Exec(ctx, "CREATE TABLE k ("+def+", v)", 0); err != nil {
			if _, err = s.Exec(ctx, "CREATE TABLE k (v, "+def+")", 0); err != nil {
				t.Fatal(def, err)
			}
		}
		cols, err := s.Columns(ctx, db.ObjRef{Name: "k", Kind: db.KindTable})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Exec(ctx, "INSERT INTO k (v) VALUES (1)", 0); err != nil {
			t.Fatal(def, err)
		}
		filled := rows(t, s, db.RowQuery{ObjRef: db.ObjRef{Name: "k"}, Columns: []string{"id"}})[0][0] != nil
		if got := db.ServerFills("sqlite", cols)["id"]; got != want || filled != want {
			t.Errorf("%s: ServerFills %v, SQLite filled it %v, want %v", def, got, filled, want)
		}
	}
}

// engine#766: rows of a query are read again by their key with every column, whatever the query makes of a time.
func TestReadWhole(t *testing.T) {
	s, _ := open(t, nil)
	ctx := context.Background()
	for _, q := range []string{"create table w1(id integer primary key, d date, b blob, n, ts datetime)", "create table w2(k text, i int, v text, primary key(k, i))",
		"insert into w1 with recursive g(x) as (select 1 union all select x+1 from g where x < 250) select x, '2026-01-02', x'01ff', x, '2026-01-02T03:04:05Z' from g",
		"insert into w2 values ('a', 1, 'p'), ('a', 2, 'q'), ('b', 1, null)"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	read := func(table, stmt string) (*db.Result, *db.Result, []int) {
		t.Helper()
		ref := db.ObjRef{Name: table, Kind: db.KindTable}
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Exec(ctx, stmt, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !db.RestColumns(s.Caps(), cols, res.Columns) {
			t.Error("the result has every column?")
		}
		if table == "w1" {
			s.Exec(ctx, "update w1 set d = '2027-01-01' where id = 3", 0)
			s.Exec(ctx, "update w1 set n = 'new' where id = 7", 0)
			s.Exec(ctx, "delete from w1 where id = 9", 0)
		}
		var shown []string
		for _, c := range res.Columns {
			shown = append(shown, c.Name)
		}
		full, at, err := db.ReadWhole(ctx, s, ref, cols, shown, res.Rows)
		if err != nil {
			t.Fatal(err)
		}
		return res, full, at
	}
	res, full, at := read("w1", "select n, id, ts, d from w1 order by id desc")
	for i, r := range res.Rows {
		id := r[1].(int64)
		if gone := id == 3 || id == 7 || id == 9; gone != (at[i] < 0) || !gone && (full.Rows[at[i]][0] != id || full.Rows[at[i]][1] == nil || db.FormatValue(full.Rows[at[i]][2]) != `\x01ff`) {
			t.Fatalf("row %d: %d", id, at[i])
		}
	}
	res, full, at = read("w2", "select i, k from w2 order by k desc, i desc")
	for i, r := range res.Rows {
		if at[i] < 0 || full.Rows[at[i]][0] != r[1] || full.Rows[at[i]][1] != r[0] {
			t.Errorf("%v is %v", r, at[i])
		}
	}
	if v := full.Rows[at[1]][2]; v != "q" {
		t.Errorf("%v", v)
	}
}
