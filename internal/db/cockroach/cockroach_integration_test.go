package cockroach

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/importer"
)

// The server is docker-compose's "cockroach" service, seeded with testdata/seed/cockroach.sql.
func openTest(t *testing.T) db.Session {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	url := os.Getenv("MANYDB_TEST_URL_COCKROACH")
	if url == "" {
		url = "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(config.Cockroach)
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

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestIntegrationMetadata(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if !strings.HasPrefix(s.ServerInfo(), "CockroachDB v") {
		t.Errorf("server info %q", s.ServerInfo())
	}
	if !slices.Contains(must(s.Databases(ctx)), "manydb") || s.CurrentDatabase() != "manydb" || s.CurrentSchema() != "public" {
		t.Errorf("databases / current %s.%s", s.CurrentDatabase(), s.CurrentSchema())
	}
	if sc := must(s.Schemas(ctx)); !slices.Contains(sc, "app") || slices.Contains(sc, "crdb_internal") || slices.Contains(sc, "pg_extension") {
		t.Errorf("schemas %v", sc)
	}
	kinds := map[string]db.Kind{}
	for _, o := range must(s.Objects(ctx, "public")) {
		kinds[o.Name] = o.Kind
	}
	for name, k := range map[string]db.Kind{"customers": db.KindTable, "no_pk": db.KindTable, "paid_orders": db.KindView, "order_totals": db.KindMatView,
		"ticket_seq": db.KindSequence, "customer_order_count": db.KindFunction, "touch_audit": db.KindProcedure} {
		if kinds[name] != k {
			t.Errorf("object %s: %q", name, kinds[name])
		}
	}
	cols := must(s.Columns(ctx, db.ObjRef{Name: "customers", Kind: db.KindTable}))
	if len(cols) != 7 || !cols[0].PK || cols[0].Extra != "serial" || cols[4].Type != "numeric(10,2)" {
		t.Errorf("customers columns %+v", cols)
	}
	// the hidden rowid of a table without a primary key is not offered: SELECT * never returns it
	if np := must(s.Columns(ctx, db.ObjRef{Name: "no_pk", Kind: db.KindTable})); len(np) != 2 {
		t.Errorf("no_pk columns %+v", np)
	}
	if vc := must(s.Columns(ctx, db.ObjRef{Name: "paid_orders", Kind: db.KindView})); len(vc) != 4 {
		t.Errorf("view columns %+v", vc)
	}
	if vc := must(s.Columns(ctx, db.ObjRef{Name: "order_totals", Kind: db.KindMatView})); len(vc) != 2 {
		t.Errorf("matview columns %+v", vc)
	}
	oc := must(s.Columns(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	if oc[1].FK == nil || oc[1].FK.RefTable != "customers" || oc[1].FK.OnDelete != "CASCADE" {
		t.Errorf("orders fk %+v", oc[1])
	}
	ix := must(s.Indexes(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	if len(ix) != 2 || !ix[0].Primary || ix[1].Name != "orders_status_idx" || ix[1].Columns[0] != "status" {
		t.Errorf("indexes %+v", ix)
	}
	tr := must(s.Triggers(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}))
	if len(tr) != 1 || tr[0].Timing != "AFTER" || tr[0].Event != "INSERT" || !strings.Contains(tr[0].Statement, "log_order()") {
		t.Errorf("triggers %+v", tr)
	}
	for name, k := range map[string]db.Kind{"orders": db.KindTable, "paid_orders": db.KindView, "order_totals": db.KindMatView,
		"customer_order_count": db.KindFunction, "touch_audit": db.KindProcedure, "ticket_seq": db.KindSequence} {
		if d, err := s.DDL(ctx, db.ObjRef{Name: name, Kind: k}); err != nil || !strings.Contains(d, "CREATE") {
			t.Errorf("DDL %s: %v %s", name, err, d)
		}
	}
	if got := must(s.Script(ctx, db.ScriptSelectTop, db.ObjRef{Name: "customers", Kind: db.KindTable})); got != `SELECT * FROM "public"."customers" LIMIT 100;` {
		t.Errorf("script %q", got)
	}
}

func TestIntegrationRows(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	cust := db.ObjRef{Name: "customers", Kind: db.KindTable}
	res := must(s.Rows(ctx, db.RowQuery{ObjRef: cust, Sort: []db.Sort{{Column: "id", Desc: true}}, Limit: 2, Offset: 1}))
	if len(res.Rows) != 2 || res.Rows[0][0] != int64(2) || res.Rows[1][4] != "120.50" {
		t.Errorf("rows %+v", res.Rows)
	}
	flt := func(f db.Filter) int {
		f.Enabled = true
		return len(must(s.Rows(ctx, db.RowQuery{ObjRef: cust, Filters: db.FilterSet{Filters: []db.Filter{f}}})).Rows)
	}
	for _, c := range []struct {
		f    db.Filter
		want int
	}{
		{db.Filter{Column: "name", Op: "Contains", Value: "100%_"}, 1},
		{db.Filter{Column: "name", Op: "Contains", Value: "o'n"}, 1},
		{db.Filter{Column: db.AnyColumn, Op: "Contains", Value: "VIP"}, 1},
		{db.Filter{Column: "id", Op: "IN", Value: "1, 3"}, 2},
		{db.Filter{Column: "balance", Op: "BETWEEN", Value: "1 AND 200"}, 2},
		{db.Filter{Column: "email", Op: "IS NULL"}, 1},
		{db.Filter{Column: db.RawColumn, Value: "balance > 100"}, 1},
	} {
		if n := flt(c.f); n != c.want {
			t.Errorf("filter %+v: %d rows", c.f, n)
		}
	}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: cust}, false)); n.N != 3 || !n.Exact {
		t.Errorf("exact %+v", n)
	}
	must(s.Exec(ctx, "CREATE STATISTICS manydb_est FROM customers", 0))
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: cust}, true)); n.N != 3 || n.Exact {
		t.Errorf("estimate from table statistics %+v", n)
	}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "paid_orders", Kind: db.KindView}}, true)); n.N != 2 || !n.Exact {
		t.Errorf("view count %+v", n)
	}
}

