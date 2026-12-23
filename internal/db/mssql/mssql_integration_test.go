package mssql

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

const seed = `
CREATE TABLE authors (id int IDENTITY(1,1) PRIMARY KEY, name nvarchar(100) NOT NULL, email varchar(200) NULL, born date NULL, bio nvarchar(max) NOT NULL DEFAULT N'none', uid uniqueidentifier NOT NULL DEFAULT NEWID());
CREATE UNIQUE INDEX authors_email ON authors (email) WHERE email IS NOT NULL;
CREATE TABLE books (id int PRIMARY KEY, author_id int NOT NULL CONSTRAINT fk_books_author REFERENCES authors(id) ON DELETE CASCADE,
  title nvarchar(200) NOT NULL, price decimal(10,2) NULL DEFAULT 9.99, cover varbinary(max) NULL, published datetime2(3) NULL, ok bit NULL, big bigint NULL, total AS (price * 2));
CREATE INDEX books_author ON books (author_id, title);
CREATE TABLE nokey (a nvarchar(50) NULL, b int NULL);
CREATE TABLE [odd ]]name] ([a b] nvarchar(50), [select] int);
CREATE SEQUENCE book_seq AS bigint START WITH 5 INCREMENT BY 2;
INSERT INTO authors (name, email, born) VALUES (N'Ann', 'ann@x.io', '1970-01-02'), (N'Bob', NULL, NULL), (N'100% _real_ [x]', 'p@x.io', '2000-12-31');
INSERT INTO books (id, author_id, title, price, cover, published, ok, big) VALUES
  (1, 1, N'Alpha', 5, 0x00FF10, '2020-01-02 03:04:05.123', 1, 9223372036854775807), (2, 1, N'Beta', 20.5, NULL, NULL, NULL, NULL), (3, 2, N'Gamma''s', 9.5, NULL, '2021-06-01', 0, -1);
INSERT INTO nokey VALUES (N'dup', 1), (N'dup', 1), (NULL, 2);
INSERT INTO [odd ]]name] VALUES (N'é ü 漢字', 1);
`

// testURL is the server under test.
func testURL() string {
	if url := os.Getenv("MANYDB_TEST_URL_MSSQL"); url != "" {
		return url
	}
	return "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master"
}

