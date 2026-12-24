package postgres

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// testURL is the server the integration tests use: the compose one unless MANYDB_TEST_URL_POSTGRES names another.
func testURL() string {
	if url := os.Getenv("MANYDB_TEST_URL_POSTGRES"); url != "" {
		return url
	}
	return "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
}

func openTest(t *testing.T, bootstrap ...string) db.Session {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	c, err := config.ParseURL(testURL())
	if err != nil {
		t.Fatal(err)
	}
	c.Bootstrap = bootstrap
	d, err := db.Lookup("postgres")
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tempName() string { return fmt.Sprintf("manydb_test_%06d", rand.Intn(1000000)) }

// must panics on error, which fails the running test (cleanups still run).
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func has[T comparable](xs []T, x T) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func TestIntegrationMetadata(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.ServerInfo(), "PostgreSQL 1") {
		t.Errorf("server info %q", s.ServerInfo())
	}
	if dbs := must(s.Databases(ctx)); !has(dbs, "manydb") {
		t.Errorf("databases %v", dbs)
	}
	if s.CurrentDatabase() != "manydb" || s.CurrentSchema() != "public" {
		t.Errorf("current %s.%s", s.CurrentDatabase(), s.CurrentSchema())
	}
	schemas := must(s.Schemas(ctx))
	if !has(schemas, "public") || !has(schemas, "app") || has(schemas, "pg_catalog") || has(schemas, "information_schema") {
		t.Errorf("schemas %v", schemas)
	}
	if own := must(db.SystemSchemas(ctx, s)); !slices.Equal(own, []string{"information_schema", "pg_catalog"}) {
		t.Errorf("system schemas %v", own)
	}
	if !slices.ContainsFunc(must(s.Objects(ctx, "pg_catalog")), func(o db.Object) bool { return o.Name == "pg_class" && o.Kind == db.KindTable }) {
		t.Error("pg_catalog lists no pg_class")
	}

	objs := must(s.Objects(ctx, "public"))
	byName := map[string]db.Object{}
	for _, o := range objs {
		byName[o.Name] = o
	}
	for name, kind := range map[string]db.Kind{"customers": db.KindTable, "orders": db.KindTable, "no_pk": db.KindTable, "audit_log": db.KindTable,
		"paid_orders": db.KindView, "order_totals": db.KindMatView, "ticket_seq": db.KindSequence,
		"customer_order_count": db.KindFunction, "touch_audit": db.KindProcedure} {
		if o, ok := byName[name]; !ok || o.Kind != kind || o.Schema != "public" {
			t.Errorf("object %s: %+v", name, o)
		}
	}
	if d := byName["customer_order_count"].Detail; !strings.Contains(d, "p_customer_id integer") {
		t.Errorf("function detail %q", d)
	}
	if app := must(s.Objects(ctx, "app")); len(app) != 1 || app[0].Name != "settings" {
		t.Errorf("app objects %+v", app)
	}
	if sys := must(s.Objects(ctx, "pg_catalog")); len(sys) < 50 {
		t.Errorf("pg_catalog objects by name: %d", len(sys))
	}

	cols := must(s.Columns(ctx, db.ObjRef{Name: "customers", Kind: db.KindTable}))
	if len(cols) != 7 || cols[0].Name != "id" || !cols[0].PK || cols[0].Nullable || cols[0].Extra != "serial" || !strings.HasPrefix(cols[0].Default, "nextval(") {
		t.Errorf("customers id: %+v", cols[0])
	}
	if c := cols[4]; c.Name != "balance" || c.Type != "numeric(10,2)" || c.Default != "0" || !c.Nullable {
		t.Errorf("balance %+v", c)
	}
	oc := must(s.Columns(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	if oc[1].FK == nil || oc[1].FK.RefTable != "customers" {
		t.Errorf("orders.customer_id fk: %+v", oc[1])
	}
	if vc := must(s.Columns(ctx, db.ObjRef{Name: "order_totals", Kind: db.KindMatView})); len(vc) != 2 {
		t.Errorf("matview columns %+v", vc)
	}

	idx := must(s.Indexes(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	m := map[string]db.Index{}
	for _, ix := range idx {
		m[ix.Name] = ix
	}
	if ix := m["orders_status_idx"]; ix.Algorithm != "btree" || len(ix.Columns) != 1 || ix.Columns[0] != "status" || ix.Unique {
		t.Errorf("orders_status_idx %+v", ix)
	}
	if ix := m["orders_pkey"]; !ix.Primary || !ix.Unique {
		t.Errorf("orders_pkey %+v", ix)
	}
	if ix := must(s.Indexes(ctx, db.ObjRef{Name: "customers"})); len(ix) != 2 {
		t.Errorf("customers indexes %+v", ix)
	}

	tr := must(s.Triggers(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	if len(tr) != 1 || tr[0].Name != "orders_audit" || tr[0].Timing != "AFTER" || tr[0].Event != "INSERT" || !strings.Contains(tr[0].Statement, "log_order()") {
		t.Errorf("triggers %+v", tr)
	}
	fks := must(s.ForeignKeys(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	if len(fks) != 1 || fks[0].RefTable != "customers" || fks[0].RefSchema != "public" || fks[0].Columns[0] != "customer_id" || fks[0].RefColumns[0] != "id" ||
		fks[0].OnDelete != "CASCADE" || fks[0].OnUpdate != "CASCADE" {
		t.Errorf("fks %+v", fks)
	}

	ddl := func(name string, k db.Kind, want ...string) {
		t.Helper()
		out := must(s.DDL(ctx, db.ObjRef{Name: name, Kind: k}))
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("DDL %s missing %q:\n%s", name, w, out)
			}
		}
	}
	ddl("orders", db.KindTable, `CREATE TABLE "public"."orders"`, `"id" integer DEFAULT nextval('public.orders_id_seq'::regclass) NOT NULL`, `"total" numeric(10,2) NOT NULL`, "PRIMARY KEY (id)",
		"FOREIGN KEY (customer_id) REFERENCES public.customers(id) ON UPDATE CASCADE ON DELETE CASCADE", "CREATE INDEX orders_status_idx ON public.orders USING btree (status);")
	ddl("customers", db.KindTable, "UNIQUE (email)")
	ddl("paid_orders", db.KindView, `CREATE OR REPLACE VIEW "public"."paid_orders" AS`, "status = 'paid'")
	ddl("order_totals", db.KindMatView, "CREATE MATERIALIZED VIEW", "sum(total)")
	ddl("customer_order_count", db.KindFunction, "CREATE OR REPLACE FUNCTION public.customer_order_count(p_customer_id integer)")
	ddl("touch_audit", db.KindProcedure, "CREATE OR REPLACE PROCEDURE public.touch_audit(IN p text)")
	ddl("ticket_seq", db.KindSequence, `CREATE SEQUENCE "public"."ticket_seq"`)

	for kind, want := range map[db.ScriptKind]string{db.ScriptDrop: `DROP TABLE "public"."customers";`, db.ScriptTruncate: `TRUNCATE TABLE "public"."customers";`,
		db.ScriptSelectTop: `SELECT * FROM "public"."customers" LIMIT 100;`} {
		if got := must(s.Script(ctx, kind, db.ObjRef{Name: "customers", Kind: db.KindTable})); got != want {
			t.Errorf("script %s: %q", kind, got)
		}
	}
	if got := must(s.Script(ctx, db.ScriptCreate, db.ObjRef{Schema: "app", Name: "settings", Kind: db.KindTable})); !strings.Contains(got, `CREATE TABLE "app"."settings"`) {
		t.Errorf("create script %s", got)
	}
}

func TestIntegrationRows(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	cust := db.ObjRef{Name: "customers", Kind: db.KindTable}

	res := must(s.Rows(ctx, db.RowQuery{ObjRef: cust, Sort: []db.Sort{{Column: "id", Desc: true}}, Limit: 2, Offset: 1}))
	if len(res.Rows) != 2 || res.Rows[0][0] != int64(2) || res.Rows[1][0] != int64(1) || res.Columns[0].Type != "int4" {
		t.Errorf("rows %+v cols %+v", res.Rows, res.Columns)
	}
	// types: numeric stays a string, timestamptz is text with its offset, jsonb is text, NULL is nil
	r := res.Rows[1]
	if r[4] != "120.50" || r[6] != `{"tags": ["a", "b"], "tier": "gold"}` {
		t.Errorf("row 1: %#v", r)
	}
	if v, ok := r[5].(string); !ok || !strings.Contains(v, "+") {
		t.Errorf("created_at %#v", r[5])
	}
	if res.Rows[0][2] != "bob@example.com" || res.Rows[0][3] != nil || res.Rows[0][6] != nil {
		t.Errorf("row 2: %#v", res.Rows[0])
	}

	flt := func(f db.Filter) *db.Result {
		f.Enabled = true
		return must(s.Rows(ctx, db.RowQuery{ObjRef: cust, Filters: db.FilterSet{Filters: []db.Filter{f}}, Sort: []db.Sort{{Column: "id"}}}))
	}
	if r := flt(db.Filter{Column: "id", Op: "=", Value: "2"}); len(r.Rows) != 1 || r.Rows[0][1] != "Bob O'Neil" {
		t.Errorf("id = '2': %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: "name", Op: "Contains", Value: "100%_"}); len(r.Rows) != 1 || r.Rows[0][0] != int64(3) {
		t.Errorf("contains with wildcards: %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: "name", Op: "Contains", Value: "o'n"}); len(r.Rows) != 1 {
		t.Errorf("contains quote: %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: db.AnyColumn, Op: "Contains", Value: "VIP"}); len(r.Rows) != 1 || r.Rows[0][0] != int64(1) {
		t.Errorf("any column: %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: "id", Op: "IN", Value: "1, 3"}); len(r.Rows) != 2 {
		t.Errorf("IN: %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: "balance", Op: "BETWEEN", Value: "1 AND 200"}); len(r.Rows) != 2 {
		t.Errorf("BETWEEN: %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: "email", Op: "IS NULL"}); len(r.Rows) != 1 {
		t.Errorf("IS NULL: %+v", r.Rows)
	}
	if r := flt(db.Filter{Column: db.RawColumn, Value: "balance > 100"}); len(r.Rows) != 1 {
		t.Errorf("raw: %+v", r.Rows)
	}

	n := must(s.Count(ctx, db.RowQuery{ObjRef: cust}, false))
	if n.N != 3 || !n.Exact {
		t.Errorf("exact %+v", n)
	}
	est := must(s.Count(ctx, db.RowQuery{ObjRef: cust}, true))
	if est.N < 0 || (!est.Exact && est.N != 3 && est.N != 0) { // never analyzed -> exact; analyzed -> catalog
		t.Errorf("estimate %+v", est)
	}
	f := db.FilterSet{Filters: []db.Filter{{Column: "id", Op: ">", Value: "1", Enabled: true}}}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: cust, Filters: f}, true)); n.N != 2 || !n.Exact {
		t.Errorf("filtered estimate must be exact: %+v", n)
	}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "paid_orders", Kind: db.KindView}}, true)); n.N != 2 || !n.Exact {
		t.Errorf("view count %+v", n)
	}
}

func TestIntegrationExec(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	res := must(s.Exec(ctx, "SELECT generate_series(1, 5) AS n", 3))
	if !res.HasRows || len(res.Rows) != 3 || !res.Truncated || res.Columns[0].Name != "n" || res.Columns[0].Type != "int4" {
		t.Errorf("limit: %+v", res)
	}
	res = must(s.Exec(ctx, "SELECT generate_series(1, 3)", 3))
	if len(res.Rows) != 3 || res.Truncated {
		t.Errorf("exact limit: %+v", res)
	}
	// connection must still be healthy after a truncated read
	for i := 0; i < 6; i++ {
		must(s.Exec(ctx, "SELECT 1", 0))
	}

	res = must(s.Exec(ctx, `SELECT 1::int2, 2::int8, 1.50::numeric, 'x'::text, true, NULL, '\x6869'::bytea, '2024-01-02'::date, now(), '{"a":1}'::json, ARRAY[1,2], gen_random_uuid(), 1.5::float4`, 0))
	r := res.Rows[0]
	if r[0] != int64(1) || r[1] != int64(2) || r[2] != "1.50" || r[3] != "x" || r[4] != true || r[5] != nil || string(r[6].([]byte)) != "hi" || r[9] != `{"a":1}` || r[10] != "{1,2}" || r[12] != 1.5 {
		t.Errorf("values: %#v", r)
	}
	if r[7] != db.Day(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("date %#v", r[7])
	}
	if _, ok := r[8].(string); !ok {
		t.Errorf("timestamptz %T", r[8])
	}
	if res.Columns[4].Type != "bool" || res.Columns[2].Type != "numeric" || res.Columns[11].Type != "uuid" {
		t.Errorf("types %+v", res.Columns)
	}

	name := tempName()
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name, 0) })
	if res = must(s.Exec(ctx, "CREATE TABLE "+name+" (a int)", 0)); res.HasRows || res.Message != "CREATE TABLE" {
		t.Errorf("create: %+v", res)
	}
	if res = must(s.Exec(ctx, "INSERT INTO "+name+" SELECT generate_series(1,3)", 0)); res.HasRows || res.Affected != 3 || res.Message != "3 rows affected" {
		t.Errorf("insert: %+v", res)
	}
	if res = must(s.Exec(ctx, "DELETE FROM "+name+" WHERE a = 1", 0)); res.Message != "1 row affected" {
		t.Errorf("delete: %+v", res)
	}
	if res = must(s.Exec(ctx, "DO $$ BEGIN RAISE NOTICE 'hello %', 42; END $$", 0)); !strings.Contains(res.Message, "NOTICE: hello 42") {
		t.Errorf("notice: %+v", res)
	}
	if _, err := s.Exec(ctx, "SELECT * FROM no_such_table", 0); err == nil || !strings.Contains(err.Error(), "no_such_table") {
		t.Errorf("error: %v", err)
	}
	res = must(s.Exec(ctx, "SELECT 'a'::text AS x", 0))
	if res.Duration <= 0 {
		t.Error("duration not set")
	}
}

func TestIntegrationCancel(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err := s.Exec(ctx, "SELECT pg_sleep(5)", 0)
	if el := time.Since(start); err == nil || !errors.Is(err, context.Canceled) || el > 1500*time.Millisecond {
		t.Errorf("cancel: err=%v after %v", err, el)
	}
	// the pool recovers
	for i := 0; i < 6; i++ {
		must(s.Exec(context.Background(), "SELECT 1", 0))
	}
	// metadata works while a long query runs
	lctx, lcancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := s.Exec(lctx, "SELECT pg_sleep(5)", 0); done <- err }()
	time.Sleep(200 * time.Millisecond)
	st := time.Now()
	must(s.Objects(context.Background(), "public"))
	if time.Since(st) > time.Second {
		t.Error("metadata blocked by running query")
	}
	pl, ok := s.(db.ProcessLister)
	if !ok {
		t.Fatal("no ProcessLister")
	}
	var pid string
	for _, p := range must(pl.Processes(context.Background())) {
		if strings.Contains(p.Query, "pg_sleep(5)") {
			pid = p.ID
			if p.User != "manydb" || p.DB != "manydb" || p.State != "active" || p.Elapsed <= 0 {
				t.Errorf("process %+v", p)
			}
		}
	}
	if pid == "" {
		t.Fatal("running query not in process list")
	}
	if err := pl.Kill(context.Background(), pid); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "canceling statement") {
			t.Errorf("killed query: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("kill did not stop the query")
	}
	lcancel()
}

// A date is shown as the day alone, a timestamp at midnight keeps its time, and both find their row again as a key.
func TestIntegrationDateKeys(t *testing.T) {
	s, ctx, name := openTest(t), context.Background(), tempName()
	run := func(sql string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, sql, 0)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	run("CREATE TABLE " + name + " (d date, ts timestamp, note text, PRIMARY KEY (d, ts))")
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE "+name, 0) })
	run("INSERT INTO " + name + " VALUES ('2020-01-02', '2020-01-02', ''), ('0044-03-15 BC', '2020-01-02 03:04:05', ''), ('infinity', '2020-01-02', ''), ('infinity', '0044-03-15 01:02:03 BC', '')")
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: name, Kind: db.KindTable}, Sort: []db.Sort{{Column: "d"}, {Column: "ts", Desc: true}}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range r.Rows {
		got = append(got, db.FormatValue(row[0])+" | "+db.FormatValue(row[1]))
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Name: name, Kind: db.KindTable}, Key: []db.KeyVal{{Col: "d", Val: row[0]}, {Col: "ts", Val: row[1]}}, Set: []db.KeyVal{{Col: "note", Val: "found"}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%v: %v", row, err)
		}
	}
	if want := []string{"0044-03-15 BC | 2020-01-02 03:04:05", "2020-01-02 | 2020-01-02 00:00:00", "infinity | 2020-01-02 00:00:00", "infinity | 0044-03-15 01:02:03 BC"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if n := run("SELECT count(*) FROM " + name + " WHERE note = 'found'").Rows[0][0]; n != int64(4) {
		t.Errorf("%v of 4 rows were found by their key", n)
	}
}