func TestIntegrationExplain(t *testing.T) {
	s := openTest(t)
	mode := s.Caps().ExplainMode()
	res := must(s.Exec(context.Background(), db.ExplainStatement(mode, "SELECT * FROM orders WHERE status = 'paid' ORDER BY total"), 0))
	nodes, err := db.ExplainTree(mode, res)
	if err != nil || len(nodes) < 2 || nodes[0].Depth != 0 || nodes[1].Depth != 1 {
		t.Fatalf("%v %+v", err, nodes)
	}
	var scan bool
	for _, n := range nodes {
		scan = scan || strings.Contains(n.Label, "orders@")
	}
	if !scan {
		t.Errorf("no table in the plan %+v", nodes)
	}
}

func TestIntegrationCancelAndProcesses(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err := s.Exec(ctx, "SELECT pg_sleep(5)", 0); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.Exec(context.Background(), "SELECT pg_sleep(8)", 0); done <- err }()
	time.Sleep(500 * time.Millisecond)
	pl := s.(db.ProcessLister)
	var id string
	for _, p := range must(pl.Processes(context.Background())) {
		if strings.Contains(p.Query, "pg_sleep(8)") {
			id = p.ID
			if p.User != "manydb" || p.Elapsed <= 0 {
				t.Errorf("process %+v", p)
			}
		}
	}
	if id == "" {
		t.Fatal("running query not in the process list")
	}
	if err := pl.Kill(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("killed query returned no error")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("kill did not stop the query")
	}
	if err := pl.Kill(context.Background(), "x'; DROP TABLE customers; --"); err == nil {
		t.Error("bad id accepted")
	}
}