func open(t *testing.T, mutate func(*config.Connection)) db.Session {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	c, err := config.ParseURL(testURL())
	if err != nil {
		t.Fatal(err)
	}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	admin, err := (drv{}).Open(octx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("manydb_it_%x", rand.Uint32())
	st, _ := admin.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: name}, nil)
	if err := admin.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(ctx, "ALTER DATABASE "+q(name)+" SET SINGLE_USER WITH ROLLBACK IMMEDIATE", 0)
		admin.Exec(ctx, "DROP DATABASE "+q(name), 0)
		admin.Close()
	})
	c.Database = name
	if mutate != nil {
		setup, err := (drv{}).Open(octx, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		runSeed(t, setup)
		setup.Close()
		mutate(&c)
	}
	s, err := (drv{}).Open(octx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if mutate == nil {
		runSeed(t, s)
	}
	return s
}

func runSeed(t *testing.T, s db.Session) {
	t.Helper()
	for _, st := range db.Split("mssql", seed) {
		if _, err := s.Exec(ctx, st.Text, 0); err != nil {
			t.Fatalf("seed %q: %v", st.Text, err)
		}
	}
	if _, err := s.Exec(ctx, "CREATE VIEW cheap_books AS SELECT id, title FROM books WHERE price < 10", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "CREATE TRIGGER books_touch ON books AFTER UPDATE AS BEGIN SET NOCOUNT ON; UPDATE books SET ok = ok WHERE 1 = 0; END", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "CREATE PROCEDURE count_books AS BEGIN SELECT COUNT(*) AS n FROM books; END", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "CREATE SCHEMA other", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "CREATE TABLE other.things (a int, b nvarchar(10))", 0); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationCatalog(t *testing.T) {
	s := open(t, nil)
	if !strings.HasPrefix(s.ServerInfo(), "SQL Server ") || s.CurrentSchema() != "dbo" || !strings.HasPrefix(s.CurrentDatabase(), "manydb_it_") {
		t.Errorf("info %q schema %q db %q", s.ServerInfo(), s.CurrentSchema(), s.CurrentDatabase())
	}
	dbs, err := s.Databases(ctx)
	if err != nil || !contains(dbs, "master") || !contains(dbs, s.CurrentDatabase()) {
		t.Errorf("databases %v %v", dbs, err)
	}
	sc, _ := s.Schemas(ctx)
	if !contains(sc, "dbo") || !contains(sc, "other") || contains(sc, "sys") || contains(sc, "db_owner") {
		t.Errorf("schemas %v", sc)
	}
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]db.Kind{}
	for _, o := range objs {
		kinds[o.Name] = o.Kind
	}
	want := map[string]db.Kind{"authors": db.KindTable, "books": db.KindTable, "nokey": db.KindTable, "odd ]name": db.KindTable,
		"cheap_books": db.KindView, "count_books": db.KindProcedure, "book_seq": db.KindSequence}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("objects %v", kinds)
	}
	if o, _ := s.Objects(ctx, "other"); len(o) != 1 || o[0].Schema != "other" {
		t.Errorf("other schema: %v", o)
	}
	cols, err := s.Columns(ctx, db.ObjRef{Name: "books"})
	if err != nil || len(cols) != 9 {
		t.Fatalf("%+v %v", cols, err)
	}
	by := map[string]db.Column{}
	for _, c := range cols {
		by[c.Name] = c
	}
	if !by["id"].PK || by["id"].Nullable || by["title"].Type != "nvarchar(200)" || by["price"].Type != "decimal(10,2)" || by["price"].Default != "9.99" ||
		by["cover"].Type != "varbinary(max)" || by["published"].Type != "datetime2(3)" || !strings.HasPrefix(by["total"].Extra, "AS ") {
		t.Errorf("columns %+v", cols)
	}
	if fk := by["author_id"].FK; fk == nil || fk.Name != "fk_books_author" || fk.RefTable != "authors" || fk.OnDelete != "CASCADE" || fk.OnUpdate != "NO ACTION" || fk.RefSchema != "dbo" {
		t.Errorf("fk %+v", fk)
	}
	ac, _ := s.Columns(ctx, db.ObjRef{Name: "authors"})
	if ac[0].Extra != "IDENTITY(1,1)" || ac[4].Default != "N'none'" || ac[4].Type != "nvarchar(max)" || ac[5].Default != "newid()" {
		t.Errorf("authors %+v", ac)
	}
	if c, err := s.Columns(ctx, db.ObjRef{Name: "odd ]name"}); err != nil || len(c) != 2 || c[0].Name != "a b" {
		t.Errorf("a name with a bracket: %v %v", c, err)
	}
	if c, _ := s.Columns(ctx, db.ObjRef{Schema: "other", Name: "things"}); len(c) != 2 {
		t.Errorf("other.things: %v", c)
	}
	ix, _ := s.Indexes(ctx, db.ObjRef{Name: "books"})
	if len(ix) != 2 || !ix[0].Primary || ix[1].Name != "books_author" || !reflect.DeepEqual(ix[1].Columns, []string{"author_id", "title"}) {
		t.Errorf("indexes %+v", ix)
	}
	aix, _ := s.Indexes(ctx, db.ObjRef{Name: "authors"})
	if len(aix) != 2 || !aix[1].Unique || aix[1].Condition != "[email] IS NOT NULL" {
		t.Errorf("filtered index %+v", aix)
	}
	tr, _ := s.Triggers(ctx, db.ObjRef{Name: "books"})
	if len(tr) != 1 || tr[0].Timing != "AFTER" || tr[0].Event != "UPDATE" || !strings.Contains(tr[0].Statement, "books_touch") {
		t.Errorf("triggers %+v", tr)
	}
	for kind, wantPart := range map[db.Kind]string{db.KindTable: "CREATE TABLE [dbo].[books]", db.KindView: "CREATE VIEW cheap_books", db.KindProcedure: "CREATE PROCEDURE count_books", db.KindSequence: "START WITH 5 INCREMENT BY 2"} {
		name := map[db.Kind]string{db.KindTable: "books", db.KindView: "cheap_books", db.KindProcedure: "count_books", db.KindSequence: "book_seq"}[kind]
		d, err := s.DDL(ctx, db.ObjRef{Name: name, Kind: kind})
		if err != nil || !strings.Contains(d, wantPart) {
			t.Errorf("ddl of %s: %q %v", name, d, err)
		}
	}
	d, _ := s.DDL(ctx, db.ObjRef{Name: "books", Kind: db.KindTable})
	if !strings.Contains(d, "[total] AS ") || !strings.Contains(d, "CONSTRAINT [fk_books_author] FOREIGN KEY") || !strings.Contains(d, "CREATE INDEX [books_author]") {
		t.Errorf("table ddl:\n%s", d)
	}
	if sc, _ := s.Script(ctx, db.ScriptSelectTop, db.ObjRef{Schema: "dbo", Name: "books", Kind: db.KindTable}); sc != "SELECT TOP 100 * FROM [dbo].[books];" {
		t.Errorf("select script %q", sc)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}}, true); err != nil || n.N != 3 {
		t.Errorf("estimate %+v %v", n, err)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestIntegrationRows(t *testing.T) {
	s := open(t, nil)
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Limit: 2})
	if err != nil || len(r.Rows) != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	row := r.Rows[0]
	if row[0] != int64(1) || row[2] != "Alpha" || row[3] != "5.00" || row[6] != true || row[7] != int64(9223372036854775807) || row[8] != "10.00" {
		t.Errorf("row %#v", row)
	}
	if b, ok := row[4].([]byte); !ok || len(b) != 3 {
		t.Errorf("varbinary %T", row[4])
	}
	if ts, ok := row[5].(time.Time); !ok || ts.Nanosecond() != 123000000 {
		t.Errorf("datetime2 %v", row[5])
	}
	p2, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Limit: 2, Offset: 2})
	if err != nil || len(p2.Rows) != 1 || p2.Rows[0][0] != int64(3) {
		t.Errorf("page 2 %v %v", p2, err)
	}
	// a table without a key still pages (ORDER BY (SELECT NULL))
	if nk, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "nokey"}, Limit: 2, Offset: 1}); err != nil || len(nk.Rows) != 2 {
		t.Errorf("keyless paging %v %v", nk, err)
	}
	a, _ := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}})
	if g, ok := a.Rows[0][5].(string); !ok || len(g) != 36 {
		t.Errorf("uniqueidentifier %T %v", a.Rows[0][5], a.Rows[0][5])
	}
	f := func(col, op, val string) int {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: val, Enabled: true}}}})
		if err != nil {
			t.Fatalf("%s %s %s: %v", col, op, val, err)
		}
		return len(r.Rows)
	}
	for _, c := range []struct {
		col, op, val string
		want         int
	}{
		{"name", "=", "Ann", 1}, {"email", "IS NULL", "", 1}, {"id", "IN", "1, 3", 2}, {"id", "BETWEEN", "2 and 3", 2}, {"name", "LIKE", "A%", 1},
		{"name", "Contains", "%", 1}, {"name", "Contains", "_real_", 1}, {"name", "Contains", "[x]", 1}, {"name", "Contains", "[", 1},
		{"name", "Has prefix", "100%", 1}, {"name", "Has suffix", "nn", 1}, {"id", "Contains", "1", 1},
		{db.AnyColumn, "Contains", "x.io", 2}, {db.AnyColumn, "=", "Bob", 1}, {"name", "=", "x' OR '1'='1", 0}, {db.RawColumn, "", "id > 1 AND email IS NOT NULL", 1},
	} {
		if got := f(c.col, c.op, c.val); got != c.want {
			t.Errorf("filter %q %s %q: %d rows, want %d", c.col, c.op, c.val, got, c.want)
		}
	}
	odd, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "odd ]name"}, Sort: []db.Sort{{Column: "a b", Desc: true}}, Limit: 5})
	if err != nil || odd.Rows[0][0] != "é ü 漢字" {
		t.Errorf("bracket name and unicode: %v %v", odd, err)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "authors"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "Contains", Value: "x.io", Enabled: true}}}}, false); err != nil || n.N != 2 || !n.Exact {
		t.Errorf("count %+v %v", n, err)
	}
}

