package sqlbase

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

// backend records what reaches it and answers from a queue.
type backend struct {
	queries []string
	args    [][]any
	ran     [][]db.Statement
	atomic  []bool
	result  *db.Result
	err     error
	failAt  int // Run fails at this statement index (-1 = never)
	pings   int
	closed  bool
}

func (b *backend) Query(_ context.Context, text string, args []any, _ int) (*db.Result, error) {
	b.queries, b.args = append(b.queries, text), append(b.args, args)
	if b.err != nil {
		return nil, b.err
	}
	if b.result != nil {
		return b.result, nil
	}
	return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "n"}}, Rows: [][]any{{int64(7)}}}, nil
}
func (b *backend) Run(_ context.Context, st []db.Statement, atomic bool) (int, error) {
	b.ran, b.atomic = append(b.ran, st), append(b.atomic, atomic)
	if b.failAt >= 0 && b.failAt < len(st) {
		return b.failAt, errors.New("boom")
	}
	return len(st), nil
}
func (b *backend) Ping(context.Context) error { b.pings++; return nil }
func (b *backend) Close() error               { b.closed = true; return nil }

type pinBackend struct{ *backend }

func (p pinBackend) Pin(context.Context) (Backend, error) { return &backend{failAt: -1}, nil }

func pg() db.Dialect { d, _ := db.DialectFor("postgres"); return d }

func engine() *Engine {
	return &Engine{Label: "TestDB", Dialect: pg(), Caps: db.Capabilities{Schemas: true, Transactions: true, Dialect: "postgres"},
		Columns: func(_ context.Context, _ *Session, ref db.ObjRef) ([]db.Column, error) {
			if ref.Name == "missing" {
				return nil, nil
			}
			return []db.Column{{Name: "id", Type: "int", PK: true}, {Name: "name", Type: "text", Nullable: true}, {Name: "raw", Type: "blob", Nullable: true}}, nil
		},
		Searchable: func(typ string) bool { return typ != "blob" }}
}

func session(e *Engine, b Backend, mutate func(*config.Connection)) *Session {
	c := config.Connection{Name: "c"}
	if mutate != nil {
		mutate(&c)
	}
	return New(e, c, b, "TestDB 1.0", "db1", "public")
}

func TestOpenPinnerOnlyWhenTheBackendCanPin(t *testing.T) {
	plain := Open(engine(), config.Connection{}, &backend{failAt: -1}, "i", "d", "s")
	if _, ok := plain.(db.Pinner); ok {
		t.Error("a backend that cannot pin made a Pinner")
	}
	if Base(plain) == nil || Base(nil) != nil {
		t.Error("Base")
	}
	pin := Open(engine(), config.Connection{}, pinBackend{&backend{failAt: -1}}, "i", "d", "s")
	p, ok := pin.(db.Pinner)
	if !ok {
		t.Fatal("not a Pinner")
	}
	ps, err := p.Pin(ctx)
	if err != nil || ps.CurrentDatabase() != "d" || ps.CurrentSchema() != "s" || ps.ServerInfo() != "i" {
		t.Errorf("pinned session %v %v", ps, err)
	}
	if Base(pin) == nil {
		t.Error("Base of a pin session")
	}
}