func TestIntegrationApplyAndTable(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	name := tempName()
	ref := db.ObjRef{Schema: "public", Name: name, Kind: db.KindTable}
	t.Cleanup(func() {
		for _, n := range []string{name, name + "_r", name + "_c", name + "_c2"} {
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
	apply(s.PlanTable(nil, &db.TableDef{Schema: "public", Name: name,
		Columns: []db.Column{{Name: "id", Type: "bigint"}, {Name: "label", Type: "text", Nullable: true}, {Name: "day", Type: "date", Nullable: true},
			{Name: "cust", Type: "bigint", Nullable: true}},
		PrimaryKey:  []string{"id"},
		Indexes:     []db.Index{{Name: name + "_label_idx", Columns: []string{"label"}}},
		ForeignKeys: []db.ForeignKey{{Name: name + "_fk", Columns: []string{"cust"}, RefTable: "customers", RefColumns: []string{"id"}, OnDelete: "CASCADE"}}}))
	if ix := must(s.Indexes(ctx, ref)); len(ix) != 2 {
		t.Errorf("created indexes %+v", ix)
	}
	if fk := must(s.ForeignKeys(ctx, ref)); len(fk) != 1 || fk[0].OnDelete != "CASCADE" {
		t.Errorf("created fk %+v", fk)
	}
	apply(s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: "7"}, {Col: "label", Val: "it's"}, {Col: "day", Val: "2024-01-02"}, {Col: "cust", Val: "1"}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: "8"}, {Col: "label", Val: db.Null}}},
	}))
	apply(s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: "7"}}, Set: []db.KeyVal{{Col: "label", Val: "upd"}}}}))
	apply(s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: "8"}}}}))
	res := must(s.Rows(ctx, db.RowQuery{ObjRef: ref}))
	if len(res.Rows) != 1 || res.Rows[0][1] != "upd" {
		t.Errorf("after edits %+v", res.Rows)
	}
	// atomic, DDL included: autocommit_before_ddl is off, so the CREATE is rolled back with the failure
	err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM " + name}, {Text: "CREATE TABLE " + name + "_x (a int)"}, {Text: "SELECT 1/0"}})
	if err == nil {
		t.Fatal("expected failure")
	}
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: ref}, false)); n.N != 1 {
		t.Errorf("rollback lost rows: %+v", n)
	}
	if _, err := s.Exec(ctx, "SELECT * FROM "+name+"_x", 0); err == nil {
		s.Exec(ctx, "DROP TABLE "+name+"_x", 0)
		t.Error("DDL in a failed batch was committed")
	}

	// structure edit: rename + type change + not null + default, add, drop, a new unique index, the FK dropped
	old := &db.TableDef{Schema: "public", Name: name, Columns: must(s.Columns(ctx, ref)), Indexes: must(s.Indexes(ctx, ref)), ForeignKeys: must(s.ForeignKeys(ctx, ref)), PrimaryKey: []string{"id"}}
	for i := range old.Columns {
		old.Columns[i].OrigName = old.Columns[i].Name
	}
	nw := &db.TableDef{Schema: "public", Name: name + "_r", PrimaryKey: []string{"id"}, Columns: []db.Column{old.Columns[0],
		{Name: "title", OrigName: "label", Type: "varchar(40)", Default: "'none'", HasDef: true},
		{Name: "extra", Type: "bigint", Nullable: true}},
		Indexes: []db.Index{{Name: name + "_extra_idx", Columns: []string{"extra"}, Unique: true}}}
	apply(s.PlanTable(old, nw))
	rref := db.ObjRef{Schema: "public", Name: name + "_r", Kind: db.KindTable}
	cols := must(s.Columns(ctx, rref))
	if len(cols) != 3 || cols[1].Name != "title" || cols[1].Type != "character varying(40)" || cols[1].Nullable || cols[2].Name != "extra" {
		t.Errorf("altered columns %+v", cols)
	}
	if fk := must(s.ForeignKeys(ctx, rref)); len(fk) != 0 {
		t.Errorf("fk should be gone %+v", fk)
	}

	// table operations
	apply(s.PlanAdmin(db.OpClone, rref, map[string]string{"new_name": name + "_c", "with_data": "true"}))
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: name + "_c"}}, false)); n.N != 1 {
		t.Errorf("clone rows %+v", n)
	}
	// the clone of a serial table gets a sequence of its own, moved past the copied rows
	apply(s.PlanAdmin(db.OpClone, db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}, map[string]string{"new_name": name + "_cc", "with_data": "true"}))
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE IF EXISTS "+name+"_cc CASCADE", 0) })
	if r := must(s.Exec(ctx, "INSERT INTO "+name+"_cc (name) VALUES ('new') RETURNING id", 0)); r.Rows[0][0] != int64(4) {
		t.Errorf("clone sequence: %v", r.Rows)
	}
	apply(s.PlanAdmin(db.OpTruncate, db.ObjRef{Schema: "public", Name: name + "_cc", Kind: db.KindTable}, map[string]string{"restart_identity": "true"}))
	if r := must(s.Exec(ctx, "INSERT INTO "+name+"_cc (name) VALUES ('again') RETURNING id", 0)); r.Rows[0][0] != int64(1) {
		t.Errorf("truncate restart identity: %v", r.Rows)
	}
	apply(s.PlanAdmin(db.OpTruncate, db.ObjRef{Schema: "public", Name: name + "_c", Kind: db.KindTable}, nil))
	if n := must(s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: name + "_c"}}, false)); n.N != 0 {
		t.Errorf("truncate %+v", n)
	}
	apply(s.PlanAdmin(db.OpRenameObject, db.ObjRef{Schema: "public", Name: name + "_c", Kind: db.KindTable}, map[string]string{"new_name": name + "_c2"}))
	apply(s.PlanAdmin(db.OpDropObject, db.ObjRef{Schema: "public", Name: name + "_c2", Kind: db.KindTable}, map[string]string{"cascade": "true"}))

	// a trigger on the new table, read back
	must(s.Exec(ctx, "CREATE TRIGGER "+name+"_tr AFTER INSERT ON "+name+"_r FOR EACH ROW EXECUTE FUNCTION log_order()", 0))
	if tr := must(s.Triggers(ctx, rref)); len(tr) != 1 || tr[0].Event != "INSERT" {
		t.Errorf("trigger %+v", tr)
	}
}