func TestIntegrationExec(t *testing.T) {
	s := open(t, nil)
	r, err := s.Exec(ctx, "SELECT id, title FROM books ORDER BY id", 2)
	if err != nil || len(r.Rows) != 2 || !r.Truncated {
		t.Fatalf("%+v %v", r, err)
	}
	if r, err := s.Exec(ctx, "UPDATE books SET ok = 1 WHERE id IN (1, 2)", 0); err != nil || r.HasRows || r.Affected != 2 {
		t.Errorf("update %+v %v", r, err)
	}
	if r, err := s.Exec(ctx, "EXEC count_books", 0); err != nil || !r.HasRows || r.Rows[0][0] != int64(3) {
		t.Errorf("procedure with a result %+v %v", r, err)
	}
	if r, err := s.Exec(ctx, "INSERT INTO nokey OUTPUT inserted.a VALUES (N'out', 5)", 0); err != nil || !r.HasRows || r.Rows[0][0] != "out" {
		t.Errorf("OUTPUT clause %+v %v", r, err)
	}
	if r, err := s.Exec(ctx, "SELECT NEXT VALUE FOR book_seq AS v", 0); err != nil || r.Rows[0][0] != int64(5) {
		t.Errorf("sequence %+v %v", r, err)
	}
	if _, err := s.Exec(ctx, "SELEC 1", 0); err == nil {
		t.Error("syntax error accepted")
	}
	cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.Exec(cctx, "WAITFOR DELAY '00:00:20'", 0); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("not cancelled: %v after %s", err, time.Since(start))
	}
	w, ok := db.PageStatement("mssql", "SELECT * FROM books", 2, 1)
	if !ok {
		t.Fatal("not pageable")
	}
	if r, err := s.Exec(ctx, w, 0); err != nil || len(r.Rows) != 2 {
		t.Errorf("paged statement %q: %v %v", w, r, err)
	}
	// a script with GO lines splits into batches, a procedure body stays whole
	parts := db.Split("mssql", "CREATE PROCEDURE p2 AS BEGIN SELECT 1; SELECT 2; END\nGO\nEXEC p2;\nGO\n")
	if len(parts) != 2 {
		t.Fatalf("batches %v", parts)
	}
	for _, p := range parts {
		if _, err := s.Exec(ctx, p.Text, 0); err != nil {
			t.Errorf("%q: %v", p.Text, err)
		}
	}
}