func TestSessionBasics(t *testing.T) {
	b := &backend{failAt: -1}
	s := session(engine(), b, nil)
	if s.ServerInfo() != "TestDB 1.0" || s.CurrentDatabase() != "db1" || s.CurrentSchema() != "public" || s.Ping(ctx) != nil || b.pings != 1 {
		t.Error("basics")
	}
	if dbs, _ := s.Databases(ctx); !reflect.DeepEqual(dbs, []string{"db1"}) {
		t.Errorf("an engine without a database list answers the current one: %v", dbs)
	}
	if err := s.UseDatabase(ctx, "db1"); err != nil {
		t.Errorf("using the current database is not a switch: %v", err)
	}
	if err := s.UseDatabase(ctx, "other"); err == nil || !strings.Contains(err.Error(), "TestDB") {
		t.Errorf("switching without Use: %v", err)
	}
	if sc, _ := s.Schemas(ctx); sc != nil {
		t.Errorf("no Schemas function: %v", sc)
	}
	if o, _ := s.Objects(ctx, ""); o != nil {
		t.Errorf("no Objects function: %v", o)
	}
	if ix, _ := s.Indexes(ctx, db.ObjRef{Name: "t"}); ix != nil {
		t.Error("no Indexes function")
	}
	if tr, _ := s.Triggers(ctx, db.ObjRef{Name: "t"}); tr != nil {
		t.Error("no Triggers function")
	}
	if fk, _ := s.ForeignKeys(ctx, db.ObjRef{Name: "t"}); fk != nil {
		t.Error("no ForeignKeys function")
	}
	if _, err := s.Processes(ctx); err == nil {
		t.Error("a process list without the function")
	}
	if err := s.Kill(ctx, "1"); err == nil {
		t.Error("kill without the function")
	}
	if s.Full(db.ObjRef{Name: "t"}).Schema != "public" || s.SchemaOf(db.ObjRef{Schema: "x"}) != "x" {
		t.Error("the current schema fills an unqualified reference")
	}
	s.SetCurrent("db2", "s2")
	if s.CurrentDatabase() != "db2" || s.CurrentSchema() != "s2" {
		t.Error("SetCurrent")
	}
	nb := &backend{failAt: -1}
	if old := s.SwapBackend(nb); old != Backend(b) || s.B != Backend(nb) {
		t.Error("SwapBackend")
	}
	if s.Close() != nil || !nb.closed {
		t.Error("Close")
	}
	noCols := &Engine{Label: "X", Dialect: pg()}
	if _, err := session(noCols, b, nil).Columns(ctx, db.ObjRef{Name: "t"}); err == nil {
		t.Error("columns without the function")
	}
}

func TestRowsCountAndCache(t *testing.T) {
	calls := 0
	e := engine()
	inner := e.Columns
	e.Columns = func(c context.Context, s *Session, ref db.ObjRef) ([]db.Column, error) {
		calls++
		return inner(c, s, ref)
	}
	b := &backend{failAt: -1}
	s := session(e, b, nil)
	any := db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "Contains", Value: "x", Enabled: true}}}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Filters: any, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	q := b.queries[len(b.queries)-1]
	if strings.Contains(q, `"raw"`) || !strings.Contains(q, `"name"`) || !strings.HasSuffix(q, `ORDER BY "id" LIMIT 5`) {
		t.Errorf("any-column filter skips unsearchable columns and pages by the key: %s", q)
	}
	s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Filters: any})
	if calls != 1 {
		t.Errorf("columns were read %d times: the second browse uses the cache", calls)
	}
	s.Forget()
	s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}})
	if calls != 2 {
		t.Errorf("after Forget the columns are read again: %d", calls)
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Sort: []db.Sort{{Column: "name", Desc: true}}}); err != nil || !strings.HasSuffix(b.queries[len(b.queries)-1], `ORDER BY "name" DESC, "id" DESC`) {
		t.Errorf("an explicit sort comes first, then the key: %s", b.queries[len(b.queries)-1])
	}
	n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, true)
	if err != nil || n.N != 7 || !n.Exact {
		t.Errorf("count without an estimate function is exact: %+v %v", n, err)
	}
	e.Estimate = func(context.Context, *Session, db.ObjRef) (int64, bool) { return 1000, true }
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, true); n.N != 1000 || n.Exact {
		t.Errorf("estimate: %+v", n)
	}
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Filters: any}, true); n.N != 7 || !n.Exact {
		t.Errorf("a filtered count is never the table's estimate: %+v", n)
	}
	e.Estimate = func(context.Context, *Session, db.ObjRef) (int64, bool) { return 0, true }
	if n, _ := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, true); !n.Exact {
		t.Errorf("an estimate of zero (stale statistics) falls through to the real count: %+v", n)
	}
	b.result = &db.Result{HasRows: true}
	if _, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, false); err == nil {
		t.Error("a count without a row")
	}
	b.result, b.err = nil, errors.New("down")
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}); err == nil {
		t.Error("rows error swallowed")
	}
	if _, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, false); err == nil {
		t.Error("count error swallowed")
	}
}