func TestIntegrationSchemasSequencesDatabases(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	name := tempName()
	t.Cleanup(func() {
		s.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+name+" CASCADE", 0)
		s.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" CASCADE", 0)
		s.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+"_x CASCADE", 0)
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
	apply(s.PlanAdmin(db.OpCreateSchema, db.ObjRef{Name: name}, nil))
	must(s.Exec(ctx, "CREATE TABLE "+name+".only_here (id int PRIMARY KEY)", 0))
	must(s.Exec(ctx, "CREATE SEQUENCE "+name+".seq START 5", 0))
	if err := s.(db.SchemaSetter).SetSchema(ctx, name); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		must(s.Exec(ctx, "SELECT * FROM only_here", 0))
	}
	if d := must(s.DDL(ctx, db.ObjRef{Schema: name, Name: "seq", Kind: db.KindSequence})); !strings.Contains(d, "START WITH 5") {
		t.Errorf("sequence DDL %s", d)
	}
	pin := must(s.(db.Pinner).Pin(ctx))
	must(pin.Exec(ctx, "BEGIN", 0))
	must(pin.Exec(ctx, "INSERT INTO only_here VALUES (1)", 0))
	if !db.InTx(pin, false) {
		t.Error("BEGIN must show as an open transaction")
	}
	must(pin.Exec(ctx, "ROLLBACK", 0))
	if db.InTx(pin, true) {
		t.Error("ROLLBACK must end it")
	}
	pin.Close()
	if err := s.(db.SchemaSetter).SetSchema(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	apply(s.PlanAdmin(db.OpDropSchema, db.ObjRef{Schema: name}, map[string]string{"cascade": "true"}))

	apply(s.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: name}, nil))
	apply(s.PlanAdmin(db.OpRenameDatabase, db.ObjRef{Name: name}, map[string]string{"new_name": name + "_x"}))
	if err := s.UseDatabase(ctx, name+"_x"); err != nil || s.CurrentDatabase() != name+"_x" {
		t.Fatalf("use: %v %s", err, s.CurrentDatabase())
	}
	if err := s.UseDatabase(ctx, "manydb"); err != nil {
		t.Fatal(err)
	}
	apply(s.PlanAdmin(db.OpDropDatabase, db.ObjRef{Name: name + "_x"}, nil))
	if slices.Contains(must(s.Databases(ctx)), name+"_x") {
		t.Error("dropped database still listed")
	}
}