func TestIntegrationApplyAndTable(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	name := tempName()
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	t.Cleanup(func() {
		for _, n := range []string{name, name + "_c", name + "_r"} {
			s.Exec(context.Background(), "DROP TABLE IF EXISTS "+n+" CASCADE", 0)
		}
	})
	apply := func(sts []db.Statement, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, sts); err != nil {
			t.Fatalf("%v\n%v", err, sts)
		}
	}

	apply(s.PlanTable(nil, &db.TableDef{Name: name,
		Columns: []db.Column{{Name: "id", Type: "integer", Extra: "GENERATED ALWAYS AS IDENTITY"}, {Name: "label", Type: "text", Nullable: true}, {Name: "day", Type: "date", Nullable: true},
			{Name: "amount", Type: "numeric(10,2)", Nullable: true, Default: "0", HasDef: true}},
		PrimaryKey:  []string{"id"},
		Indexes:     []db.Index{{Name: name + "_label_idx", Columns: []string{"label"}, Algorithm: "btree"}},
		ForeignKeys: []db.ForeignKey{{Name: name + "_fk", Columns: []string{"id"}, RefTable: "customers", RefColumns: []string{"id"}, OnDelete: "CASCADE"}}}))
	cols := must(s.Columns(ctx, ref))
	if len(cols) != 4 || cols[0].Extra != "GENERATED ALWAYS AS IDENTITY" || !cols[0].PK || cols[3].Default != "0" {
		t.Errorf("created columns %+v", cols)
	}
	if ix := must(s.Indexes(ctx, ref)); len(ix) != 2 {
		t.Errorf("created indexes %+v", ix)
	}

	// Plan + Apply: string args against typed columns (int key, date), Expr, Default, NULL.
	apply(s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: db.Default}, {Col: "label", Val: "it's"}, {Col: "day", Val: "2024-01-02"}, {Col: "amount", Val: db.Default}}}}))
	// the identity table's FK needs customer 1, which exists; key tests use a table without identity below
	apply(s.PlanTable(nil, &db.TableDef{Name: name + "_c", Columns: []db.Column{{Name: "id", Type: "integer"}, {Name: "label", Type: "text", Nullable: true}, {Name: "day", Type: "date", Nullable: true}, {Name: "ts", Type: "timestamptz", Nullable: true}}, PrimaryKey: []string{"id"}}))
	cref := db.ObjRef{Name: name + "_c", Kind: db.KindTable}
	apply(s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: cref, Set: []db.KeyVal{{Col: "id", Val: "7"}, {Col: "label", Val: "it's"}, {Col: "day", Val: "2024-01-02"}, {Col: "ts", Val: db.Expr("now()")}}},
		{Kind: db.Insert, ObjRef: cref, Set: []db.KeyVal{{Col: "id", Val: "8"}, {Col: "label", Val: db.Null}}},
		{Kind: db.Insert, ObjRef: cref, Set: []db.KeyVal{{Col: "id", Val: "9"}, {Col: "label", Val: db.Empty}}},
	}))
	apply(s.Plan([]db.Change{{Kind: db.Update, ObjRef: cref, Key: []db.KeyVal{{Col: "id", Val: "7"}}, Set: []db.KeyVal{{Col: "day", Val: "2025-03-04"}, {Col: "label", Val: "upd"}}}}))
	res := must(s.Rows(ctx, db.RowQuery{ObjRef: cref, Sort: []db.Sort{{Column: "id"}}}))
	if len(res.Rows) != 3 || res.Rows[0][1] != "upd" || db.FormatValue(res.Rows[0][2]) != "2025-03-04" || res.Rows[1][1] != nil || res.Rows[2][1] != "" {
		t.Errorf("after update: %+v", res.Rows)
	}
	apply(s.Plan([]db.Change{{Kind: db.Delete, ObjRef: cref, Key: []db.KeyVal{{Col: "id", Val: "8"}, {Col: "label", Val: nil}}}}))
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: cref}, false)); n.N != 2 {
		t.Errorf("after delete: %+v", n)
	}
	// atomic: a failing statement rolls back the earlier ones
	err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM " + name + "_c"}, {Text: "SELECT 1/0"}})
	if err == nil {
		t.Fatal("expected failure")
	}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: cref}, false)); n.N != 2 {
		t.Errorf("rollback failed: %+v", n)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "SELECT labl FROM " + name + "_c"}}); err == nil || !strings.Contains(err.Error(), "\nHINT: Perhaps") {
		t.Errorf("the hint of a failed change: %v", err)
	}

	// PlanTable alter on the temp table
	old := &db.TableDef{Schema: "public", Name: name, Columns: must(s.Columns(ctx, ref)), Indexes: must(s.Indexes(ctx, ref)), ForeignKeys: must(s.ForeignKeys(ctx, ref))}
	for i := range old.Columns {
		old.Columns[i].OrigName = old.Columns[i].Name
		if old.Columns[i].PK {
			old.PrimaryKey = append(old.PrimaryKey, old.Columns[i].Name)
		}
	}
	nw := &db.TableDef{Schema: "public", Name: name + "_r", PrimaryKey: []string{"id"}}
	nw.Columns = append(nw.Columns, old.Columns[0])
	nw.Columns = append(nw.Columns, db.Column{Name: "title", OrigName: "label", Type: "varchar(40)", Nullable: false, Default: "'none'", HasDef: true}) // rename + type + not null + default
	nw.Columns = append(nw.Columns, db.Column{Name: "extra", Type: "integer", Nullable: true})                                                          // add; "day" and "amount" dropped
	nw.Indexes = []db.Index{{Name: name + "_extra_idx", Columns: []string{"extra"}, Unique: true}}
	apply(s.PlanTable(old, nw))
	rref := db.ObjRef{Name: name + "_r", Kind: db.KindTable}
	cols = must(s.Columns(ctx, rref))
	if len(cols) != 3 || cols[1].Name != "title" || cols[1].Type != "character varying(40)" || cols[1].Nullable || cols[1].Default != "'none'::character varying" || cols[2].Name != "extra" {
		t.Errorf("altered columns %+v", cols)
	}
	if ix := must(s.Indexes(ctx, rref)); len(ix) != 2 || ix[1].Name != name+"_extra_idx" || !ix[1].Unique {
		t.Errorf("altered indexes %+v", ix)
	}
	if fk := must(s.ForeignKeys(ctx, rref)); len(fk) != 0 {
		t.Errorf("fk should be gone: %+v", fk)
	}

	// PlanAdmin clone / truncate / drop on the data table
	apply(s.PlanAdmin(db.OpClone, cref, map[string]string{"new_name": name + "_r2", "with_data": "true"}))
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name+"_r2", 0) })
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: name + "_r2"}}, false)); n.N != 2 {
		t.Errorf("clone rows %+v", n)
	}
	apply(s.PlanAdmin(db.OpTruncate, cref, nil))
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: cref}, false)); n.N != 0 {
		t.Errorf("truncate %+v", n)
	}
	apply(s.PlanAdmin(db.OpRenameObject, db.ObjRef{Name: name + "_r2", Kind: db.KindTable}, map[string]string{"new_name": name + "_r3"}))
	apply(s.PlanAdmin(db.OpDropObject, db.ObjRef{Name: name + "_r3", Kind: db.KindTable}, nil))
	apply(s.PlanAdmin(db.OpDropObject, cref, map[string]string{"cascade": "true"}))
	for _, o := range must(s.Objects(ctx, "public")) {
		if strings.HasPrefix(o.Name, name) && o.Name != name && o.Name != name+"_r" && o.Kind != db.KindSequence {
			t.Errorf("leftover %s", o.Name)
		}
	}
}