func TestIntegrationPlanApply(t *testing.T) {
	s := open(t, nil)
	ref := db.ObjRef{Name: "authors"}
	odd := "a\\b 'c' \"d\"\n漢 %_ [x] ; @p1 -- x"
	st, err := s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "name", Val: odd}, {Col: "email", Val: db.Null}, {Col: "bio", Val: db.Default}, {Col: "born", Val: db.Expr("CAST('2001-02-03' AS date)")}}},
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(2)}}, Set: []db.KeyVal{{Col: "email", Val: db.Empty}, {Col: "name", Val: "Bobby"}}},
		{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: "3"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st[1].Text, "@p1") || !strings.Contains(st[0].Text, "DEFAULT") {
		t.Errorf("parameters %q / %q", st[0].Text, st[1].Text)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Exec(ctx, "SELECT name, email, bio, born FROM authors ORDER BY id", 0)
	if len(r.Rows) != 3 || r.Rows[1][0] != "Bobby" || r.Rows[1][1] != "" || r.Rows[2][0] != odd || r.Rows[2][1] != nil || r.Rows[2][2] != "none" {
		t.Errorf("after apply %#v", r.Rows)
	}
	bad, _ := s.Plan([]db.Change{
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "name", Val: "changed"}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "name", Val: db.Null}}},
	})
	if err := s.Apply(ctx, bad); err == nil || !strings.Contains(err.Error(), "statement 2") {
		t.Fatalf("batch error %v", err)
	}
	if r, _ := s.Exec(ctx, "SELECT name FROM authors WHERE id = 1", 0); r.Rows[0][0] != "Ann" {
		t.Error("the batch was not rolled back")
	}
	nk := db.ObjRef{Name: "nokey"}
	st, _ = s.Plan([]db.Change{{Kind: db.Update, ObjRef: nk, Key: []db.KeyVal{{Col: "a", Val: db.Null}, {Col: "b", Val: int64(2)}}, Set: []db.KeyVal{{Col: "a", Val: "was null"}}}})
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: nk, Filters: db.FilterSet{Filters: []db.Filter{{Column: "a", Op: "=", Value: "was null", Enabled: true}}}}, false); n.N != 1 {
		t.Errorf("NULL-keyed update: %d", n.N)
	}
	st, _ = s.Plan([]db.Change{{Kind: db.Insert, ObjRef: nk}})
	if st[0].Text != "INSERT INTO [nokey] DEFAULT VALUES" || s.Apply(ctx, st) != nil {
		t.Errorf("default insert %q", st[0].Text)
	}
	blob, _ := s.Plan([]db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Name: "books"}, Key: []db.KeyVal{{Col: "id", Val: int64(2)}}, Set: []db.KeyVal{{Col: "cover", Val: []byte{1, 2, 255}}, {Col: "ok", Val: true}}}})
	if err := s.Apply(ctx, blob); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Exec(ctx, "SELECT DATALENGTH(cover), ok FROM books WHERE id = 2", 0); r.Rows[0][0] != int64(3) || r.Rows[0][1] != true {
		t.Errorf("blob and bit: %v", r.Rows)
	}
}