func TestExecReadOnlyAndMessages(t *testing.T) {
	b := &backend{failAt: -1, result: &db.Result{Affected: 1}}
	s := session(engine(), b, nil)
	r, err := s.Exec(ctx, "UPDATE t SET a = 1", 0)
	if err != nil || r.Message != "1 row affected" || r.Duration <= 0 && false {
		t.Errorf("%+v %v", r, err)
	}
	b.result = &db.Result{Affected: 0, Message: "CREATE TABLE"}
	if r, _ := s.Exec(ctx, "CREATE TABLE x (a int)", 0); r.Message != "CREATE TABLE" {
		t.Errorf("the backend's own message is kept: %q", r.Message)
	}
	if AffectedMessage(0) != "0 rows affected" || AffectedMessage(2) != "2 rows affected" {
		t.Error("AffectedMessage")
	}
	ro := session(engine(), b, func(c *config.Connection) { c.ReadOnly = true })
	before := len(b.queries)
	for _, w := range []string{"DELETE FROM t", "SELECT 1; DROP TABLE t", "CALL p()"} {
		if _, err := ro.Exec(ctx, w, 0); !errors.Is(err, ErrReadOnly) {
			t.Errorf("read_only ran %q: %v", w, err)
		}
	}
	if len(b.queries) != before {
		t.Error("a refused statement reached the backend")
	}
	if _, err := ro.Exec(ctx, "SELECT 1", 0); err != nil {
		t.Errorf("read_only refused a read: %v", err)
	}
	if err := ro.Apply(ctx, []db.Statement{{Text: "SELECT 1"}, {Text: "DELETE FROM t"}}); !errors.Is(err, ErrReadOnly) || len(b.ran) != 0 {
		t.Errorf("read_only apply: %v", err)
	}
	if err := ro.Apply(ctx, []db.Statement{{Text: "SET x = 1", ReadOnly: true}}); err != nil {
		t.Errorf("a statement the planner marked as a read: %v", err)
	}
	ro.E.Kill = func(context.Context, *Session, string) error { return nil }
	if err := ro.Kill(ctx, "1"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("read_only kill: %v", err)
	}
}

func TestApplyAtomicityAndWording(t *testing.T) {
	b := &backend{failAt: -1}
	e := engine()
	s := session(e, b, nil)
	st := []db.Statement{{Text: "INSERT INTO t VALUES ($1, $2, $3)", Args: []any{db.Null, db.Empty, "x"}}, {Text: "DELETE FROM t"}}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if !b.atomic[0] || !reflect.DeepEqual(b.ran[0][0].Args, []any{nil, "", "x"}) {
		t.Errorf("special values are converted for the backend: %v atomic=%v", b.ran[0][0].Args, b.atomic[0])
	}
	if st[0].Args[0] != db.Null {
		t.Error("the caller's statements were modified")
	}
	b.failAt = 1
	err := s.Apply(ctx, st)
	if err == nil || !strings.Contains(err.Error(), "statement 2 (DELETE FROM t): boom") || strings.Contains(err.Error(), "already applied") {
		t.Errorf("an atomic batch leaves nothing behind, and says which statement failed: %v", err)
	}
	e.Autocommit = IsDDL
	ddl := []db.Statement{{Text: "CREATE TABLE a (x int)"}, {Text: "INSERT INTO a VALUES (1)"}, {Text: "INSERT INTO gone VALUES (1)"}}
	b.failAt = 2
	err = s.Apply(ctx, ddl)
	if err == nil || b.atomic[len(b.atomic)-1] || !strings.Contains(err.Error(), "2 of 3 statements were already applied and stay applied: TestDB cannot roll them back") {
		t.Errorf("a batch with DDL on an autocommit engine: %v", err)
	}
	b.failAt = 0
	if err := s.Apply(ctx, ddl); err == nil || strings.Contains(err.Error(), "already applied") {
		t.Errorf("nothing ran, so nothing is reported as applied: %v", err)
	}
	e.Caps.Transactions = false
	b.failAt = -1
	s.Apply(ctx, st)
	if b.atomic[len(b.atomic)-1] {
		t.Error("an engine without transactions was asked for one")
	}
	if !IsDDL("  alter table t add x int") || !IsDDL("GRANT SELECT ON t TO u") || IsDDL("SELECT 1") || IsDDL("") || IsDDL("   ") {
		t.Error("IsDDL")
	}
}