func TestIntegrationDatabases(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	name := tempName()
	t.Cleanup(func() {
		s.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name, 0)
		s.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+"_x", 0)
	})
	apply := func(sts []db.Statement, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, sts); err != nil {
			t.Fatal(err)
		}
	}
	apply(s.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: name}, map[string]string{"encoding": "UTF8"}))
	if !has(must(s.Databases(ctx)), name) {
		t.Fatal("created database not listed")
	}
	apply(s.PlanAdmin(db.OpRenameDatabase, db.ObjRef{Name: name}, map[string]string{"new_name": name + "_x"}))
	if err := s.UseDatabase(ctx, name+"_x"); err != nil {
		t.Fatal(err)
	}
	if s.CurrentDatabase() != name+"_x" || len(must(s.Objects(ctx, "public"))) != 0 {
		t.Errorf("use database: %s", s.CurrentDatabase())
	}
	if err := s.UseDatabase(ctx, "manydb"); err != nil {
		t.Fatal(err)
	}
	if len(must(s.Objects(ctx, "public"))) == 0 {
		t.Error("switch back lost the objects")
	}
	apply(s.PlanAdmin(db.OpDropDatabase, db.ObjRef{Name: name + "_x"}, nil))
	if has(must(s.Databases(ctx)), name+"_x") {
		t.Error("dropped database still listed")
	}
	if err := s.UseDatabase(ctx, "no_such_db_"+name); err == nil || s.CurrentDatabase() != "manydb" {
		t.Errorf("bad database: %v / %s", err, s.CurrentDatabase())
	}
}