func TestIntegrationPlanTableAndAdmin(t *testing.T) {
	s := open(t, nil)
	def := &db.TableDef{Name: "things", Columns: []db.Column{
		{Name: "id", Type: "int", PK: true, Extra: "IDENTITY(1,1)"}, {Name: "label", Type: "nvarchar(50)", Default: "N'x'", HasDef: true}, {Name: "n", Type: "int", Nullable: true}, {Name: "owner", Type: "int", Nullable: true}},
		Indexes:     []db.Index{{Name: "things_label", Columns: []string{"label"}, Unique: true}, {Name: "things_n", Columns: []string{"n"}, Condition: "n > 0"}},
		ForeignKeys: []db.ForeignKey{{Name: "fk_things_owner", Columns: []string{"owner"}, RefTable: "authors", RefColumns: []string{"id"}, OnDelete: "SET NULL"}}}
	st, err := s.PlanTable(nil, def)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("create: %v\n%s", err, st[0].Text)
	}
	read := func(name string) *db.TableDef {
		t.Helper()
		ref := db.ObjRef{Name: name}
		d := &db.TableDef{Name: name}
		var err error
		if d.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		d.Indexes, _ = s.Indexes(ctx, ref)
		d.ForeignKeys, _ = s.ForeignKeys(ctx, ref)
		return d
	}
	old := read("things")
	if len(old.Columns) != 4 || len(old.Indexes) != 3 || len(old.ForeignKeys) != 1 || old.ForeignKeys[0].OnDelete != "SET NULL" {
		t.Fatalf("created %+v", old)
	}
	next := *old
	next.Name = "stuff"
	next.Columns = []db.Column{
		{Name: "id", OrigName: "id", Type: "int", PK: true, Extra: "IDENTITY(1,1)"},
		{Name: "title", OrigName: "label", Type: "nvarchar(80)", Default: "N'y'", HasDef: true, Nullable: true},
		{Name: "n", OrigName: "n", Type: "bigint"},
		{Name: "note", Type: "nvarchar(max)", Nullable: true},
	}
	next.ForeignKeys = nil
	next.Indexes = []db.Index{old.Indexes[0], {Name: "stuff_title", Columns: []string{"title"}}}
	st, err = s.PlanTable(old, &next)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, x := range st {
		texts = append(texts, x.Text)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("alter: %v\n%s", err, strings.Join(texts, "\n"))
	}
	got := read("stuff")
	by := map[string]db.Column{}
	for _, c := range got.Columns {
		by[c.Name] = c
	}
	if len(got.Columns) != 4 || by["title"].Type != "nvarchar(80)" || !by["title"].Nullable || by["title"].Default != "N'y'" || by["n"].Type != "bigint" || by["n"].Nullable || len(got.ForeignKeys) != 0 || len(got.Indexes) != 2 {
		t.Errorf("altered %+v\n%s", got, strings.Join(texts, "\n"))
	}
	// changing the primary key drops the named constraint and adds the new key
	pk := *got
	pk.Columns = append([]db.Column(nil), got.Columns...)
	for i := range pk.Columns {
		pk.Columns[i].OrigName = pk.Columns[i].Name
		pk.Columns[i].PK = pk.Columns[i].Name == "n"
	}
	st, err = s.PlanTable(got, &pk)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("pk change: %v (%s)", err, st[0].Text)
	}
	if c, _ := s.Columns(ctx, db.ObjRef{Name: "stuff"}); !c[2].PK || c[0].PK {
		t.Errorf("pk after change %+v", c)
	}

	for _, c := range []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
	}{
		{db.OpClone, db.ObjRef{Name: "nokey", Kind: db.KindTable}, map[string]string{"new_name": "copy", "with_data": "true"}},
		{db.OpClone, db.ObjRef{Name: "nokey", Kind: db.KindTable}, map[string]string{"new_name": "copy0"}},
		{db.OpTruncate, db.ObjRef{Name: "copy", Kind: db.KindTable}, nil},
		{db.OpRenameObject, db.ObjRef{Schema: "dbo", Name: "copy", Kind: db.KindTable}, map[string]string{"new_name": "copy 2"}},
		{db.OpDropObject, db.ObjRef{Name: "copy 2", Kind: db.KindTable}, nil},
		{db.OpDropObject, db.ObjRef{Name: "cheap_books", Kind: db.KindView}, nil},
		{db.OpDropObject, db.ObjRef{Name: "count_books", Kind: db.KindProcedure}, nil},
		{db.OpDropObject, db.ObjRef{Name: "book_seq", Kind: db.KindSequence}, nil},
		{db.OpCreateSchema, db.ObjRef{Name: "fresh"}, nil},
		{db.OpDropSchema, db.ObjRef{Schema: "fresh"}, nil},
	} {
		st, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil {
			t.Fatalf("%s: %v", c.op, err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%s (%s): %v", c.op, st[0].Text, err)
		}
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "copy0"}}, false); n.N != 0 {
		t.Errorf("clone without data has %d rows", n.N)
	}
	if _, err := s.PlanAdmin(db.OpDropDatabase, db.ObjRef{Name: s.CurrentDatabase()}, nil); err == nil {
		t.Error("planned dropping the connected database")
	}
}