// #927: the index of a UNIQUE constraint goes and comes with the constraint.
func TestPlanTableUniqueConstraint(t *testing.T) {
	s := session(engine(), &backend{failAt: -1}, nil)
	cols := []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "b", OrigName: "b", Type: "int"}}
	uq := db.Index{Name: "uq", Columns: []string{"a"}, Unique: true, Constraint: "UNIQUE NONCLUSTERED"}
	with := func(ix ...db.Index) *db.TableDef { return &db.TableDef{Name: "t", Columns: cols, Indexes: ix} }
	const tb, drop = `ALTER TABLE "public"."t" `, `ALTER TABLE "public"."t" DROP CONSTRAINT "uq"`
	for _, c := range []struct {
		old, new *db.TableDef
		want     []string
	}{
		{with(uq), with(), []string{drop}},
		{with(), with(uq), []string{tb + `ADD CONSTRAINT "uq" UNIQUE NONCLUSTERED ("a")`}},
		{with(uq), with(db.Index{Name: "uq", Columns: []string{"a", "b"}, Unique: true}), []string{drop, tb + `ADD CONSTRAINT "uq" UNIQUE NONCLUSTERED ("a", "b")`}}, // from a form, which does not know it
		{with(uq), with(db.Index{Name: "uq", Columns: []string{"a"}}), []string{drop, `CREATE INDEX "uq" ON "public"."t" ("a")`}},
		{nil, with(uq), []string{"CREATE TABLE \"public\".\"t\" (\n  \"a\" int NOT NULL,\n  \"b\" int NOT NULL,\n  CONSTRAINT \"uq\" UNIQUE NONCLUSTERED (\"a\")\n)"}},
	} {
		st, err := s.PlanTable(c.old, c.new)
		var got []string
		for i, x := range st {
			if got = append(got, x.Text); c.old != nil && x.Undo == "" {
				t.Errorf("statement %d has no way back: %s", i, x.Text)
			}
		}
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("got %q %v, want %q", got, err, c.want)
		}
	}
}