func TestIntegrationBootstrap(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	c, _ := config.ParseURL(testURL())
	c.Bootstrap = []string{"SET search_path TO app"}
	d, _ := db.Lookup("postgres")
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.CurrentSchema() != "app" {
		t.Errorf("schema %q", s.CurrentSchema())
	}
	res := must(s.Exec(context.Background(), "SELECT k FROM settings", 0))
	if len(res.Rows) != 1 || res.Rows[0][0] != "theme" {
		t.Errorf("bootstrap search_path: %+v", res.Rows)
	}
	c.Bootstrap = []string{"SELECT nope()"}
	if _, err := d.Open(context.Background(), c, nil); err == nil {
		t.Error("failing bootstrap must fail Open")
	}
	c.Bootstrap, c.SSLMode = nil, "verify-identity"
	if _, err := d.Open(context.Background(), c, nil); err == nil {
		t.Error("verify-identity must fail")
	}
}

func TestIntegrationSerialDDL(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	name := tempName()
	t.Cleanup(func() {
		s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name+" CASCADE", 0)
		s.Exec(context.Background(), "DROP SEQUENCE IF EXISTS "+name+"_s", 0)
	})
	must(s.Exec(ctx, "CREATE SEQUENCE "+name+"_s", 0))
	must(s.Exec(ctx, "CREATE TABLE "+name+" (id serial PRIMARY KEY, n integer NOT NULL DEFAULT nextval('"+name+"_s'))", 0))
	ddl := must(s.Script(ctx, db.ScriptCreate, db.ObjRef{Name: name, Kind: db.KindTable}))
	if !strings.Contains(ddl, `"id" integer DEFAULT nextval('public.`+name+`_id_seq'::regclass) NOT NULL`) || !strings.Contains(ddl, "CREATE SEQUENCE IF NOT EXISTS ") ||
		!strings.Contains(ddl, " OWNED BY ") || !strings.Contains(ddl, "DEFAULT nextval('public."+name+"_s'::regclass)") {
		t.Fatalf("ddl:\n%s", ddl)
	}
	// the copy must run where the serial's sequence does not exist (dropping the table drops it)
	must(s.Exec(ctx, "DROP TABLE "+name, 0))
	for _, stmt := range db.Split("postgres", ddl) {
		must(s.Exec(ctx, stmt.Text, 0))
	}
	must(s.Exec(ctx, "INSERT INTO "+name+" DEFAULT VALUES", 0))
	if r := must(s.Exec(ctx, "SELECT id FROM "+name, 0)); r.Rows[0][0] != int64(1) {
		t.Errorf("rows %v", r.Rows)
	}
}