func TestIntegrationDatabasesAndPin(t *testing.T) {
	s := open(t, nil)
	home := s.CurrentDatabase()
	renamed := home + "_r"
	if err := s.UseDatabase(ctx, "master"); err != nil {
		t.Fatal(err)
	}
	if s.CurrentDatabase() != "master" {
		t.Errorf("current %q", s.CurrentDatabase())
	}
	if r, err := s.Exec(ctx, "SELECT DB_NAME()", 0); err != nil || r.Rows[0][0] != "master" {
		t.Errorf("statements follow the switch: %v %v", r, err)
	}
	if err := s.UseDatabase(ctx, "no_such_database_here"); err == nil {
		t.Error("switched to a missing database")
	}
	if s.CurrentDatabase() != "master" {
		t.Error("a failed switch changed the current database")
	}
	st, _ := s.PlanAdmin(db.OpRenameDatabase, db.ObjRef{Name: home}, map[string]string{"new_name": renamed})
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("rename database: %v", err)
	}
	back, _ := s.PlanAdmin(db.OpRenameDatabase, db.ObjRef{Name: renamed}, map[string]string{"new_name": home})
	if err := s.Apply(ctx, back); err != nil {
		t.Fatal(err)
	}
	if err := s.UseDatabase(ctx, home); err != nil {
		t.Fatal(err)
	}
	p, ok := s.(db.Pinner)
	if !ok {
		t.Fatal("not a Pinner")
	}
	tx, err := p.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"BEGIN TRANSACTION", "DELETE FROM nokey"} {
		if _, err := tx.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	if r, _ := tx.Exec(ctx, "SELECT COUNT(*) FROM nokey", 0); r.Rows[0][0] != int64(0) {
		t.Errorf("inside the transaction: %v", r.Rows)
	}
	tx.Close() // rolls back
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "nokey"}}, false); n.N != 3 {
		t.Errorf("after closing the pin: %d", n.N)
	}
	name := func(s db.Session) any {
		r, err := s.Exec(ctx, "SELECT DB_NAME()", 0)
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows[0][0]
	}
	if tx, err = p.Pin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "-- a comment\nUSE [master];", 0); err != nil || name(tx) != "master" || tx.CurrentDatabase() != "master" || name(s) != home {
		t.Errorf("USE on a pin: %v, it is on %v, the session on %v", err, name(tx), name(s))
	}
	tx.Close()
	if _, err := s.Exec(ctx, "USE master", 0); err != nil || name(s) != "master" || s.CurrentDatabase() != "master" {
		t.Errorf("a typed USE: %v, on %v", err, name(s))
	}
	if _, err := s.Exec(ctx, "USE no_such_database_here", 0); err == nil || name(s) != "master" {
		t.Errorf("a typed USE of a missing database: %v, on %v", err, name(s))
	}
	if _, err := s.Exec(ctx, "USE "+q(home), 0); err != nil || name(s) != home {
		t.Fatalf("back: %v, on %v", err, name(s))
	}
	pl := s.(db.ProcessLister)
	procs, err := pl.Processes(ctx)
	if err != nil || len(procs) == 0 {
		t.Errorf("processes %v %v", procs, err)
	}
	if err := pl.Kill(ctx, "abc"); err == nil {
		t.Error("killed a non-numeric id")
	}
}

// Staged edits sent from a tab with an open transaction join it; a batch that fails takes only itself back, unless the
// server ended the whole transaction, which the error then says.
func TestIntegrationApplyInsideTransaction(t *testing.T) {
	s := open(t, nil)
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
	ins := func(vals ...string) (out []db.Statement) {
		for _, v := range vals {
			out = append(out, db.Statement{Text: "INSERT INTO pinned VALUES (" + v + ")"})
		}
		return out
	}
	run("CREATE TABLE pinned (id int PRIMARY KEY)")
	run("BEGIN TRANSACTION")
	run("INSERT INTO pinned VALUES (1)")
	if err := tx.Apply(ctx, ins("2")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Apply(ctx, ins("3", "3")); err == nil || strings.Contains(err.Error(), "is lost") || ids() != "[[1] [2]]" {
		t.Errorf("after a failed batch: %v %s", err, ids())
	}
	if err := tx.Apply(ctx, ins("4", "CAST('x' AS int)")); err == nil || !strings.Contains(err.Error(), "is lost") || ids() != "[]" {
		t.Errorf("a conversion error ends the transaction: %v %s", err, ids())
	}
	if err := tx.Apply(ctx, ins("5")); err != nil { // no transaction open: the batch is one of its own
		t.Fatal(err)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "dbo", Name: "pinned"}}, false); err != nil || n.N != 1 {
		t.Errorf("committed %d %v, want 1", n.N, err)
	}
}

func TestIntegrationReadOnlyAndBootstrap(t *testing.T) {
	s := open(t, func(c *config.Connection) { c.ReadOnly = true; c.Bootstrap = []string{"SET LANGUAGE us_english"} })
	if r, err := s.Exec(ctx, "SELECT COUNT(*) FROM books", 0); err != nil || r.Rows[0][0] != int64(3) {
		t.Fatalf("%v %v", r, err)
	}
	for _, w := range []string{"DELETE FROM books", "EXEC count_books", "SELECT * INTO x FROM books", "WITH c AS (SELECT 1 AS a) DELETE FROM books"} {
		if _, err := s.Exec(ctx, w, 0); err == nil {
			t.Errorf("read_only ran %q", w)
		}
	}
	st, _ := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Name: "books"}, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}}})
	if err := s.Apply(ctx, st); err == nil {
		t.Error("read_only applied a delete")
	}
	if err := s.(db.ProcessLister).Kill(ctx, "1"); err == nil {
		t.Error("read_only killed a session")
	}
}