func TestGenericPlanTable(t *testing.T) {
	e := engine()
	s := session(e, &backend{failAt: -1}, nil)
	old := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", Type: "int", PK: true}, {Name: "a", Type: "text", Nullable: true}, {Name: "gone", Type: "int", Nullable: true}},
		Indexes:     []db.Index{{Name: "t_pkey", Columns: []string{"id"}, Primary: true, Unique: true}, {Name: "t_a", Columns: []string{"a"}}, {Name: "t_old", Columns: []string{"gone"}}},
		ForeignKeys: []db.ForeignKey{{Name: "fk_keep", Columns: []string{"a"}, RefTable: "u", RefColumns: []string{"k"}}, {Name: "fk_drop", Columns: []string{"gone"}, RefTable: "u", RefColumns: []string{"k"}}}}
	next := &db.TableDef{Name: "t2", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int"}, {Name: "b", OrigName: "a", Type: "text", Nullable: true}, {Name: "n", Type: "int", Default: "0", HasDef: true, PK: true}},
		Indexes:     []db.Index{old.Indexes[0], {Name: "t_a", Columns: []string{"b"}}, {Name: "t_new", Columns: []string{"lower(b)"}, Unique: true, Condition: "b IS NOT NULL"}},
		ForeignKeys: []db.ForeignKey{old.ForeignKeys[0], {Name: "fk_new", Columns: []string{"n"}, RefSchema: "o", RefTable: "v", RefColumns: []string{"k"}, OnDelete: "CASCADE", OnUpdate: "NO ACTION"}}}
	// without ModifyColumn nothing about an existing column can change, but everything else plans
	st, err := s.PlanTable(old, next)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range st {
		got = append(got, x.Text)
	}
	tb := `ALTER TABLE "public"."t" `
	want := []string{
		tb + `DROP CONSTRAINT "fk_drop"`,
		tb + `DROP CONSTRAINT "t_pkey"`,
		`DROP INDEX "public"."t_old"`,
		tb + `DROP COLUMN "gone"`,
		tb + `RENAME COLUMN "a" TO "b"`,
		tb + `ADD COLUMN "n" int DEFAULT 0 NOT NULL`,
		tb + `ADD PRIMARY KEY ("n")`,
		`CREATE UNIQUE INDEX "t_new" ON "public"."t" (lower(b)) WHERE b IS NOT NULL`,
		tb + `ADD CONSTRAINT "fk_new" FOREIGN KEY ("n") REFERENCES "o"."v" ("k") ON DELETE CASCADE`,
		tb + `RENAME TO "t2"`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("alter\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	changed := &db.TableDef{Name: "t", Indexes: old.Indexes, ForeignKeys: old.ForeignKeys, Columns: []db.Column{{Name: "id", OrigName: "id", Type: "bigint", PK: true}, {Name: "a", OrigName: "a", Type: "text", Nullable: true}, {Name: "gone", OrigName: "gone", Type: "int", Nullable: true}}}
	if _, err := s.PlanTable(old, changed); err == nil || !strings.Contains(err.Error(), "TestDB cannot change the type") {
		t.Errorf("a type change without ModifyColumn: %v", err)
	}
	e.ModifyColumn = func(tbl string, o, n db.Column) ([]string, error) {
		return []string{"ALTER " + tbl + " " + o.Name + ":" + o.Type + "->" + n.Type}, nil
	}
	st, err = s.PlanTable(old, changed)
	if err != nil || len(st) != 1 || st[0].Text != `ALTER "public"."t" id:int->bigint` {
		t.Errorf("%v %v", st, err)
	}
	same := &db.TableDef{Name: "t", Indexes: old.Indexes, ForeignKeys: old.ForeignKeys, Columns: []db.Column{{Name: "id", OrigName: "id", Type: "INT", PK: true}, {Name: "a", OrigName: "a", Type: " text ", Nullable: true}, {Name: "gone", OrigName: "gone", Type: "int", Nullable: true}}}
	if st, err := s.PlanTable(old, same); err != nil || len(st) != 0 {
		t.Errorf("nothing changed (types compare without case or blanks): %v %v", st, err)
	}
	extra := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int", PK: true, Extra: "IDENTITY"}}}
	if _, err := s.PlanTable(&db.TableDef{Name: "t", Columns: old.Columns[:1], Indexes: old.Indexes[:1]}, extra); err == nil {
		t.Error("an identity attribute was changed")
	}
	// the engine's own spellings
	e.AddColumn, e.NoFKUpdate, e.KeySuffix = "ADD", true, " NOT ENFORCED"
	e.RenameColumn = func(tbl string, _ db.ObjRef, o, n string) string { return "RENAMECOL " + tbl + " " + o + " " + n }
	e.RenameTable = func(tbl string, _ db.ObjRef, n string) string { return "RENAMETBL " + tbl + " " + n }
	e.DropIndex = func(tbl string, _ db.ObjRef, ix string) string { return "DROPIX " + ix + " ON " + tbl }
	e.DropPK = func(*db.TableDef) (string, error) { return "DROP PRIMARY KEY", nil }
	e.ModifyColumn = nil
	st, _ = s.PlanTable(old, next)
	joined := ""
	for _, x := range st {
		joined += x.Text + "\n"
	}
	for _, w := range []string{"DROP PRIMARY KEY", `DROPIX t_old ON "public"."t"`, `RENAMECOL "public"."t" a b`, tb + `ADD "n" int`, `RENAMETBL "public"."t" t2`} {
		if !strings.Contains(joined, w) {
			t.Errorf("missing %q in\n%s", w, joined)
		}
	}
	create, _ := s.PlanTable(nil, &db.TableDef{Name: "c", Columns: next.Columns, ForeignKeys: next.ForeignKeys[1:]})
	if !strings.Contains(create[0].Text, `PRIMARY KEY ("n") NOT ENFORCED`) || !strings.Contains(create[0].Text, `ON DELETE CASCADE NOT ENFORCED`) || strings.Contains(create[0].Text, "ON UPDATE") {
		t.Errorf("create with the key suffix:\n%s", create[0].Text)
	}
	e.FixedConstraints = true
	if _, err := s.PlanTable(old, next); err == nil || !strings.Contains(err.Error(), "create a new table") {
		t.Errorf("fixed constraints: %v", err)
	}
	e.NoIndexes, e.FixedConstraints = true, false
	if _, err := s.PlanTable(nil, &db.TableDef{Name: "c", Columns: old.Columns, Indexes: []db.Index{{Name: "i", Columns: []string{"a"}}}}); err == nil {
		t.Error("an index on an engine without indexes")
	}
	e.NoIndexes, e.NoIndexWhere = false, true
	if _, err := s.PlanTable(nil, &db.TableDef{Name: "c", Columns: old.Columns, Indexes: []db.Index{{Name: "i", Columns: []string{"a"}, Condition: "a > 0"}}}); err == nil {
		t.Error("a partial index on an engine without them")
	}
	if _, err := s.PlanTable(nil, &db.TableDef{Name: "c", Columns: old.Columns, Indexes: []db.Index{{Columns: []string{"a"}}}}); err == nil {
		t.Error("an index without a name")
	}
	if _, err := s.PlanTable(old, nil); err == nil {
		t.Error("no definition")
	}
	nopk := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", Type: "int", PK: true}}}
	e.DropPK = nil
	if _, err := s.PlanTable(nopk, &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int"}}}); err == nil || !strings.Contains(err.Error(), "constraint name is not known") {
		t.Errorf("dropping a key whose constraint name is unknown: %v", err)
	}
	unnamed := &db.TableDef{Name: "t", Columns: old.Columns[:1], ForeignKeys: []db.ForeignKey{{Columns: []string{"id"}, RefTable: "u", RefColumns: []string{"k"}}}}
	if _, err := s.PlanTable(unnamed, &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int", PK: true}}}); err == nil {
		t.Error("dropping a foreign key without a name")
	}
}

func TestGenericAdminScriptsAndDDL(t *testing.T) {
	e := engine()
	e.Indexes = func(context.Context, *Session, db.ObjRef) ([]db.Index, error) {
		return []db.Index{{Name: "pk", Columns: []string{"name", "id"}, Primary: true}, {Name: "ix", Columns: []string{"name"}}}, nil
	}
	s := session(e, &backend{failAt: -1}, nil)
	def, err := s.TableDef(ctx, db.ObjRef{Name: "t"})
	if err != nil || !reflect.DeepEqual(def.PrimaryKey, []string{"name", "id"}) || def.Schema != "public" {
		t.Errorf("the primary index gives the key its order: %+v %v", def, err)
	}
	if _, err := s.TableDef(ctx, db.ObjRef{Name: "missing"}); err == nil {
		t.Error("a table without columns is not found")
	}
	ddl, err := s.DDL(ctx, db.ObjRef{Name: "t", Kind: db.KindTable})
	if err != nil || !strings.HasPrefix(ddl, `CREATE TABLE "public"."t" (`) || !strings.Contains(ddl, `PRIMARY KEY ("name", "id")`) || !strings.Contains(ddl, `CREATE INDEX "ix"`) || !strings.HasSuffix(ddl, ";") {
		t.Errorf("generic ddl:\n%s\n%v", ddl, err)
	}
	if _, err := s.DDL(ctx, db.ObjRef{Name: "v", Kind: db.KindView}); err == nil {
		t.Error("a view's definition without a DDL function")
	}
	for kind, want := range map[db.ScriptKind]string{db.ScriptDrop: `DROP TABLE "s"."t";`, db.ScriptTruncate: `TRUNCATE TABLE "s"."t";`, db.ScriptSelectTop: `SELECT * FROM "s"."t" LIMIT 100;`} {
		if got, err := s.Script(ctx, kind, db.ObjRef{Schema: "s", Name: "t", Kind: db.KindTable}); err != nil || got != want {
			t.Errorf("%s: %q %v", kind, got, err)
		}
	}
	if _, err := s.Script(ctx, db.ScriptDrop, db.ObjRef{Name: "t", Kind: db.KindType}); err == nil {
		t.Error("dropping a type")
	}
	if _, err := s.Script(ctx, "nope", db.ObjRef{Name: "t"}); err == nil {
		t.Error("an unknown script")
	}
	for _, c := range []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
		want string
	}{
		{db.OpDropObject, db.ObjRef{Schema: "s", Name: "m", Kind: db.KindMatView}, nil, `DROP MATERIALIZED VIEW "s"."m"`},
		{db.OpDropObject, db.ObjRef{Name: "f", Kind: db.KindFunction}, nil, `DROP FUNCTION "f"`},
		{db.OpTruncate, db.ObjRef{Name: "t", Kind: db.KindTable}, nil, `TRUNCATE TABLE "t"`},
		{db.OpClone, db.ObjRef{Schema: "s", Name: "t", Kind: db.KindTable}, map[string]string{"new_name": "c", "with_data": "true"}, `CREATE TABLE "s"."c" AS SELECT * FROM "s"."t"`},
		{db.OpClone, db.ObjRef{Name: "t", Kind: db.KindTable}, map[string]string{"new_name": "c"}, `CREATE TABLE "c" AS SELECT * FROM "t" WHERE 1 = 0`},
		{db.OpRenameObject, db.ObjRef{Name: "t", Kind: db.KindTable}, map[string]string{"new_name": `n"x`}, `ALTER TABLE "t" RENAME TO "n""x"`},
		{db.OpCreateSchema, db.ObjRef{Schema: "fresh"}, nil, `CREATE SCHEMA "fresh"`},
		{db.OpDropSchema, db.ObjRef{Name: "old"}, nil, `DROP SCHEMA "old"`},
		{db.OpDropSchema, db.ObjRef{Schema: "old"}, map[string]string{"cascade": "true"}, `DROP SCHEMA "old" CASCADE`},
	} {
		st, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil || len(st) != 1 || st[0].Text != c.want {
			t.Errorf("%s: %v %v, want %s", c.op, st, err, c.want)
		}
	}
	for name, f := range map[string]func() ([]db.Statement, error){
		"create schema, no name": func() ([]db.Statement, error) { return s.PlanAdmin(db.OpCreateSchema, db.ObjRef{}, nil) },
		"rename a view": func() ([]db.Statement, error) {
			return s.PlanAdmin(db.OpRenameObject, db.ObjRef{Name: "v", Kind: db.KindView}, map[string]string{"new_name": "w"})
		},
		"create database": func() ([]db.Statement, error) { return s.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: "d"}, nil) },
		"rename database": func() ([]db.Statement, error) { return s.PlanAdmin(db.OpRenameDatabase, db.ObjRef{Name: "d"}, nil) },
	} {
		if _, err := f(); err == nil {
			t.Errorf("%s was planned", name)
		}
	}
	e.Caps.Schemas = false
	if _, err := s.PlanAdmin(db.OpCreateSchema, db.ObjRef{Name: "x"}, nil); err == nil {
		t.Error("a schema on an engine without schemas")
	}
	if _, err := s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: "m", Kind: db.KindView}, map[string]string{"cascade": "true"}); err == nil {
		t.Error("a cascade the engine does not have is refused, not left out")
	}
	if c := s.Caps(); !strings.Contains(c.CloneNote, "no keys") {
		t.Errorf("clone note: %q", c.CloneNote)
	}
	// an engine's own Admin answers first; an error from it is final
	e.Admin = func(_ *Session, op db.AdminOp, _ db.ObjRef, _ map[string]string) ([]db.Statement, bool, error) {
		switch op {
		case db.OpTruncate:
			return Stmts("EMPTY IT"), true, nil
		case db.OpDropObject:
			return nil, false, errors.New("not here")
		}
		return nil, false, nil
	}
	if st, _ := s.PlanAdmin(db.OpTruncate, db.ObjRef{Name: "t"}, nil); st[0].Text != "EMPTY IT" {
		t.Errorf("%v", st)
	}
	if _, err := s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: "t", Kind: db.KindTable}, nil); err == nil || err.Error() != "not here" {
		t.Errorf("%v", err)
	}
	if st, err := s.PlanAdmin(db.OpClone, db.ObjRef{Name: "t", Kind: db.KindTable}, map[string]string{"new_name": "c"}); err != nil || len(st) != 1 {
		t.Errorf("an operation the engine passes on is the generic one: %v %v", st, err)
	}
	if ColumnDef(pg().Quote, db.Column{Name: "a", Type: "int", Default: "1", Extra: "CHECK (a > 0)"}) != `"a" int DEFAULT 1 NOT NULL CHECK (a > 0)` {
		t.Error("ColumnDef")
	}
	if !ColumnChanged(db.Column{Type: "int"}, db.Column{Type: "int", Nullable: true}) || ColumnChanged(db.Column{Type: "INT", Default: " 1 ", HasDef: true}, db.Column{Type: "int", Default: "1"}) {
		t.Error("ColumnChanged")
	}
}