func TestIntegrationTimestamptzRoundTrip(t *testing.T) {
	s := openTest(t, "SET TIME ZONE 'Pacific/Chatham'") // +13:45, unlike any client zone
	ctx := context.Background()
	name := tempName()
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name, 0) })
	must(s.Exec(ctx, "CREATE TABLE "+name+" (id int, ts timestamptz)", 0))
	must(s.Exec(ctx, "INSERT INTO "+name+" VALUES (1, '2024-01-02 03:04:05.123456+00')", 0))
	v := must(s.Rows(ctx, db.RowQuery{ObjRef: ref})).Rows[0][1]
	if got := db.FormatValue(v); got != "2024-01-02 16:49:05.123456+13:45" {
		t.Errorf("shown %q", got)
	}
	// the shown value used as a row key matches the row it came from
	st := must(s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(1)}, {Col: "ts", Val: v}}}}))
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: ref}, false)); n.N != 0 {
		t.Errorf("row not matched by its timestamptz key: %+v", n)
	}
}

func TestIntegrationEstimateZeroReltuples(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	name := tempName()
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name, 0) })
	must(s.Exec(ctx, "CREATE TABLE "+name+" (id int) WITH (autovacuum_enabled = false)", 0))
	must(s.Exec(ctx, "ANALYZE "+name, 0)) // empty: reltuples = 0
	must(s.Exec(ctx, "INSERT INTO "+name+" VALUES (1), (2), (3)", 0))
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: ref}, true)); n.N != 3 || !n.Exact {
		t.Errorf("count %+v", n)
	}
}

func TestIntegrationUsers(t *testing.T) {
	ua, ok := openTest(t).(db.UserAdmin)
	if !ok {
		t.Fatal("no UserAdmin")
	}
	us, err := ua.Users(context.Background())
	if err != nil || len(us) == 0 {
		t.Fatalf("users %v %v", us, err)
	}
}

// A pooled connection the server dropped must not fail the first query after it.
func TestIntegrationRetryAfterDroppedConnection(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	res, err := s.Exec(ctx, "SELECT pg_backend_pid()", 10) // leaves an idle pooled connection, and says which one
	if err != nil || len(res.Rows) != 1 {
		t.Fatal(res, err)
	}
	// only that one: the other packages' tests are on the same server at the same time, and dropping every connection
	// of the database ended an import of theirs in the middle
	killer := openTest(t)
	if res, err := killer.Exec(ctx, fmt.Sprintf("SELECT pg_terminate_backend(%v)", res.Rows[0][0]), 10); err != nil || len(res.Rows) != 1 || res.Rows[0][0] != true {
		t.Fatal(res, err)
	}
	if _, err := s.Exec(ctx, "SELECT 2", 10); err != nil {
		t.Errorf("first query after the drop: %v", err)
	}
}