func TestIntegrationOpenErrors(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	c, _ := config.ParseURL(testURL())
	c.Password = "wrong-password"
	octx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := (drv{}).Open(octx, c, nil); err == nil || strings.Contains(err.Error(), "wrong-password") {
		t.Errorf("wrong password: %v", err)
	}
	c, _ = config.ParseURL(testURL())
	c.Bootstrap = []string{"THIS IS NOT SQL"}
	if _, err := (drv{}).Open(octx, c, nil); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Errorf("bad bootstrap: %v", err)
	}
	c, _ = config.ParseURL("sqlserver://sa:x@127.0.0.1:1/master")
	if _, err := (drv{}).Open(octx, c, nil); err == nil {
		t.Error("connected to a closed port")
	}
}

// #60: the server runs a DELETE that follows a SELECT without a ;, so a read_only connection must refuse the text.
func TestIntegrationReadOnlyRefusesWriteBehindSelect(t *testing.T) {
	s := open(t, func(c *config.Connection) { c.ReadOnly = true })
	for _, stmt := range []string{"SELECT * FROM nokey\nDELETE FROM nokey", "SELECT 1DELETE FROM nokey", "SELECT 1 --x\rDELETE FROM nokey"} {
		if _, err := s.Exec(ctx, stmt, 300); err == nil {
			t.Errorf("%q ran on a read_only connection", stmt)
		}
	}
	if r, err := s.Exec(ctx, "SELECT count(*) AS [delete] FROM nokey", 0); err != nil || r.Rows[0][0] != int64(3) {
		t.Fatalf("%+v %v", r, err)
	}
}

func save(s db.Session, ch ...db.Change) error {
	st, err := s.Plan(ch)
	if err != nil {
		return err
	}
	return s.Apply(ctx, st)
}

// #61: a write that answers with more rows than are shown is completed, also what a procedure does after them.
func TestIntegrationCutWriteIsCompleted(t *testing.T) {
	s := open(t, nil)
	run := func(q string, limit int) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, limit)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	const fill = "INSERT INTO big SELECT TOP 20000 ROW_NUMBER() OVER (ORDER BY (SELECT 1)), REPLICATE('x', 200) FROM sys.all_columns a, sys.all_columns b"
	run("CREATE TABLE big (id int, pad char(200))", 0)
	run(fill, 0)
	if r := run("DELETE FROM big OUTPUT deleted.*", 300); len(r.Rows) != 300 || !r.Truncated {
		t.Errorf("%d rows, cut %v", len(r.Rows), r.Truncated)
	}
	if n := run("SELECT count(*) FROM big", 0).Rows[0][0]; n != int64(0) {
		t.Errorf("%v rows are still there", n)
	}
	run(fill, 0)
	run("CREATE PROCEDURE sweep AS BEGIN SELECT id, pad FROM big; DELETE FROM big; END", 0)
	run("EXEC sweep", 300)
	if n := run("SELECT count(*) FROM big", 0).Rows[0][0]; n != int64(0) {
		t.Errorf("after the procedure %v rows are still there", n)
	}
	run("CREATE PROCEDURE late AS BEGIN SELECT 1 AS a; THROW 50001, 'late error', 1; END", 0)
	if _, err := s.Exec(ctx, "EXEC late", 300); err == nil || !strings.Contains(err.Error(), "late error") {
		t.Errorf("an error after the rows: %v", err)
	}
}