func TestIntegrationUsers(t *testing.T) {
	s := openTest(t)
	ua := s.(db.UserAdmin)
	ctx := context.Background()
	name := tempName()
	t.Cleanup(func() { s.Exec(context.Background(), "DROP ROLE IF EXISTS "+name, 0) })
	for _, c := range []db.UserChange{
		{Kind: "create", User: db.User{Name: name, Attrs: []string{"LOGIN", "CREATEDB"}}},
		{Kind: "grant", User: db.User{Name: name}, Grant: db.Grant{Object: "public.customers", Privs: []string{"SELECT", "UPDATE"}}},
		{Kind: "revoke", User: db.User{Name: name}, Grant: db.Grant{Object: "public.customers", Privs: []string{"UPDATE"}}},
		{Kind: "attrs", User: db.User{Name: name, Attrs: []string{"NOCREATEDB"}}},
	} {
		if err := s.Apply(ctx, must(ua.PlanUser(c))); err != nil {
			t.Fatalf("%s: %v", c.Kind, err)
		}
	}
	var found bool
	for _, u := range must(ua.Users(ctx)) {
		if u.Name != name {
			continue
		}
		found = true
		if !slices.Contains(u.Attrs, "LOGIN") || slices.Contains(u.Attrs, "CREATEDB") || len(u.Grants) != 1 || u.Grants[0].Object != "public.customers" ||
			!slices.Equal(u.Grants[0].Privs, []string{"SELECT"}) {
			t.Errorf("user %+v", u)
		}
	}
	if !found {
		t.Fatal("created user not listed")
	}
	// like PostgreSQL, a role that still holds privileges cannot be dropped: revoke them first
	if err := s.Apply(ctx, must(ua.PlanUser(db.UserChange{Kind: "revoke", User: db.User{Name: name}, Grant: db.Grant{Object: "public.customers", Privs: []string{"SELECT"}}}))); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, must(ua.PlanUser(db.UserChange{Kind: "drop", User: db.User{Name: name}}))); err != nil {
		t.Fatal(err)
	}
}