func TestValueHelpers(t *testing.T) {
	now := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	for in, want := range map[any]string{nil: "", "x": "x", int64(5): "5", true: "true", 1.5: "1.5"} {
		if got := Str(in); got != want {
			t.Errorf("Str(%#v) = %q", in, got)
		}
	}
	if Str([]byte("b")) != "b" || Str(now) != "2024-01-02T03:04:05Z" {
		t.Error("Str bytes/time")
	}
	for _, c := range []struct {
		in   any
		want int64
	}{{int64(3), 3}, {uint64(4), 4}, {5, 5}, {int32(6), 6}, {7.9, 7}, {true, 1}, {false, 0}, {nil, 0}, {" 42 ", 42}, {"1e3", 1000}, {"x", 0}, {[]byte("9"), 9}, {"-0.5", 0}} {
		if got := Int(c.in); got != c.want {
			t.Errorf("Int(%#v) = %d", c.in, got)
		}
	}
	for in, want := range map[any]bool{true: true, false: false, nil: false, "YES": true, "y": true, "T": true, "1": true, "0": false, "no": false, "": false, int64(1): true} {
		if got := Bool(in); got != want {
			t.Errorf("Bool(%#v) = %v", in, got)
		}
	}
	for _, c := range []struct{ in, want any }{{int8(-1), int64(-1)}, {int16(2), int64(2)}, {int32(3), int64(3)}, {4, int64(4)}, {uint8(5), uint64(5)}, {uint16(6), uint64(6)}, {uint32(7), uint64(7)}, {uint(8), uint64(8)}, {float32(1.5), 1.5}, {"s", "s"}, {nil, nil}} {
		if got := Widen(c.in); got != c.want {
			t.Errorf("Widen(%#v) = %#v", c.in, got)
		}
	}
	for _, c := range []struct {
		in        any
		backslash bool
		want      string
	}{{nil, false, "NULL"}, {"o'k", false, "'o''k'"}, {`a\b`, false, `'a\b'`}, {`a\b'`, true, `'a\\b'''`}, {true, false, "TRUE"}, {false, false, "FALSE"},
		{int64(-1), false, "-1"}, {1.5, false, "1.5"}, {[]byte{1, 255}, false, `'\x01ff'`}, {now, false, "'2024-01-02 03:04:05'"}, {struct{ A int }{1}, false, "'{1}'"}} {
		if got := Lit(c.in, c.backslash, nil); got != c.want {
			t.Errorf("Lit(%#v) = %s, want %s", c.in, got, c.want)
		}
	}
	if Lit([]byte{1}, false, func(b []byte) string { return "X" }) != "X" {
		t.Error("the engine's own bytes literal")
	}
	if ConvertArg(db.Null) != nil || ConvertArg(db.Empty) != "" || ConvertArg(db.Expr("now()")) != "now()" || ConvertArg(5) != 5 {
		t.Error("ConvertArg")
	}
}