// #64, #65
func TestIntegrationSaveFindsItsRow(t *testing.T) {
	s := open(t, nil)
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	run("CREATE TABLE ev (at datetime, tm time, small smalldatetime, dt2 datetime2, zoned datetimeoffset, day date, v nvarchar(20))")
	run("INSERT INTO ev VALUES ('2024-01-02T03:04:05.123', '03:04:05.1234567', '2024-01-02T03:04:00', '2024-01-02T03:04:05.1234567', '2024-01-02T03:04:05.1234567+02:00', '2024-01-02', 'old')," +
		"('2024-01-02T03:04:05.127', '00:00', '2024-01-02', '2024-01-02', '2024-01-02', '2024-01-02', 'old'), ('2024-01-02T23:59:59.997', '23:59:59.9999999', '2024-01-02', '2024-01-02', '2024-01-02', '2024-01-02', 'old')")
	ev := db.ObjRef{Schema: "dbo", Name: "ev"}
	for i, row := range run("SELECT * FROM ev").Rows {
		for j, col := range []string{"at", "tm", "small", "dt2", "zoned", "day"} { // each column as the only key, so that none hides another
			val := fmt.Sprintf("%d %s", i, col)
			key := []db.KeyVal{{Col: col, Val: row[j]}}
			if err := save(s, db.Change{Kind: db.Update, ObjRef: ev, Key: key, Set: []db.KeyVal{{Col: "v", Val: val}}}); err != nil {
				t.Errorf("key %s = %v: %v", col, row[j], err)
			}
		}
		if err := save(s, db.Change{Kind: db.Update, ObjRef: ev, Key: []db.KeyVal{{Col: "at", Val: row[0]}}, Set: []db.KeyVal{{Col: "at", Val: row[0]}, {Col: "tm", Val: row[1]}}}); err != nil {
			t.Errorf("writing the times back: %v", err)
		}
		if n := run("SELECT count(*) FROM ev WHERE at IN ('2024-01-02T03:04:05.123', '2024-01-02T03:04:05.127', '2024-01-02T23:59:59.997')").Rows[0][0]; n != int64(3) {
			t.Errorf("writing a datetime back changed it: %v", run("SELECT CONVERT(varchar(40), at, 126) FROM ev").Rows)
		}
	}

	nokey := func(a, b any) db.Change {
		return db.Change{Kind: db.Delete, ObjRef: db.ObjRef{Schema: "dbo", Name: "nokey"}, Key: []db.KeyVal{{Col: "a", Val: a}, {Col: "b", Val: b}}}
	}
	author := func(id int64, name string) db.Change {
		return db.Change{Kind: db.Update, ObjRef: db.ObjRef{Schema: "dbo", Name: "authors"}, Key: []db.KeyVal{{Col: "id", Val: id}}, Set: []db.KeyVal{{Col: "name", Val: name}}}
	}
	if err := save(s, author(1, "changed"), author(99, "x")); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("update of a missing row: %v", err)
	}
	if v := run("SELECT name FROM authors WHERE id = 1").Rows[0][0]; v != "Ann" {
		t.Errorf("the failed save left %v", v)
	}
	if err := save(s, author(1, "Ann")); err != nil {
		t.Errorf("same value: %v", err)
	}
	if err := save(s, nokey("dup", int64(1)), nokey("dup", int64(1))); err != nil {
		t.Errorf("two equal rows: %v", err)
	}
	// a trigger that writes without SET NOCOUNT, and one that does nothing to other rows
	run("CREATE TABLE log1 (id int)")
	run("CREATE TRIGGER authors_log ON authors AFTER UPDATE AS BEGIN INSERT INTO log1 SELECT id FROM inserted; DELETE FROM log1 WHERE id = -1; END")
	run("CREATE TRIGGER ev_instead ON ev INSTEAD OF DELETE AS UPDATE ev SET v = 'archived' WHERE 1 = 0")
	run("CREATE VIEW ev_view AS SELECT id, name FROM authors WHERE name <> 'gone'")
	run("CREATE TRIGGER ev_view_del ON ev_view INSTEAD OF DELETE AS SET NOCOUNT ON; UPDATE authors SET name = 'gone' WHERE id IN (SELECT id FROM deleted)")
	if err := save(s, author(2, "Bob2")); err != nil {
		t.Errorf("table with a trigger: %v", err)
	}
	if err := save(s, db.Change{Kind: db.Delete, ObjRef: db.ObjRef{Schema: "dbo", Name: "ev_view"}, Key: []db.KeyVal{{Col: "id", Val: int64(2)}}}); err != nil {
		t.Errorf("INSTEAD OF trigger: %v", err)
	}

	quiet := open(t, func(c *config.Connection) { c.Bootstrap = []string{"SET NOCOUNT ON"} })
	if err := save(quiet, nokey(db.Null, int64(2))); err != nil {
		t.Errorf("a connection with SET NOCOUNT ON: %v", err)
	}
}

// #438: a WITH that writes says how many rows it changed.
func TestIntegrationWithWritesCount(t *testing.T) {
	s := open(t, nil)
	if _, err := s.Exec(ctx, "CREATE TABLE w (i int, v int)", 0); err != nil {
		t.Fatal(err)
	}
	const c = "WITH c AS (SELECT 1 AS i UNION SELECT 2) "
	for _, x := range []struct {
		stmt     string
		affected int64
		rows     int
	}{
		{c + "INSERT INTO w SELECT i, 0 FROM c", 2, 0},
		{"WITH d AS (SELECT * FROM w) UPDATE d SET v = 1 WHERE i >= 1", 2, 0},
		{c + "MERGE w USING c ON w.i = c.i WHEN MATCHED THEN UPDATE SET v = 2;", 2, 0},
		{c + "UPDATE w SET v = 3 OUTPUT inserted.i FROM w JOIN c ON c.i = w.i", 0, 2},
		{c + "SELECT * FROM c", 0, 2},
		{"WITH d AS (SELECT * FROM w WHERE i = 1) DELETE FROM d", 1, 0},
	} {
		r, err := s.Exec(ctx, x.stmt, 0)
		if err != nil || r.Affected != x.affected || len(r.Rows) != x.rows {
			t.Errorf("%s: %+v %v", x.stmt, r, err)
		}
	}
}