// #74: what Split makes of a SQL-standard body and of a rule with two actions has to be what the server accepts.
func TestIntegrationSplitBodies(t *testing.T) {
	s := openTest(t)
	t.Cleanup(func() {
		s.Exec(context.Background(), "DROP TABLE IF EXISTS split_a, split_b", 0)
		s.Exec(context.Background(), "DROP FUNCTION IF EXISTS split_f()", 0)
	})
	const script = `CREATE TABLE split_a (n int); CREATE TABLE split_b (n int);
		CREATE FUNCTION split_f() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT CASE WHEN true THEN 2 END; END;
		CREATE RULE split_r AS ON INSERT TO split_a DO ALSO (INSERT INTO split_b VALUES (1); INSERT INTO split_b VALUES (2));
		INSERT INTO split_a VALUES (split_f());`
	for _, st := range db.Split("postgres", script) {
		if _, err := s.Exec(context.Background(), st.Text, 0); err != nil {
			t.Fatalf("%s: %v", st.Text, err)
		}
	}
	r, err := s.Exec(context.Background(), "SELECT (SELECT n FROM split_a), (SELECT count(*) FROM split_b)", 0)
	if err != nil || r.Rows[0][0] != int64(2) || r.Rows[0][1] != int64(2) {
		t.Fatalf("%+v %v", r, err)
	}
}