// A type change rebuilds the table (in the wanted order, as it is made anew anyway); everything attached to it must survive.
func TestIntegrationRebuildKeepsDependents(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	n := tempName()
	role := n + "_reader"
	t.Cleanup(func() {
		for _, q := range []string{"DROP VIEW IF EXISTS " + n + "_v", "DROP TABLE IF EXISTS " + n + "_child", "DROP TABLE IF EXISTS " + n + " CASCADE", "DROP ROLE IF EXISTS " + role} {
			s.Exec(context.Background(), q, 0)
		}
	})
	for _, q := range []string{
		"CREATE SEQUENCE " + n + "_id_seq", // what serial becomes with serial_normalization = sql_sequence
		"CREATE TABLE " + n + " (id int8 PRIMARY KEY DEFAULT nextval('" + n + "_id_seq'), code text NOT NULL, qty text)",
		"ALTER SEQUENCE " + n + "_id_seq OWNED BY " + n + ".id",
		"INSERT INTO " + n + " (code, qty) VALUES ('a', '1'), ('b', '2')",
		"CREATE INDEX " + n + "_code ON " + n + " (code)",
		"CREATE TABLE " + n + "_child (id int PRIMARY KEY, parent int REFERENCES " + n + " (id) ON DELETE CASCADE)",
		"INSERT INTO " + n + "_child VALUES (1, 1)",
		"CREATE VIEW " + n + "_v AS SELECT id, code FROM " + n,
		"CREATE TRIGGER " + n + "_tr AFTER INSERT ON " + n + " FOR EACH ROW EXECUTE FUNCTION log_order()",
		"CREATE ROLE " + role,
		"GRANT SELECT ON TABLE " + n + " TO " + role,
		"COMMENT ON TABLE " + n + " IS 'stock'",
		"COMMENT ON COLUMN " + n + ".code IS 'sku'",
	} {
		must(s.Exec(ctx, q, 0))
	}
	ref := db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}
	old := &db.TableDef{Schema: "public", Name: n, Columns: must(s.Columns(ctx, ref)), Indexes: must(s.Indexes(ctx, ref)), PrimaryKey: []string{"id"}}
	for i := range old.Columns {
		old.Columns[i].OrigName = old.Columns[i].Name
	}
	nw := *old
	nw.Columns = []db.Column{old.Columns[0], old.Columns[2], old.Columns[1]} // qty before code
	nw.Columns[1].Type = "bigint"                                            // text -> bigint: a rewrite
	sts := must(s.PlanTable(old, &nw))
	if err := s.Apply(ctx, sts); err != nil {
		var text []string
		for _, st := range sts {
			text = append(text, st.Text)
		}
		t.Fatalf("%v\n%s", err, strings.Join(text, "\n"))
	}
	cols := must(s.Columns(ctx, ref))
	if len(cols) != 3 || cols[1].Name != "qty" || cols[1].Type != "bigint" || cols[2].Name != "code" || cols[0].Extra != "serial" {
		t.Errorf("columns %+v", cols)
	}
	if r := must(s.Exec(ctx, "SELECT qty FROM "+n+" ORDER BY id", 0)); len(r.Rows) != 2 || r.Rows[1][0] != int64(2) {
		t.Errorf("rows %v", r.Rows)
	}
	if ix := must(s.Indexes(ctx, ref)); len(ix) != 2 {
		t.Errorf("indexes %+v", ix)
	}
	if tr := must(s.Triggers(ctx, ref)); len(tr) != 1 {
		t.Errorf("triggers %+v", tr)
	}
	if fk := must(s.ForeignKeys(ctx, db.ObjRef{Schema: "public", Name: n + "_child", Kind: db.KindTable})); len(fk) != 1 || fk[0].RefTable != n {
		t.Errorf("incoming fk %+v", fk)
	}
	if r := must(s.Exec(ctx, "SELECT count(*) FROM "+n+"_v", 0)); r.Rows[0][0] != int64(2) {
		t.Errorf("view %v", r.Rows)
	}
	if r := must(s.Exec(ctx, "SELECT obj_description('"+n+"'::regclass)", 0)); r.Rows[0][0] != "stock" {
		t.Errorf("comment %v", r.Rows)
	}
	if r := must(s.Exec(ctx, "SELECT count(*) FROM information_schema.role_table_grants WHERE table_name = '"+n+"' AND grantee = '"+role+"'", 0)); r.Rows[0][0] != int64(1) {
		t.Errorf("grant %v", r.Rows)
	}
	if r := must(s.Exec(ctx, "INSERT INTO "+n+" (code, qty) VALUES ('c', 3) RETURNING id", 0)); r.Rows[0][0] != int64(3) {
		t.Errorf("serial after rebuild %v", r.Rows)
	}
	if r := must(s.Exec(ctx, "SELECT count(*) FROM [SHOW TABLES] WHERE table_name LIKE '%manydb_old' OR table_name LIKE '%manydb_rebuild'", 0)); r.Rows[0][0] != int64(0) {
		t.Errorf("leftover tables %v", r.Rows)
	}
}