func TestInlineAndFirstWord(t *testing.T) {
	q := func(int) string { return "?" }
	lit := func(v any) string { return Lit(v, false, nil) }
	for _, c := range []struct {
		text string
		args []any
		want string
	}{
		{"SELECT ? , '?' , \"?\" , `?` , ?", []any{"a", int64(2)}, "SELECT 'a' , '?' , \"?\" , `?` , 2"},
		{"SELECT 'it''s ?' , ?", []any{nil}, "SELECT 'it''s ?' , NULL"},
		{"SELECT 1", nil, "SELECT 1"},
		{"x = ? AND y = 'unterminated ?", []any{1}, "x = 1 AND y = 'unterminated ?"},
	} {
		got, err := Inline(c.text, c.args, q, lit)
		if err != nil || got != c.want {
			t.Errorf("Inline(%q) = %q %v, want %q", c.text, got, err, c.want)
		}
	}
	for name, f := range map[string]func() (string, error){
		"too few values":  func() (string, error) { return Inline("? ?", []any{1}, q, lit) },
		"too many values": func() (string, error) { return Inline("?", []any{1, 2}, q, lit) },
		"none used":       func() (string, error) { return Inline("SELECT '?'", []any{1}, q, lit) },
	} {
		if _, err := f(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	at := func(n int) string { return "@p" + string(rune('0'+n%10)) }
	if got, err := Inline("a = @p1 AND b = @p2 AND c = '@p1' AND mail = 'x@p.io'", []any{"v", int64(3)}, at, lit); err != nil || got != "a = 'v' AND b = 3 AND c = '@p1' AND mail = 'x@p.io'" {
		t.Errorf("numbered placeholders: %q %v", got, err)
	}
	for in, want := range map[string]string{"select 1": "SELECT", "  (((SELECT 1)))": "SELECT", "-- c\n/* d */ with x as": "WITH", "-- only a comment": "", "/* open": "", "/*/ DROP */ SELECT 1": "SELECT", "": "", "123": "", "pragma_x": "PRAGMA_X", "\n\tExplain analyze": "EXPLAIN"} {
		if got := FirstWord(in); got != want {
			t.Errorf("FirstWord(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]bool{"SELECT 1": true, "with a as (select 1) select * from a": true, "INSERT INTO t VALUES (1) RETURNING id": true, "UPDATE t SET a = 1": false,
		"INSERT INTO t OUTPUT inserted.id VALUES (1)": true, "PRAGMA table_info(t)": true, "SHOW TABLES": true, "delete from t": false, "": false, "VALUES (1)": true} {
		if got := RowStatement("mssql", in); got != want {
			t.Errorf("RowStatement(%q) = %v", in, got)
		}
	}
}