// #64: a save of a row that is gone fails and leaves nothing behind; harmless saves pass.
func TestIntegrationSaveOfMissingRowFails(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	schema := tempName()
	must(s.Exec(ctx, "CREATE SCHEMA "+schema, 0))
	t.Cleanup(func() { s.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE", 0) })
	for _, q := range []string{
		"CREATE TABLE @.t (id int PRIMARY KEY, v text)", "INSERT INTO @.t VALUES (1, 'a'), (2, 'b'), (3, 'c'), (4, 'd')",
		"CREATE TABLE @.nokey (a int)", "INSERT INTO @.nokey VALUES (1), (1)",
		"CREATE TABLE @.tree (id int PRIMARY KEY, up int REFERENCES @.tree ON DELETE CASCADE)", "INSERT INTO @.tree VALUES (1, NULL), (2, 1)",
		"CREATE TABLE @.part (id int, v text) PARTITION BY RANGE (id)", "CREATE TABLE @.part1 PARTITION OF @.part FOR VALUES FROM (0) TO (10)", "INSERT INTO @.part VALUES (1, 'a')",
		"CREATE TABLE @.ruled (id int, v text)", "INSERT INTO @.ruled VALUES (1, 'a')", "CREATE RULE r AS ON DELETE TO @.ruled DO INSTEAD UPDATE @.ruled SET id = -id WHERE id = OLD.id",
		"CREATE TABLE @.skip (id int, v text)", "INSERT INTO @.skip VALUES (1, 'a')",
		"CREATE FUNCTION @.nothing() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'",
		"CREATE TRIGGER s BEFORE UPDATE ON @.skip FOR EACH ROW EXECUTE FUNCTION @.nothing()",
		"CREATE TRIGGER p BEFORE UPDATE ON @.part1 FOR EACH ROW EXECUTE FUNCTION @.nothing()",
	} {
		must(s.Exec(ctx, strings.ReplaceAll(q, "@", schema), 0))
	}
	upd := func(table string, id any, v string) db.Change {
		return db.Change{Kind: db.Update, ObjRef: db.ObjRef{Schema: schema, Name: table}, Key: []db.KeyVal{{Col: "id", Val: id}}, Set: []db.KeyVal{{Col: "v", Val: v}}}
	}
	del := func(table, col string, id any) db.Change {
		return db.Change{Kind: db.Delete, ObjRef: db.ObjRef{Schema: schema, Name: table}, Key: []db.KeyVal{{Col: col, Val: id}}}
	}
	save := func(x db.Session, ch ...db.Change) error { return x.Apply(ctx, must(x.Plan(ch))) }
	pin := must(s.(db.Pinner).Pin(ctx))
	defer pin.Close()
	for _, x := range []db.Session{s, pin} {
		for _, ch := range [][]db.Change{{upd("t", 1, "changed"), upd("t", 99, "x")}, {upd("t", 99, "x")}, {del("t", "id", 99)}, {upd("t", 1, "changed"), del("t", "id", 99)}} {
			if err := save(x, ch...); !errors.Is(err, db.ErrRowGone) {
				t.Errorf("%+v: %v", ch, err)
			}
		}
	}
	if r := must(s.Exec(ctx, "SELECT v FROM "+schema+".t WHERE id = 1", 0)); r.Rows[0][0] != "a" {
		t.Errorf("a failed save left %v", r.Rows)
	}
	must(pin.Exec(ctx, "BEGIN", 0))
	if err := save(pin, upd("t", 1, "changed"), upd("t", 99, "x")); !errors.Is(err, db.ErrRowGone) || !strings.Contains(err.Error(), "roll back your transaction") {
		t.Errorf("inside a transaction: %v", err)
	}
	must(pin.Exec(ctx, "ROLLBACK", 0))
	for name, ch := range map[string][]db.Change{
		"same value": {upd("t", 1, "a")}, "trigger skips the row": {upd("skip", 1, "z")}, "trigger of a partition": {upd("part", 1, "z")},
		"rule changes the key": {del("ruled", "id", 1)}, "cascade was faster": {del("tree", "id", 1), del("tree", "id", 2)},
		"two equal rows": {del("nokey", "a", 1), del("nokey", "a", 1)},
	} {
		if err := save(s, ch...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// #61: a write with RETURNING is completed when only its first rows are shown.
func TestIntegrationCutWriteIsCompleted(t *testing.T) {
	s := openTest(t)
	name := tempName()
	must(s.Exec(context.Background(), "CREATE TABLE "+name+" AS SELECT i, repeat('x', 500) AS pad FROM generate_series(1, 200000) i", 0))
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE "+name, 0) })
	if r := must(s.Exec(context.Background(), "DELETE FROM "+name+" RETURNING *", 300)); len(r.Rows) != 300 || !r.Truncated || r.Affected != 200000 {
		t.Errorf("%d rows, cut %v, affected %d", len(r.Rows), r.Truncated, r.Affected)
	}
	if r := must(s.Exec(context.Background(), "SELECT count(*) FROM "+name, 0)); r.Rows[0][0] != int64(0) {
		t.Errorf("%v rows are still there", r.Rows[0][0])
	}
}

// #72: the server waits for COPY data that nobody sends; every way in answers at once and the connection stays usable.
func TestIntegrationCopyFromStdinIsRefused(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pin := must(s.(db.Pinner).Pin(ctx))
	defer pin.Close()
	for i, x := range []db.Session{s, pin} {
		if _, err := x.Exec(ctx, "COPY customers FROM stdin", 0); !errors.Is(err, db.ErrCopyFromStdin) {
			t.Errorf("session %d: Exec: %v", i, err)
		}
		if err := x.Apply(ctx, []db.Statement{{Text: "SELECT 1"}, {Text: "COPY customers (id) FROM stdin"}}); !errors.Is(err, db.ErrCopyFromStdin) {
			t.Errorf("session %d: Apply: %v", i, err)
		}
		if _, err := x.Exec(ctx, "SELECT 1", 0); err != nil {
			t.Errorf("session %d afterwards: %v", i, err)
		}
	}
}

// A change to one property of a table must leave the others as they are: what CREATE INDEX and the constraints say
// beyond the columns, a collation, and the names next to it.
// The create script of a table that is not a plain one makes the same table again.
func TestIntegrationCreateScriptOfOddTables(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	run := func(q string) {
		t.Helper()
		for _, st := range db.Split("postgres", q) {
			if _, err := s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%s: %v", st.Text, err)
			}
		}
	}
	drop := `DROP SCHEMA IF EXISTS manydb_odd CASCADE; DROP SERVER IF EXISTS manydb_odd_srv CASCADE`
	run(drop)
	defer run(drop)
	run(`CREATE EXTENSION IF NOT EXISTS postgres_fdw; CREATE SERVER manydb_odd_srv FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host 'nowhere')`)
	run(`CREATE SCHEMA manydb_odd;
		CREATE TABLE manydb_odd.none(); CREATE TABLE manydb_odd.p(id int NOT NULL, d date NOT NULL, PRIMARY KEY (id, d)) PARTITION BY RANGE (d);
		CREATE TABLE manydb_odd.p1 PARTITION OF manydb_odd.p FOR VALUES FROM ('2026-01-01') TO ('2027-01-01'); ALTER TABLE manydb_odd.p1 ALTER COLUMN id SET DEFAULT 7; CREATE TABLE manydb_odd.p2 PARTITION OF manydb_odd.p DEFAULT;
		CREATE TABLE manydb_odd.base(a int); CREATE TABLE manydb_odd.kid(b int) INHERITS (manydb_odd.base); CREATE UNLOGGED TABLE manydb_odd.unl(a int) WITH (fillfactor=70);
		CREATE FOREIGN TABLE manydb_odd.far(a int OPTIONS (column_name 'it''s'), b text) SERVER manydb_odd_srv OPTIONS (table_name 'x y')`)
	for _, name := range []string{"none", "p1", "p2", "kid", "unl", "far"} {
		ref := db.ObjRef{Schema: "manydb_odd", Name: name, Kind: db.KindTable}
		script, err := s.DDL(ctx, ref)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if name == "far" {
			run(`DROP FOREIGN TABLE manydb_odd.far`)
		} else {
			run(`DROP TABLE manydb_odd.` + name)
		}
		run(script)
		if again, err := s.DDL(ctx, ref); err != nil || again != script {
			t.Errorf("%s: %v\n%s\nis now\n%s", name, err, script, again)
		}
	}
	run(`ALTER TABLE manydb_odd.unl ENABLE ROW LEVEL SECURITY`)
	if script, _ := s.DDL(ctx, db.ObjRef{Schema: "manydb_odd", Name: "unl", Kind: db.KindTable}); !strings.Contains(script, "-- Not in this script: row level security") {
		t.Errorf("a script without the policies does not say so:\n%s", script)
	}
}

func TestIntegrationStructureKeepsTheRest(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	run := func(q string) string {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		out := ""
		for _, row := range r.Rows {
			out += fmt.Sprintln(row...)
		}
		return out
	}
	drop := `DROP TABLE IF EXISTS manydb_keep, manydb_keep_p`
	defer run(drop)
	for name, tc := range map[string]struct {
		edit func(d *db.TableDef)
		want string
	}{
		"type": {func(d *db.TableDef) { d.Columns[1].Type = "varchar(90)" }, `COLLATE pg_catalog."C"`},
		"rename an index": {func(d *db.TableDef) {
			d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == "k_desc" })].Name = "k_new"
		},
			`CREATE INDEX k_new ON public.manydb_keep USING btree (city DESC NULLS LAST) INCLUDE ("A, b") WITH (fillfactor='70')`},
		"the condition of an index": {func(d *db.TableDef) {
			d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == "k_desc" })].Condition = "id > 5"
		},
			`(city DESC NULLS LAST) INCLUDE ("A, b") WITH (fillfactor='70') WHERE (id > 5)`},
		"a UNIQUE constraint": {func(d *db.TableDef) {
			d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == "k_uq" })].Columns = []string{"name"}
		}, `UNIQUE (name) DEFERRABLE`},
		"an action":       {func(d *db.TableDef) { d.ForeignKeys[0].OnDelete = "CASCADE" }, `ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED`},
		"rename a key":    {func(d *db.TableDef) { d.ForeignKeys[0].Name = "k_fk2" }, `k_fk2 FOREIGN KEY`},
		"swap two names":  {func(d *db.TableDef) { d.Columns[1].Name, d.Columns[2].Name = "city", "name" }, `UNIQUE (city, name) DEFERRABLE`},
		"the primary key": {func(d *db.TableDef) { d.PrimaryKey = []string{"id", "A, b"} }, `k_pk PRIMARY KEY (id, "A, b")`},
	} {
		run(drop)
		run(`CREATE TABLE manydb_keep_p(id int PRIMARY KEY)`)
		run(`CREATE TABLE manydb_keep(id int CONSTRAINT k_pk PRIMARY KEY, name varchar(80) COLLATE "C", city text, "A, b" int, "a" int, "A" int, p int CONSTRAINT k_fk REFERENCES manydb_keep_p(id) DEFERRABLE INITIALLY DEFERRED, CONSTRAINT k_uq UNIQUE(name, city) DEFERRABLE)`)
		run(`COMMENT ON COLUMN manydb_keep."A, b" IS 'it''s kept'`)
		run(`CREATE INDEX k_desc ON manydb_keep(city DESC NULLS LAST) INCLUDE ("A, b") WITH (fillfactor=70)`)
		ref := db.ObjRef{Schema: "public", Name: "manydb_keep", Kind: db.KindTable}
		old := &db.TableDef{Schema: "public", Name: ref.Name}
		var err error
		if old.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		old.PrimaryKey = []string{"id"}
		if old.Indexes, err = s.Indexes(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if old.ForeignKeys, err = s.ForeignKeys(ctx, ref); err != nil {
			t.Fatal(err)
		}
		nw := *old
		nw.Columns, nw.Indexes, nw.ForeignKeys = slices.Clone(old.Columns), slices.Clone(old.Indexes), slices.Clone(old.ForeignKeys)
		for i := range nw.Columns {
			nw.Columns[i].OrigName = nw.Columns[i].Name
		}
		if st, err := s.PlanTable(old, &nw); err != nil || len(st) > 0 {
			t.Fatalf("no change plans %v (%v)", st, err)
		}
		tc.edit(&nw)
		st, err := s.PlanTable(old, &nw)
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v\n%v", name, err, st)
			continue
		}
		ddl, err := s.DDL(ctx, ref)
		if err != nil || !strings.Contains(ddl, tc.want) || !strings.Contains(ddl, `."A, b" IS 'it''s kept';`) {
			t.Errorf("%s: want %s in\n%s (%v)", name, tc.want, ddl, err)
		}
	}
}