func TestIntegrationBackupRestore(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	n := tempName()
	sb, ok := s.(db.SQLBackup)
	if !ok {
		t.Fatal("no SQLBackup")
	}
	t.Cleanup(func() {
		for _, d := range must(s.Databases(context.Background())) {
			if strings.HasPrefix(d, n) {
				s.Exec(context.Background(), "DROP DATABASE "+d+" CASCADE", 0)
			}
		}
	})
	run := func(sts []db.Statement, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range sts { // the UIs run them one by one, like this
			if _, err := s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%s: %v", st.Text, err)
			}
		}
	}
	must(s.Exec(ctx, "CREATE DATABASE "+n, 0))
	must(s.Exec(ctx, "CREATE TABLE "+n+".public.t (id int PRIMARY KEY, v text)", 0))
	must(s.Exec(ctx, "INSERT INTO "+n+".public.t VALUES (1, 'kept')", 0))
	loc := "nodelocal://1/manydb-tests/" + n
	run(sb.PlanBackup(n, loc))
	must(s.Exec(ctx, "UPDATE "+n+".public.t SET v = 'changed'", 0))

	run(sb.PlanRestore(n, loc, n+"_copy")) // into a new database
	if r := must(s.Exec(ctx, "SELECT v FROM "+n+"_copy.public.t", 0)); r.Rows[0][0] != "kept" {
		t.Errorf("restored copy %v", r.Rows)
	}
	run(sb.PlanRestore(n, loc, "")) // over the database: the current copy is kept aside
	if r := must(s.Exec(ctx, "SELECT v FROM "+n+".public.t", 0)); r.Rows[0][0] != "kept" {
		t.Errorf("restored %v", r.Rows)
	}
	var aside string
	for _, d := range must(s.Databases(ctx)) {
		if strings.HasPrefix(d, n+"_before_restore_") {
			aside = d
		}
	}
	if aside == "" {
		t.Fatal("the replaced copy was not kept")
	}
	if r := must(s.Exec(ctx, "SELECT v FROM "+aside+".public.t", 0)); r.Rows[0][0] != "changed" {
		t.Errorf("kept copy %v", r.Rows)
	}
	if _, err := sb.PlanBackup(n, "/tmp/x"); err == nil {
		t.Error("a bare path is not a location")
	}
}

func TestIntegrationImportUpsert(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	must(s.Exec(ctx, "DROP TABLE IF EXISTS imp_up", 0))
	must(s.Exec(ctx, "CREATE TABLE imp_up (id INT PRIMARY KEY, v TEXT)", 0))
	defer s.Exec(ctx, "DROP TABLE IF EXISTS imp_up", 0)
	must(s.Exec(ctx, "INSERT INTO imp_up VALUES (1, 'old')", 0))
	o := importer.Options{Source: "csv", Header: true, OnConflict: "update", Driver: config.Cockroach, Table: db.ObjRef{Schema: "public", Name: "imp_up"}}
	if err := importer.Run(ctx, s, strings.NewReader("id,v\n1,new\n2,two\n"), o, nil); err != nil {
		t.Fatal(err)
	}
	res := must(s.Exec(ctx, "SELECT v FROM imp_up ORDER BY id", 0))
	if got := fmt.Sprint(res.Rows); got != "[[new] [two]]" {
		t.Errorf("rows %s", got)
	}
}