// SET NULL (b) of PostgreSQL 15 leaves a alone; losing the list would empty a as well. And the server drops indexes and
// checks with their column without saying so: the plan names them.
func TestIntegrationSetNullColumnsAndLostIndexes(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	run := func(q string) *db.Result {
		t.Helper()
		var r *db.Result
		for _, st := range db.Split("postgres", q) {
			var err error
			if r, err = s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%s: %v", st.Text, err)
			}
		}
		return r
	}
	drop := `DROP TABLE IF EXISTS manydb_set, manydb_set_p`
	run(drop)
	defer run(drop)
	run(`CREATE TABLE manydb_set_p(a int, b int, PRIMARY KEY(a, b)); CREATE TABLE manydb_set(id int PRIMARY KEY, a int, b int, "c */" text CONSTRAINT ck CHECK ("c */" <> ''),
		CONSTRAINT k_set FOREIGN KEY (a, b) REFERENCES manydb_set_p ON DELETE SET NULL (b) DEFERRABLE);
		CREATE INDEX k_two ON manydb_set("c */", id); CREATE INDEX k_low ON manydb_set(lower("c */")); CREATE INDEX k_part ON manydb_set(id) WHERE "c */" IS NOT NULL; CREATE INDEX k_stay ON manydb_set(a)`)
	ref := db.ObjRef{Schema: "public", Name: "manydb_set", Kind: db.KindTable}
	old := &db.TableDef{Schema: "public", Name: ref.Name, PrimaryKey: []string{"id"}}
	var err error
	if old.Columns, err = s.Columns(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if old.Indexes, err = s.Indexes(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if old.ForeignKeys, err = s.ForeignKeys(ctx, ref); err != nil {
		t.Fatal(err)
	}
	nw := *old
	nw.Columns, nw.ForeignKeys = slices.Clone(old.Columns[:3]), slices.Clone(old.ForeignKeys)
	for i := range nw.Columns {
		nw.Columns[i].OrigName = nw.Columns[i].Name
	}
	nw.Columns[2].Name = "b2"
	nw.ForeignKeys[0].OnUpdate = "CASCADE"
	st, err := s.PlanTable(old, &nw)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatalf("%v\n%v", err, st)
	}
	plan := ""
	for _, x := range st {
		plan += x.Text + "\n"
	}
	if want := `DROP COLUMN "c */" /* the server drops with it: index "k_low", index "k_part", index "k_two", constraint "ck" */`; !strings.Contains(plan, want) {
		t.Errorf("want %s in\n%s", want, plan)
	}
	if ddl, err := s.DDL(ctx, ref); err != nil || !strings.Contains(ddl, "ON UPDATE CASCADE ON DELETE SET NULL (b2) DEFERRABLE") || !strings.Contains(ddl, "k_stay") {
		t.Errorf("%s (%v)", ddl, err)
	}
}

// A session that is idle in a transaction runs nothing that could be cancelled: it has to be ended to free its locks,
// and only when the user was told so.
func TestIntegrationKillIdleInTransaction(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	tbl := tempName()
	must(s.Exec(ctx, "CREATE TABLE "+tbl+" AS SELECT 5 AS id, 'a'::text AS v", 0))
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE "+tbl, 0) })
	holder := must(s.(db.Pinner).Pin(ctx))
	defer holder.Close()
	must(holder.Exec(ctx, "BEGIN", 0))
	pid := must(holder.Exec(ctx, "UPDATE "+tbl+" SET v = 'locked' WHERE id = 5 RETURNING pg_backend_pid()::text", 0)).Rows[0][0].(string)

	pl := s.(db.ProcessLister)
	find := func() *db.ProcessInfo {
		for _, p := range must(pl.Processes(ctx)) {
			if p.ID == pid {
				return &p
			}
		}
		return nil
	}
	if p := find(); p == nil || !p.Ends || !p.Idle || p.State != "idle in transaction" {
		t.Fatalf("listed as %+v", p)
	}
	if err := pl.Kill(ctx, pid); err == nil || !strings.Contains(err.Error(), "holds its transaction open") || find() == nil {
		t.Errorf("Kill, which was only asked to stop a statement: %v", err)
	}
	if err := db.EndProcess(ctx, pl, pid, true); err != nil {
		t.Fatal(err)
	}
	if p := find(); p != nil {
		t.Errorf("still there: %+v", p)
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := s.Exec(lctx, "UPDATE "+tbl+" SET v = 'x' WHERE id = 5", 0); err != nil {
		t.Errorf("the lock is still held: %v", err)
	}
	for _, ends := range []bool{false, true} {
		if err := db.EndProcess(ctx, pl, pid, ends); err == nil || !strings.Contains(err.Error(), "no such process") {
			t.Errorf("gone, ends %v: %v", ends, err)
		}
	}

	// a session that runs a statement again by now is not ended
	busy := must(s.(db.Pinner).Pin(ctx))
	defer busy.Close()
	pid = must(busy.Exec(ctx, "SELECT pg_backend_pid()::text", 0)).Rows[0][0].(string)
	done := make(chan error, 1)
	go func() { _, err := busy.Exec(ctx, "SELECT pg_sleep(20)", 0); done <- err }()
	for i := 0; i < 50 && find() == nil; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if err := db.EndProcess(ctx, pl, pid, true); err == nil || !strings.Contains(err.Error(), "not idle in a transaction any more (active)") {
		t.Errorf("%v", err)
	}
	if err := pl.Kill(ctx, pid); err != nil {
		t.Error(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "canceling statement") {
		t.Errorf("the statement: %v", err)
	}
	if _, err := busy.Exec(ctx, "SELECT 1", 0); err != nil {
		t.Errorf("its session: %v", err)
	}
	if err := pl.Kill(ctx, pid); err == nil || !strings.Contains(err.Error(), "ended already") {
		t.Errorf("idle: %v", err)
	}
}
