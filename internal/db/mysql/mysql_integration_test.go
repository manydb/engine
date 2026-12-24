package mysql

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"manydb/internal/config"
	"manydb/internal/db"
)

func testConn(t *testing.T) config.Connection {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_MYSQL")
	if url == "" {
		url = "mysql://manydb:manydb@127.0.0.1:53306/manydb"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func open(t *testing.T, bootstrap ...string) *session {
	t.Helper()
	c := testConn(t)
	c.Bootstrap = bootstrap
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var d db.Driver = drv{}
	if c.Driver == config.MariaDB { // MANYDB_TEST_URL_MYSQL=mariadb://... runs this suite through the MariaDB driver's configuration
		d = New(config.MariaDB, func(c *db.Capabilities) { c.Sequences = true })
	}
	s, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.(*session)
}

// tempTable returns a unique table name that is dropped when the test ends.
func tempTable(t *testing.T, s *session) string {
	t.Helper()
	name := fmt.Sprintf("manydb_test_%x", rand.Uint32())
	t.Cleanup(func() { s.db().Exec("DROP TABLE IF EXISTS " + q(name)) })
	return name
}

func exec(t *testing.T, s *session, stmt string) *db.Result {
	t.Helper()
	r, err := s.Exec(context.Background(), stmt, 0)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	return r
}

func ref(name string) db.ObjRef { return db.ObjRef{Name: name, Kind: db.KindTable} }

func TestIntegrationOpen(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.ServerInfo(), "MySQL 8") && !strings.HasPrefix(s.ServerInfo(), "MariaDB") {
		t.Errorf("server info %q", s.ServerInfo())
	}
	dbs, err := s.Databases(ctx)
	if err != nil || !contains(dbs, "manydb") {
		t.Errorf("databases %v %v", dbs, err)
	}
	if s.CurrentDatabase() != "manydb" {
		t.Errorf("current db %q", s.CurrentDatabase())
	}
	if sc, _ := s.Schemas(ctx); sc != nil || s.Caps().Schemas {
		t.Error("mysql has no schemas")
	}
}

func isNow(def string) bool {
	return strings.EqualFold(strings.TrimSuffix(def, "()"), "CURRENT_TIMESTAMP")
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

func TestIntegrationBadPassword(t *testing.T) {
	c := testConn(t)
	c.Password = "wrong"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := (drv{}).Open(ctx, c, nil); err == nil {
		t.Fatal("expected auth error")
	}
}

func TestIntegrationBootstrapEveryConnection(t *testing.T) {
	s := open(t, "SET @manydb_boot = 42")
	var wg sync.WaitGroup
	for range 4 { // SLEEP forces four distinct pooled connections
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := s.Exec(context.Background(), "SELECT @manydb_boot, SLEEP(0.3)", 0)
			if err != nil || r.Rows[0][0] != int64(42) {
				t.Errorf("bootstrap not applied: %v %v", r, err)
			}
		}()
	}
	wg.Wait()
}

func TestIntegrationCatalog(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]db.Kind{}
	for _, o := range objs {
		kinds[o.Name] = o.Kind
	}
	for name, k := range map[string]db.Kind{"customers": db.KindTable, "orders": db.KindTable, "no_pk": db.KindTable, "audit_log": db.KindTable,
		"paid_orders": db.KindView, "customer_order_count": db.KindFunction, "touch_audit": db.KindProcedure} {
		if kinds[name] != k {
			t.Errorf("object %s: kind %q want %q", name, kinds[name], k)
		}
	}

	cols, err := s.Columns(ctx, ref("customers"))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]db.Column{}
	for _, c := range cols {
		by[c.Name] = c
	}
	if len(cols) != 7 || cols[0].Name != "id" || !by["id"].PK || by["id"].Extra != "auto_increment" || !strings.HasPrefix(by["id"].Type, "int") {
		t.Errorf("customers columns %+v", cols)
	}
	// MariaDB reports int(11) and current_timestamp()
	if by["name"].Nullable || !by["email"].Nullable || by["balance"].Default != "0.00" || !isNow(by["created_at"].Default) || by["created_at"].Type != "timestamp" {
		t.Errorf("customers column details %+v", cols)
	}
	ocols, _ := s.Columns(ctx, ref("orders"))
	for _, c := range ocols {
		switch c.Name {
		case "status":
			if c.Default != "'new'" || !c.HasDef {
				t.Errorf("status default %q", c.Default)
			}
		case "customer_id":
			if c.FK == nil || c.FK.RefTable != "customers" {
				t.Errorf("customer_id fk %+v", c.FK)
			}
		}
	}

	idx, err := s.Indexes(ctx, ref("orders"))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]db.Index{}
	for _, i := range idx {
		names[i.Name] = i
	}
	if idx[0].Name != "PRIMARY" || !idx[0].Primary || !idx[0].Unique || names["orders_status_idx"].Columns[0] != "status" || names["orders_status_idx"].Unique || names["orders_status_idx"].Algorithm != "BTREE" {
		t.Errorf("orders indexes %+v", idx)
	}
	cidx, _ := s.Indexes(ctx, ref("customers"))
	if len(cidx) != 2 || cidx[1].Name != "email" || !cidx[1].Unique {
		t.Errorf("customers indexes %+v", cidx)
	}

	fks, err := s.ForeignKeys(ctx, ref("orders"))
	if err != nil || len(fks) != 1 || fks[0].Name != "fk_orders_customer" || fks[0].RefTable != "customers" || fks[0].RefSchema != "" ||
		fks[0].Columns[0] != "customer_id" || fks[0].RefColumns[0] != "id" || fks[0].OnDelete != "CASCADE" || fks[0].OnUpdate != "CASCADE" {
		t.Errorf("fks %+v %v", fks, err)
	}

	trg, err := s.Triggers(ctx, ref("orders"))
	if err != nil || len(trg) != 1 || trg[0].Name != "orders_audit" || trg[0].Timing != "AFTER" || trg[0].Event != "INSERT" || !strings.Contains(trg[0].Statement, "audit_log") {
		t.Errorf("triggers %+v %v", trg, err)
	}

	for _, o := range []db.ObjRef{ref("customers"), {Name: "paid_orders", Kind: db.KindView}, {Name: "customer_order_count", Kind: db.KindFunction}, {Name: "touch_audit", Kind: db.KindProcedure}} {
		d, err := s.DDL(ctx, o)
		if err != nil || !strings.HasPrefix(d, "CREATE") || !strings.HasSuffix(d, ";") {
			t.Errorf("ddl %s: %q %v", o.Name, d, err)
		}
	}
}

// #902: SELECT * leaves such a column out: the exports and Duplicate go by the flag.
func TestIntegrationInvisibleColumn(t *testing.T) {
	s := open(t)
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(name)+" (id int PRIMARY KEY, a varchar(20) COMMENT 'not INVISIBLE', secret int INVISIBLE)")
	cols, err := s.Columns(context.Background(), ref(name))
	if err != nil || len(cols) != 3 || cols[0].Invisible || cols[1].Invisible || !cols[2].Invisible {
		t.Fatalf("%+v %v", cols, err)
	}
	exec(t, s, "INSERT INTO "+q(name)+" (id, a, secret) VALUES (1, 'x', 7)")
	full, at, err := db.ReadWhole(context.Background(), s, ref(name), cols, []string{"id", "a"}, [][]any{{int64(1), "x"}})
	if err != nil || at[0] != 0 || len(full.Rows[0]) != 3 || db.FormatValue(full.Rows[0][2]) != "7" {
		t.Fatalf("a copy of the row needs all of it: %+v %v %v", full, at, err)
	}
}

func TestIntegrationRowsAndCount(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref("customers"), Sort: []db.Sort{{Column: "id", Desc: true}}, Limit: 2, Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 2 || r.Rows[0][0] != int64(2) || r.Rows[1][0] != int64(1) || r.Truncated {
		t.Fatalf("rows %v", r.Rows)
	}
	ann := r.Rows[1]
	json := `{"tags": ["a", "b"], "tier": "gold"}` // MySQL normalizes JSON; MariaDB keeps the text as inserted
	if s.maria {
		json = `{"tier": "gold", "tags": ["a","b"]}`
	}
	if ann[3] != "vip" || ann[4] != "120.50" || ann[6] != json {
		t.Errorf("ann %#v", ann)
	}
	if _, ok := ann[5].(time.Time); !ok {
		t.Errorf("created_at is %T", ann[5])
	}
	if r.Rows[0][2] != "bob@example.com" || r.Rows[0][3] != nil {
		t.Errorf("bob %#v", r.Rows[0])
	}
	if r.Columns[0].Type != "INT" || r.Columns[4].Type != "DECIMAL" {
		t.Errorf("types %+v", r.Columns)
	}

	any100 := db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "Contains", Value: "100%_done", Enabled: true}}}
	r, err = s.Rows(ctx, db.RowQuery{ObjRef: ref("customers"), Filters: any100})
	if err != nil || len(r.Rows) != 1 || r.Rows[0][1] != "Cy 100%_done" {
		t.Errorf("any-column filter: %v %v", r, err)
	}
	bob := db.FilterSet{Filters: []db.Filter{{Column: "name", Op: "=", Value: "Bob O'Neil", Enabled: true}}}
	r, err = s.Rows(ctx, db.RowQuery{ObjRef: ref("customers"), Filters: bob, Columns: []string{"id", "name"}})
	if err != nil || len(r.Rows) != 1 || len(r.Columns) != 2 {
		t.Errorf("= filter: %v %v", r, err)
	}

	c, err := s.Count(ctx, db.RowQuery{ObjRef: ref("customers")}, false)
	if err != nil || c.N != 3 || !c.Exact {
		t.Errorf("exact count %+v %v", c, err)
	}
	c, err = s.Count(ctx, db.RowQuery{ObjRef: ref("customers")}, true)
	if err != nil || c.N < 1 || c.Exact && c.N != 3 { // InnoDB TABLE_ROWS is a guess: only an exact answer must be 3
		t.Errorf("estimate count %+v %v", c, err)
	}
	c, err = s.Count(ctx, db.RowQuery{ObjRef: ref("customers"), Filters: any100}, true)
	if err != nil || c.N != 1 || !c.Exact {
		t.Errorf("filtered count %+v %v", c, err)
	}
	c, err = s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "paid_orders", Kind: db.KindView}}, true)
	if err != nil || c.N != 2 || !c.Exact {
		t.Errorf("view count %+v %v", c, err)
	}
}

func TestIntegrationExecValues(t *testing.T) {
	s := open(t, "SET SESSION sql_mode = ''") // allows zero dates
	asJSON := "CAST('{\"a\":1}' AS JSON)"
	if s.maria { // MariaDB has no CAST AS JSON and stores the text unchanged
		asJSON = "'{\"a\": 1}'"
	}
	r := exec(t, s, "SELECT CAST(1 AS DECIMAL(10,2)), CAST(-1 AS SIGNED), CAST(1 AS UNSIGNED), 1.5e0, 'x', X'01ff', DATE '2024-01-02', TIMESTAMP '2024-01-02 03:04:05', NULL, "+asJSON+", TIME '12:30:00'")
	want := []any{"1.00", int64(-1), uint64(1), 1.5, "x", []byte{1, 0xff}, db.Day(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)), time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), nil, `{"a": 1}`, "12:30:00"}
	if s.maria { // MariaDB types CAST(.. AS UNSIGNED) as an unsigned INT, which the driver reads as int64
		want[2], want[9] = int64(1), `{"a": 1}`
	}
	for i, w := range want {
		if fmt.Sprintf("%#v", r.Rows[0][i]) != fmt.Sprintf("%#v", w) {
			t.Errorf("col %d (%s): got %#v want %#v", i, r.Columns[i].Type, r.Rows[0][i], w)
		}
	}

	tbl := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(tbl)+" (id INT PRIMARY KEY, flag TINYINT(1), big BIGINT UNSIGNED, d DATE, dt DATETIME, bin VARBINARY(4), txt TEXT, e ENUM('a','b'), st SET('x','y'), bt BIT(8))")
	exec(t, s, "INSERT INTO "+q(tbl)+" VALUES (1, 1, 18446744073709551615, '0000-00-00', '2024-05-06 07:08:09', 'ab', 'hello', 'b', 'x,y', b'101')")
	r = exec(t, s, "SELECT * FROM "+q(tbl))
	want = []any{int64(1), int64(1), uint64(18446744073709551615), "0000-00-00", time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC), []byte("ab"), "hello", "b", "x,y", uint64(5)}
	for i, w := range want {
		if fmt.Sprintf("%#v", r.Rows[0][i]) != fmt.Sprintf("%#v", w) {
			t.Errorf("col %d (%s): got %#v want %#v", i, r.Columns[i].Type, r.Rows[0][i], w)
		}
	}
}

func TestIntegrationExecLimitAndWrite(t *testing.T) {
	s := open(t)
	r, err := s.Exec(context.Background(), "SELECT * FROM customers ORDER BY id", 2)
	if err != nil || len(r.Rows) != 2 || !r.Truncated || !r.HasRows || r.Duration <= 0 {
		t.Fatalf("limit: %+v %v", r, err)
	}
	r, _ = s.Exec(context.Background(), "SELECT * FROM customers", 3)
	if len(r.Rows) != 3 || r.Truncated {
		t.Errorf("exact limit: %+v", r)
	}
	// a truncated read closes its connection; the pool must keep working
	if r = exec(t, s, "SELECT 1"); r.Rows[0][0] != int64(1) {
		t.Errorf("after truncate: %v", r.Rows)
	}

	tbl := tempTable(t, s)
	r = exec(t, s, "CREATE TABLE "+q(tbl)+" (a INT)")
	if r.HasRows || r.Affected != 0 {
		t.Errorf("create: %+v", r)
	}
	r = exec(t, s, "INSERT INTO "+q(tbl)+" VALUES (1),(2),(3)")
	if r.HasRows || r.Affected != 3 || r.Message != "3 rows affected" {
		t.Errorf("insert: %+v", r)
	}
	r = exec(t, s, "UPDATE "+q(tbl)+" SET a = 9 WHERE a = 1")
	if r.Affected != 1 || r.Message != "1 row affected" {
		t.Errorf("update: %+v", r)
	}
	if _, err := s.Exec(context.Background(), "SELEKT 1", 0); err == nil {
		t.Error("syntax error expected")
	}
}

type driverLog struct{ lines []string }

func (l *driverLog) Print(v ...any) { l.lines = append(l.lines, fmt.Sprint(v...)) }

// The driver logs a connection the server closed to stderr, which lands in the middle of the terminal UI's screen.
func TestIntegrationLostConnectionLogsNothing(t *testing.T) {
	l := &driverLog{}
	gomysql.SetLogger(l)
	s := open(t)
	other := open(t)
	id := exec(t, s, "SELECT CONNECTION_ID()").Rows[0][0]
	exec(t, other, "KILL "+db.FormatValue(id))
	time.Sleep(200 * time.Millisecond)
	exec(t, s, "SELECT 1")
	if len(l.lines) > 0 {
		t.Errorf("the driver logged %q", l.lines)
	}
}

func TestIntegrationCancel(t *testing.T) {
	s := open(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err := s.Exec(ctx, "SELECT SLEEP(5)", 0)
	if err == nil || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("cancel: err=%v after %v", err, time.Since(start))
	}
	// the server ends it too: a closed socket alone leaves the statement running, and commits a write
	var n int
	if err := s.db().QueryRow("SELECT COUNT(*) FROM information_schema.processlist WHERE info LIKE 'SELECT SLEEP(5)%'").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d still running on the server (%v)", n, err)
	}
	// an UPDATE with parameters, which used to be saved seconds after its cancel
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(name)+" (id INT PRIMARY KEY, a INT)")
	exec(t, s, "INSERT INTO "+q(name)+" VALUES (1, 1)")
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, err := s.db().ExecContext(ctx, "UPDATE "+q(name)+" SET a = ? WHERE SLEEP(1) = 0", 2); err == nil {
		t.Error("the cancelled update succeeded")
	}
	time.Sleep(1200 * time.Millisecond)
	if r := exec(t, s, "SELECT a FROM "+q(name)); r.Rows[0][0] != int64(1) {
		t.Errorf("the cancelled update was saved: %v", r.Rows)
	}
	// a CALL and a trigger, where the process list names the statement inside
	proc, tr := name+"_p", name+"_t"
	exec(t, s, "CREATE PROCEDURE "+q(proc)+"() BEGIN DO SLEEP(1); UPDATE "+q(name)+" SET a = 3; END")
	defer exec(t, s, "DROP PROCEDURE "+q(proc))
	exec(t, s, "CREATE TRIGGER "+q(tr)+" BEFORE INSERT ON "+q(name)+" FOR EACH ROW BEGIN DO SLEEP(1); SET NEW.a = 4; END")
	for _, st := range []string{"CALL " + q(proc) + "()", "INSERT INTO " + q(name) + " VALUES (2, 2)"} {
		ctx, cancel = context.WithCancel(context.Background())
		time.AfterFunc(300*time.Millisecond, cancel)
		if _, err := s.db().ExecContext(ctx, st); err == nil {
			t.Errorf("%s: the cancelled statement succeeded", st)
		}
		time.Sleep(1200 * time.Millisecond)
		if r := exec(t, s, "SELECT COUNT(*) FROM "+q(name)+" WHERE a = 1"); r.Rows[0][0] != int64(1) {
			t.Errorf("%s: saved after its cancel", st)
		}
		if r := exec(t, s, "SELECT COUNT(*) FROM "+q(name)); r.Rows[0][0] != int64(1) {
			t.Errorf("%s: saved after its cancel", st)
		}
	}
	// the pool keeps working, repeatedly
	for range 6 {
		if r, err := s.Exec(context.Background(), "SELECT 1", 0); err != nil || r.Rows[0][0] != int64(1) {
			t.Fatalf("after cancel: %v %v", r, err)
		}
	}
	// cancelling a table browse stops it too
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: ref("customers")}); err == nil {
		t.Error("cancelled Rows succeeded")
	}
}

// A pinned tab knows whether a transaction is open after DDL, also one that failed, and without autocommit.
func TestIntegrationDDLEndsTheTransaction(t *testing.T) {
	s, ctx := open(t), context.Background()
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(name)+" (id INT PRIMARY KEY)")
	for i, c := range []struct {
		stmts []string
		open  bool
	}{
		{[]string{"BEGIN", "INSERT"}, true},
		{[]string{"BEGIN", "INSERT", "ALTER TABLE " + q(name) + " COMMENT 'x'"}, false},
		{[]string{"BEGIN", "INSERT", "ALTER TABLE " + q(name+"_gone") + " COMMENT 'x'"}, false},
		{[]string{"BEGIN", "INSERT", "ALTER TABEL x"}, true},
		{[]string{"BEGIN", "INSERT", "CREATE TEMPORARY TABLE " + q(name+"_tmp") + " (a INT)"}, true},
		{[]string{"SET autocommit = 0", "ALTER TABLE " + q(name) + " COMMENT 'y'", "INSERT"}, true},
		{[]string{"SET autocommit = 0", "INSERT", "ALTER TABLE " + q(name) + " COMMENT 'z'"}, false},
	} {
		p, err := s.Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range c.stmts {
			if st == "INSERT" {
				st = fmt.Sprintf("INSERT INTO %s VALUES (%d)", q(name), i)
			}
			p.Exec(ctx, st, 0)
		}
		if got := p.(db.TxReporter).InTx(); got != c.open {
			t.Errorf("%q: open %v", c.stmts, got)
		}
		p.Close() // rolls back what is open
		if r := exec(t, s, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE id = %d", q(name), i)); r.Rows[0][0] == int64(1) == c.open {
			t.Errorf("%q: saved %v", c.stmts, r.Rows[0][0])
		}
	}
}

// The rights that SHOW GRANTS lists as ALL ... WITH GRANT OPTION go in one change and come back in one.
func TestIntegrationAllWithGrantOption(t *testing.T) {
	s, ctx := open(t), context.Background()
	who := db.User{Name: "manydb_it_all", Host: "%"}
	exec(t, s, "DROP USER IF EXISTS manydb_it_all")
	exec(t, s, "CREATE USER manydb_it_all")
	defer exec(t, s, "DROP USER manydb_it_all")
	g := db.Grant{Object: "manydb_it_all.*", Privs: []string{"ALL", "GRANT OPTION"}}
	for _, kind := range []string{"grant", "revoke"} {
		stmts, err := s.PlanUser(db.UserChange{Kind: kind, User: who, Grant: g})
		if err != nil {
			t.Fatal(err)
		}
		err = s.Apply(ctx, stmts)
		if denied := new(gomysql.MySQLError); s.maria && kind == "grant" && errors.As(err, &denied) && denied.Number == 1044 {
			t.Skip("the test user has no GRANT OPTION on MariaDB: run it as root there")
		} else if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		us, err := s.Users(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range us {
			if u.Name == who.Name && (len(u.Grants) == 1 && slices.Equal(u.Grants[0].Privs, g.Privs)) != (kind == "grant") {
				t.Errorf("after %s: %+v", kind, u.Grants)
			}
		}
	}
}

func TestIntegrationProcesses(t *testing.T) {
	s := open(t)
	ps, err := s.Processes(context.Background())
	if err != nil {
		t.Fatalf("processes %v %v", ps, err)
	}
	// #455: what waits for work is no statement that a cancel has left running, nor is the reading of the list
	for _, p := range ps {
		if p.Idle != (p.Query == "") || p.State == "Sleep" && !p.Idle {
			t.Errorf("listed as %+v", p)
		}
	}
	c, err := s.db().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var own string
	if err := c.QueryRowContext(context.Background(), "SELECT CONNECTION_ID()").Scan(&own); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := find(context.Background(), c, own); ok || err != nil {
		t.Errorf("the connection that reads the list is in it, or %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Exec(context.Background(), "SELECT SLEEP(10) /* manydb-kill-me */", 0)
		done <- err
	}()
	var id string
	for range 40 {
		time.Sleep(100 * time.Millisecond)
		ps, _ = s.Processes(context.Background())
		for _, p := range ps {
			if strings.Contains(p.Query, "manydb-kill-me") && !p.Idle {
				id = p.ID
			}
		}
		if id != "" {
			break
		}
	}
	if id == "" {
		t.Fatal("sleeping query not listed")
	}
	if err := s.Kill(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done: // KILL QUERY makes SLEEP return early (with a result or an error)
	case <-time.After(3 * time.Second):
		t.Fatal("killed query still running")
	}
	if err := s.Kill(context.Background(), "1; DROP TABLE x"); err == nil {
		t.Error("bad id accepted")
	}
}

// #488: KILL QUERY does nothing to a connection that is asleep: it has to be ended to free its locks, and only when the
// user was told so.
func TestIntegrationKillSleeping(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	tbl := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(tbl)+" (id INT PRIMARY KEY, v VARCHAR(20)) ENGINE=InnoDB")
	exec(t, s, "INSERT INTO "+q(tbl)+" VALUES (5, 'a')")
	pin := func() (db.Session, string) {
		p, err := s.Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		r, err := p.Exec(ctx, "SELECT CONNECTION_ID()", 0)
		if err != nil {
			t.Fatal(err)
		}
		return p, db.FormatValue(r.Rows[0][0])
	}
	find := func(id string) *db.ProcessInfo {
		ps, err := s.Processes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			if p.ID == id {
				return &p
			}
		}
		return nil
	}
	holder, id := pin()
	for _, stmt := range []string{"BEGIN", "UPDATE " + q(tbl) + " SET v = 'locked' WHERE id = 5"} {
		if _, err := holder.Exec(ctx, stmt, 0); err != nil {
			t.Fatal(err)
		}
	}
	if p := find(id); p == nil || !p.Ends || p.State != "Sleep" || !strings.Contains(p.Note, "ends the connection") {
		t.Fatalf("listed as %+v", p)
	}
	if err := s.Kill(ctx, id); err == nil || !strings.Contains(err.Error(), "its statement has ended") || find(id) == nil {
		t.Errorf("Kill, which was only asked to stop a statement: %v", err)
	}
	exec(t, s, "KILL QUERY "+id) // of another client: MariaDB shows the connection as Killed from now on, and it stays
	if p := find(id); p == nil || !p.Ends {
		t.Fatalf("after a KILL QUERY listed as %+v", p)
	}
	if err := db.EndProcess(ctx, s, id, true); err != nil {
		t.Fatal(err)
	}
	if p := find(id); p != nil {
		t.Errorf("still there: %+v", p)
	}
	other, _ := pin()
	for _, stmt := range []string{"SET innodb_lock_wait_timeout = 2", "UPDATE " + q(tbl) + " SET v = 'x' WHERE id = 5 AND v = 'a'"} {
		if r, err := other.Exec(ctx, stmt, 0); err != nil || strings.HasPrefix(stmt, "UPDATE") && r.Affected != 1 {
			t.Errorf("the lock is still held, or the change was kept: %+v %v", r, err)
		}
	}
	for _, ends := range []bool{false, true} {
		if err := db.EndProcess(ctx, s, id, ends); err == nil || !strings.Contains(err.Error(), "no such process") {
			t.Errorf("gone, ends %v: %v", ends, err)
		}
	}

	// a connection that runs a statement again by now is not ended
	busy, id := pin()
	done := make(chan error, 1)
	go func() { _, err := busy.Exec(ctx, "SELECT SLEEP(20) /* qa_fix_proc */", 0); done <- err }()
	for i := 0; i < 50 && find(id).Ends; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if p := find(id); p.Ends || !strings.Contains(p.Note, "the connection stays") {
		t.Errorf("listed as %+v", p)
	}
	if err := db.EndProcess(ctx, s, id, true); err == nil || !strings.Contains(err.Error(), "not asleep any more") {
		t.Errorf("%v", err)
	}
	if err := s.Kill(ctx, id); err != nil {
		t.Error(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the statement still runs")
	}
	if r, err := busy.Exec(ctx, "SELECT CONNECTION_ID()", 0); err != nil || db.FormatValue(r.Rows[0][0]) != id {
		t.Errorf("its connection: %+v %v", r, err)
	}
}

func TestIntegrationPlanApply(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	tbl := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(tbl)+" (id INT PRIMARY KEY, name VARCHAR(20), d DATE, amount DECIMAL(10,2), made DATETIME, n INT DEFAULT 5)")
	o := ref(tbl)
	apply := func(changes ...db.Change) {
		t.Helper()
		st, err := s.Plan(changes)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	// string args against integer / date / decimal columns
	apply(db.Change{Kind: db.Insert, ObjRef: o, Set: []db.KeyVal{{Col: "id", Val: "7"}, {Col: "name", Val: "it's"}, {Col: "d", Val: "2024-01-02"}, {Col: "amount", Val: "12.50"},
		{Col: "made", Val: db.Expr("NOW()")}, {Col: "n", Val: db.Default}}})
	apply(db.Change{Kind: db.Update, ObjRef: o, Key: []db.KeyVal{{Col: "id", Val: "7"}}, Set: []db.KeyVal{{Col: "name", Val: db.Empty}, {Col: "amount", Val: db.Null}, {Col: "d", Val: "2025-03-04"}}})
	r := exec(t, s, "SELECT id, name, d, amount, n FROM "+q(tbl))
	if len(r.Rows) != 1 || r.Rows[0][0] != int64(7) || r.Rows[0][1] != "" || r.Rows[0][2] != db.Day(time.Date(2025, 3, 4, 0, 0, 0, 0, time.UTC)) || r.Rows[0][3] != nil || r.Rows[0][4] != int64(5) {
		t.Errorf("after update: %#v", r.Rows)
	}
	apply(db.Change{Kind: db.Delete, ObjRef: o, Key: []db.KeyVal{{Col: "id", Val: "7"}}})
	if r = exec(t, s, "SELECT COUNT(*) FROM "+q(tbl)); r.Rows[0][0] != int64(0) {
		t.Errorf("after delete: %v", r.Rows)
	}

	// a failing statement rolls back the earlier ones
	st, _ := s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: o, Set: []db.KeyVal{{Col: "id", Val: "1"}}},
		{Kind: db.Insert, ObjRef: o, Set: []db.KeyVal{{Col: "id", Val: "1"}}},
	})
	if err := s.Apply(ctx, st); err == nil {
		t.Fatal("duplicate key accepted")
	}
	if r = exec(t, s, "SELECT COUNT(*) FROM "+q(tbl)); r.Rows[0][0] != int64(0) {
		t.Errorf("not rolled back: %v", r.Rows)
	}
}

// tableDef loads the editable structure the way the UI does.
func tableDef(t *testing.T, s *session, name string) *db.TableDef {
	t.Helper()
	ctx := context.Background()
	cols, err := s.Columns(ctx, ref(name))
	if err != nil {
		t.Fatal(err)
	}
	idx, _ := s.Indexes(ctx, ref(name))
	fks, _ := s.ForeignKeys(ctx, ref(name))
	def := &db.TableDef{Name: name, Columns: cols, Indexes: idx, ForeignKeys: fks}
	for _, c := range cols {
		if c.PK {
			def.PrimaryKey = append(def.PrimaryKey, c.Name)
		}
	}
	return def
}

func TestIntegrationPlanTable(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	tbl := tempTable(t, s)
	renamed := tbl + "_r"
	t.Cleanup(func() { s.db().Exec("DROP TABLE IF EXISTS " + q(renamed)) })

	create := &db.TableDef{Name: tbl,
		Columns: []db.Column{
			{Name: "id", Type: "int", Extra: "auto_increment"},
			{Name: "label", Type: "varchar(30)", Nullable: true, Default: "'x'"},
			{Name: "cust", Type: "int", Nullable: true},
			{Name: "stamp", Type: "timestamp", Default: "CURRENT_TIMESTAMP", Extra: "on update CURRENT_TIMESTAMP"},
		},
		PrimaryKey:  []string{"id"},
		Indexes:     []db.Index{{Name: "label_idx", Columns: []string{"label"}}},
		ForeignKeys: []db.ForeignKey{{Name: "fk_" + tbl, Columns: []string{"cust"}, RefTable: "customers", RefColumns: []string{"id"}, OnDelete: "SET NULL", OnUpdate: "CASCADE"}}}
	st, err := s.PlanTable(nil, create)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("%s: %v", st[0].Text, err)
	}

	// the structure we created reads back, and diffing it with itself plans nothing
	loaded := tableDef(t, s, tbl)
	if got := loaded.Columns[3]; !isNow(got.Default) || !strings.EqualFold(strings.Replace(got.Extra, "()", "", 1), "on update CURRENT_TIMESTAMP") {
		t.Errorf("stamp column %+v", got)
	}
	if loaded.Columns[1].Default != "'x'" || len(loaded.ForeignKeys) != 1 || loaded.ForeignKeys[0].OnDelete != "SET NULL" {
		t.Errorf("loaded %+v", loaded)
	}
	if st, err := s.PlanTable(loaded, tableDef(t, s, tbl)); err != nil || len(st) != 0 {
		t.Errorf("self diff: %v %v", st, err)
	}

	// alter: rename + retype label, add a column first, move stamp up, new index, drop FK, rename table
	next := tableDef(t, s, tbl)
	next.Columns = []db.Column{
		{Name: "added", Type: "int", Nullable: true, Default: "7"},
		next.Columns[0],
		next.Columns[3],
		next.Columns[1],
		next.Columns[2],
	}
	next.Columns[3].Name, next.Columns[3].Type, next.Columns[3].Default = "title", "varchar(80)", "'y'"
	next.Indexes = []db.Index{{Name: "label_idx", Columns: []string{"title"}}, {Name: "added_idx", Columns: []string{"added"}, Unique: true}}
	next.ForeignKeys = nil
	next.Name = renamed
	st, err = s.PlanTable(loaded, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		for _, x := range st {
			t.Log(x.Text)
		}
		t.Fatal(err)
	}
	got := tableDef(t, s, renamed)
	var names []string
	for _, c := range got.Columns {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "added,id,stamp,title,cust" {
		t.Errorf("column order %v", names)
	}
	if got.Columns[3].Type != "varchar(80)" || got.Columns[3].Default != "'y'" || got.Columns[0].Default != "7" || len(got.ForeignKeys) != 0 {
		t.Errorf("altered %+v", got)
	}
	var ix []string
	for _, i := range got.Indexes {
		ix = append(ix, fmt.Sprintf("%s:%v:%v", i.Name, i.Columns, i.Unique))
	}
	if strings.Join(ix, " ") != "PRIMARY:[id]:true added_idx:[added]:true label_idx:[title]:false" {
		t.Errorf("indexes %v", ix)
	}

	// add a foreign key back and change the primary key
	again := tableDef(t, s, renamed)
	again.ForeignKeys = []db.ForeignKey{{Name: "fk2_" + tbl, Columns: []string{"cust"}, RefTable: "customers", RefColumns: []string{"id"}}}
	again.Columns[4].Nullable = true
	st, err = s.PlanTable(got, again)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if fks := tableDef(t, s, renamed).ForeignKeys; len(fks) != 1 || fks[0].Name != "fk2_"+tbl {
		t.Errorf("fks %+v", fks)
	}

	// dropping a column
	drop := tableDef(t, s, renamed)
	drop.Columns = drop.Columns[:4]
	drop.ForeignKeys = nil
	st, _ = s.PlanTable(tableDef(t, s, renamed), drop)
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if cols := tableDef(t, s, renamed).Columns; len(cols) != 4 {
		t.Errorf("after drop %+v", cols)
	}
}

func TestIntegrationPlanAdmin(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	tbl := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(tbl)+" (id INT PRIMARY KEY AUTO_INCREMENT, v VARCHAR(5))")
	exec(t, s, "INSERT INTO "+q(tbl)+" (v) VALUES ('a'),('b')")
	run := func(op db.AdminOp, r db.ObjRef, opts map[string]string) {
		t.Helper()
		st, err := s.PlanAdmin(op, r, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%s: %v", st[0].Text, err)
		}
	}
	count := func(name string) int64 {
		return exec(t, s, "SELECT COUNT(*) FROM "+q(name)).Rows[0][0].(int64)
	}
	clone, moved := tbl+"_c", tbl+"_m"
	t.Cleanup(func() {
		s.db().Exec("DROP TABLE IF EXISTS " + q(clone))
		s.db().Exec("DROP TABLE IF EXISTS " + q(moved))
	})
	run(db.OpClone, ref(tbl), map[string]string{"new_name": clone})
	if count(clone) != 0 {
		t.Error("structure-only clone has rows")
	}
	run(db.OpDropObject, ref(clone), nil)
	run(db.OpClone, ref(tbl), map[string]string{"new_name": clone, "with_data": "true"})
	if count(clone) != 2 {
		t.Error("clone with data lost rows")
	}
	run(db.OpRenameObject, ref(clone), map[string]string{"new_name": moved})
	if count(moved) != 2 {
		t.Error("rename lost rows")
	}
	run(db.OpTruncate, ref(tbl), nil)
	if count(tbl) != 0 {
		t.Error("truncate left rows")
	}
	run(db.OpDropObject, ref(tbl), nil)
	if _, err := s.Exec(ctx, "SELECT 1 FROM "+q(tbl), 0); err == nil {
		t.Error("table still exists")
	}
}

func TestIntegrationDatabases(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := fmt.Sprintf("manydb_test_%x", rand.Uint32())
	t.Cleanup(func() { s.db().Exec("DROP DATABASE IF EXISTS " + q(name)) })
	st, err := s.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: name}, map[string]string{"encoding": "utf8mb4", "collation": "utf8mb4_unicode_ci"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if dbs, _ := s.Databases(ctx); !contains(dbs, name) {
		t.Fatal("new database not listed")
	}
	if err := s.UseDatabase(ctx, name); err != nil {
		t.Fatal(err)
	}
	if s.CurrentDatabase() != name {
		t.Errorf("current %q", s.CurrentDatabase())
	}
	// every pooled connection is on the new database, not just one
	for range 3 {
		if r := exec(t, s, "SELECT DATABASE(), SLEEP(0.1)"); r.Rows[0][0] != name {
			t.Errorf("connection on %v", r.Rows[0][0])
		}
	}
	exec(t, s, "CREATE TABLE only_here (a INT)")
	if objs, _ := s.Objects(ctx, ""); len(objs) != 1 || objs[0].Name != "only_here" {
		t.Errorf("objects %+v", objs)
	}
	if _, err := s.Exec(ctx, "USE `manydb`", 0); err != nil || s.CurrentDatabase() != "manydb" {
		t.Errorf("USE statement: %v, current %q", err, s.CurrentDatabase())
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: name, Name: "only_here"}}); err != nil {
		t.Errorf("schema-qualified browse: %v", err)
	}
	if err := s.UseDatabase(ctx, "manydb_does_not_exist"); err == nil || s.CurrentDatabase() != "manydb" {
		t.Errorf("bad database: %v, current %q", err, s.CurrentDatabase())
	}
	st, _ = s.PlanAdmin(db.OpDropDatabase, db.ObjRef{Name: name}, nil)
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationScripts(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	want := map[db.ScriptKind]string{
		db.ScriptDrop:      "DROP TABLE `customers`;",
		db.ScriptTruncate:  "TRUNCATE TABLE `customers`;",
		db.ScriptSelectTop: "SELECT * FROM `customers` LIMIT 100;",
	}
	for k, w := range want {
		if got, err := s.Script(ctx, k, ref("customers")); err != nil || got != w {
			t.Errorf("%s: %q %v", k, got, err)
		}
	}
	if got, err := s.Script(ctx, db.ScriptCreate, ref("customers")); err != nil || !strings.HasPrefix(got, "CREATE TABLE `customers`") {
		t.Errorf("create: %q %v", got, err)
	}
	if got, _ := s.Script(ctx, db.ScriptDrop, db.ObjRef{Name: "paid_orders", Kind: db.KindView}); got != "DROP VIEW `paid_orders`;" {
		t.Errorf("drop view: %q", got)
	}
}

// Comments, collations, generated columns and functional indexes survive a structure edit and a copy.
func TestIntegrationPlanTableKeepsAttributes(t *testing.T) {
	s := open(t)
	if s.maria {
		t.Skip("MySQL-only syntax (functional index, NOT NULL generated column); internal/db/mariadb covers the MariaDB equivalent")
	}
	ctx := context.Background()
	tbl := tempTable(t, s)
	copied := tbl + "_c"
	t.Cleanup(func() { s.db().Exec("DROP TABLE IF EXISTS " + q(copied)) })
	exec(t, s, "CREATE TABLE "+q(tbl)+` (id INT PRIMARY KEY, a VARCHAR(10) COLLATE utf8mb4_bin COMMENT 'it''s a \\ note',
		g VARCHAR(30) AS (concat(a, 'x''y')) VIRTUAL COMMENT 'gen', h INT AS (length(a) + 1) STORED NOT NULL, INDEX fx ((lower(a))))`)
	loaded := tableDef(t, s, tbl)
	if st, err := s.PlanTable(loaded, tableDef(t, s, tbl)); err != nil || len(st) != 0 {
		t.Fatalf("self diff: %v %v", st, err)
	}
	next := tableDef(t, s, tbl)
	next.Columns[1].Type = strings.Replace(next.Columns[1].Type, "(10)", "(20)", 1)
	next.Columns[2].Type = strings.Replace(next.Columns[2].Type, "(30)", "(40)", 1)
	next.Columns[3].Type = "bigint"
	next.Indexes[1].Unique = true // forces DROP INDEX + ADD of the functional index
	st, err := s.PlanTable(loaded, next)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("%v\n%s", err, st[0].Text)
	}
	check := func(name string) {
		t.Helper()
		got := tableDef(t, s, name)
		c := got.Columns
		if c[1].Type != "varchar(20) COLLATE utf8mb4_bin" || c[1].Extra != `COMMENT 'it''s a \\ note'` {
			t.Errorf("%s a: %+v", name, c[1])
		}
		if c[2].Extra != "GENERATED ALWAYS AS (concat(`a`,_utf8mb4'x\\'y')) VIRTUAL COMMENT 'gen'" || c[2].Type != "varchar(40)" {
			t.Errorf("%s g: %+v", name, c[2])
		}
		if c[3].Extra != "GENERATED ALWAYS AS ((length(`a`) + 1)) STORED" || c[3].Type != "bigint" || c[3].Nullable {
			t.Errorf("%s h: %+v", name, c[3])
		}
		if ix := got.Indexes[1]; ix.Name != "fx" || !ix.Unique || strings.Join(ix.Columns, ",") != "(lower(`a`))" {
			t.Errorf("%s index: %+v", name, ix)
		}
	}
	check(tbl)
	exec(t, s, "INSERT INTO "+q(tbl)+" (id, a) VALUES (1, 'q')")
	if r := exec(t, s, "SELECT g, h FROM "+q(tbl)); r.Rows[0][0] != "qx'y" || r.Rows[0][1] != int64(2) {
		t.Errorf("generated values %v", r.Rows)
	}

	cp := tableDef(t, s, tbl)
	cp.Name = copied
	if st, err = s.PlanTable(nil, cp); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("%v\n%s", err, st[0].Text)
	}
	check(copied)
}

func TestIntegrationApplyDDLStopsAndReports(t *testing.T) {
	s := open(t)
	tbl := tempTable(t, s)
	err := s.Apply(context.Background(), []db.Statement{
		{Text: "CREATE TABLE " + q(tbl) + " (id INT)"},
		{Text: "ALTER TABLE " + q(tbl) + " ADD COLUMN nope NOT_A_TYPE"},
		{Text: "ALTER TABLE " + q(tbl) + " ADD COLUMN never INT"},
	})
	if err == nil || !strings.Contains(err.Error(), "statement 2") || !strings.Contains(err.Error(), "1 of 3 statements were already applied") {
		t.Fatalf("error %v", err)
	}
	if cols := tableDef(t, s, tbl).Columns; len(cols) != 1 {
		t.Errorf("columns after partial batch %+v", cols)
	}
}

func TestIntegrationUsers(t *testing.T) {
	us, err := open(t).Users(context.Background())
	if err != nil || len(us) == 0 {
		t.Fatalf("users %v %v", us, err)
	}
}

// #13: routines and triggers with ';' in their body run without DELIMITER, and the edit scripts replace them in place.
func TestIntegrationEditRoutinesAndTriggers(t *testing.T) {
	s, ctx := open(t), context.Background()
	run := func(text string) {
		t.Helper()
		for _, st := range db.FinishRoutineSwap("mysql", db.Split("mysql", text)) {
			if _, err := s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%v\n%s", err, st.Text)
			}
		}
	}
	tbl := tempTable(t, s)
	proc, fn, trg := tbl+"_p", tbl+"_f", tbl+"_t"
	t.Cleanup(func() {
		s.db().Exec("DROP PROCEDURE IF EXISTS " + q(proc))
		s.db().Exec("DROP FUNCTION IF EXISTS " + q(fn))
	})
	run("CREATE TABLE " + q(tbl) + " (id INT PRIMARY KEY, a INT, b INT);\n" +
		"CREATE PROCEDURE " + q(proc) + "(n INT) BEGIN IF n > 0 THEN INSERT INTO " + q(tbl) + " (id) VALUES (n); END IF; SELECT 1; END;\n" +
		"CREATE FUNCTION " + q(fn) + "() RETURNS INT DETERMINISTIC BEGIN DECLARE x INT; SET x = CASE WHEN 1 THEN 10 END; RETURN x; END;\n" +
		"CREATE TRIGGER " + q(trg) + " BEFORE INSERT ON " + q(tbl) + " FOR EACH ROW BEGIN SET NEW.a = 1; SET NEW.b = 2; END;")

	for _, ref := range []db.ObjRef{{Name: proc, Kind: db.KindProcedure}, {Name: fn, Kind: db.KindFunction}} {
		ddl, err := s.DDL(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		run(strings.NewReplacer("VALUES (n)", "VALUES (n + 100)", "THEN 10", "THEN 20").Replace(db.EditableDDL("mysql", ref, ddl)))
	}
	ref := db.ObjRef{Name: tbl, Kind: db.KindTable}
	trs, err := s.Triggers(ctx, ref)
	if err != nil || len(trs) != 1 {
		t.Fatalf("%v %+v", err, trs)
	}
	run(strings.Replace(db.TriggerSQL("mysql", ref, trs[0]), "NEW.b = 2", "NEW.b = 3", 1))

	run("CALL " + q(proc) + "(5)")
	var id, a, b, f, left int
	if err := s.db().QueryRow("SELECT id, a, b, "+q(fn)+"() FROM "+q(tbl)).Scan(&id, &a, &b, &f); err != nil {
		t.Fatal(err)
	}
	if id != 105 || a != 1 || b != 3 || f != 20 {
		t.Errorf("id %d a %d b %d f %d, want 105 1 3 20", id, a, b, f)
	}
	if err := s.db().QueryRow("SELECT COUNT(*) FROM information_schema.routines WHERE ROUTINE_NAME LIKE '%\\_\\_manydb\\_new'").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d temporary routines left (%v)", left, err)
	}
}

func save(s db.Session, ch ...db.Change) error {
	st, err := s.Plan(ch)
	if err != nil {
		return err
	}
	return s.Apply(context.Background(), st)
}

// #61: a write with RETURNING (MariaDB), or a procedure that answers before it writes, is completed when only the first rows are shown.
func TestIntegrationCutWriteIsCompleted(t *testing.T) {
	s := open(t)
	name := tempTable(t, s)
	fill := "INSERT INTO " + name + " SELECT x.n * 1000 + y.n * 10 + z.n, REPEAT('x', 200) FROM " + digits(100) + " x, " + digits(100) + " y, " + digits(3) + " z"
	exec(t, s, "CREATE TABLE "+name+" (id int, pad char(200))")
	exec(t, s, fill)
	if s.maria {
		r, err := s.Exec(context.Background(), "DELETE FROM "+name+" RETURNING *", 300)
		if err != nil || len(r.Rows) != 300 || !r.Truncated {
			t.Fatalf("%v", err)
		}
		if n := exec(t, s, "SELECT count(*) FROM "+name).Rows[0][0]; n != int64(0) {
			t.Errorf("%v rows are still there", n)
		}
		exec(t, s, fill)
	}
	exec(t, s, "CREATE PROCEDURE "+name+"_p() BEGIN SELECT * FROM "+name+"; DELETE FROM "+name+"; END")
	t.Cleanup(func() { s.db().Exec("DROP PROCEDURE " + name + "_p") })
	if _, err := s.Exec(context.Background(), "CALL "+name+"_p()", 300); err != nil {
		t.Fatal(err)
	}
	if n := exec(t, s, "SELECT count(*) FROM "+name).Rows[0][0]; n != int64(0) {
		t.Errorf("after the procedure %v rows are still there", n)
	}
}

// digits is a derived table with the numbers 0 to n-1.
func digits(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("SELECT %d AS n", i)
	}
	return "(" + strings.Join(parts, " UNION ALL ") + ")"
}

// #64: a save of a row that is gone fails and leaves nothing behind. MySQL counts changed rows, not found ones, so
// saving the same value must still pass.
func TestIntegrationSaveOfMissingRowFails(t *testing.T) {
	s := open(t)
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, v varchar(20), up int, FOREIGN KEY (up) REFERENCES "+name+"(id) ON DELETE CASCADE)")
	exec(t, s, "INSERT INTO "+name+" VALUES (1, 'a', NULL), (2, 'b', NULL), (3, 'c', 2)")
	upd := func(id int64, v string) db.Change {
		return db.Change{Kind: db.Update, ObjRef: ref(name), Key: []db.KeyVal{{Col: "id", Val: id}}, Set: []db.KeyVal{{Col: "v", Val: v}}}
	}
	del := func(id int64) db.Change {
		return db.Change{Kind: db.Delete, ObjRef: ref(name), Key: []db.KeyVal{{Col: "id", Val: id}}}
	}
	pin, err := s.Pin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for _, x := range []db.Session{s, pin} {
		if err := save(x, upd(1, "a")); err != nil {
			t.Errorf("same value: %v", err)
		}
		for _, ch := range []db.Change{upd(99, "x"), del(99)} {
			if err := save(x, ch); !errors.Is(err, db.ErrRowGone) {
				t.Errorf("%+v: %v", ch, err)
			}
		}
	}
	if err := save(s, upd(1, "changed"), upd(99, "x")); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("%v", err)
	}
	if v := exec(t, s, "SELECT v FROM "+name+" WHERE id = 1").Rows[0][0]; v != "a" {
		t.Errorf("the failed save left %v", v)
	}
	// the transaction's snapshot still shows a row that someone else deleted since
	if _, err := pin.Exec(context.Background(), "START TRANSACTION WITH CONSISTENT SNAPSHOT", 0); err != nil {
		t.Fatal(err)
	}
	exec(t, s, "INSERT INTO "+name+" VALUES (5, 'e', NULL)")
	pin.Exec(context.Background(), "COMMIT", 0)
	pin.Exec(context.Background(), "SET innodb_snapshot_isolation = OFF", 0) // MariaDB answers such an UPDATE with an error of its own; MySQL has no such setting
	pin.Exec(context.Background(), "START TRANSACTION WITH CONSISTENT SNAPSHOT", 0)
	exec(t, s, "DELETE FROM "+name+" WHERE id = 5")
	if err := save(pin, upd(5, "x")); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("row deleted behind the snapshot: %v", err)
	}
	pin.Exec(context.Background(), "ROLLBACK", 0)
	if err := save(s, del(2), del(3)); err != nil {
		t.Errorf("the cascade was faster: %v", err)
	}
}

// #69: MySQL reads the text '6' for a BIT column as the character code 54.
func TestIntegrationBitValues(t *testing.T) {
	s := open(t)
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, b8 bit(8), b1 bit(1), v varchar(9))")
	if err := save(s, db.Change{Kind: db.Insert, ObjRef: ref(name), Set: []db.KeyVal{{Col: "id", Val: "1"}, {Col: "b8", Val: "6"}, {Col: "b1", Val: "1"}, {Col: "v", Val: "6"}}}); err != nil {
		t.Fatal(err)
	}
	if r := exec(t, s, "SELECT b8, b1, v FROM "+name).Rows[0]; r[0] != uint64(6) || r[1] != uint64(1) || r[2] != "6" {
		t.Errorf("stored %v", r)
	}
	if err := save(s, db.Change{Kind: db.Update, ObjRef: ref(name), Key: []db.KeyVal{{Col: "b8", Val: uint64(6)}}, Set: []db.KeyVal{{Col: "b1", Val: "false"}, {Col: "b8", Val: "b'101'"}}}); err != nil {
		t.Fatal(err)
	}
	if r := exec(t, s, "SELECT b8, b1 FROM "+name).Rows[0]; r[0] != uint64(5) || r[1] != uint64(0) {
		t.Errorf("stored %v", r)
	}
	if err := save(s, db.Change{Kind: db.Update, ObjRef: ref(name), Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "b8", Val: "abc"}}}); err == nil {
		t.Error("abc is no BIT value")
	}
}

// #70: what a statement leaves on its connection must not reach the next one, which can be a grid save.
func TestIntegrationSessionStateDoesNotLeak(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	parent, child := tempTable(t, s), tempTable(t, s)
	exec(t, s, "CREATE TABLE "+parent+" (id int PRIMARY KEY)")
	exec(t, s, "CREATE TABLE "+child+" (id int PRIMARY KEY, p int, FOREIGN KEY (p) REFERENCES "+parent+"(id))")
	t.Cleanup(func() { s.db().Exec("DROP TABLE " + child) }) // before its parent
	fk := func() any { return exec(t, s, "SELECT @@foreign_key_checks").Rows[0][0] }
	orphan := db.Change{Kind: db.Insert, ObjRef: ref(child), Set: []db.KeyVal{{Col: "id", Val: "1"}, {Col: "p", Val: "99"}}}

	exec(t, s, "SET foreign_key_checks=0")
	if err := save(s, orphan); err == nil {
		t.Error("a save after SET foreign_key_checks=0 wrote a row without its parent")
	}
	for _, q := range []string{"SET autocommit=0", "BEGIN", "LOCK TABLES " + parent + " READ"} {
		exec(t, s, q)
		if _, err := s.Exec(ctx, "INSERT INTO "+parent+" VALUES (1)", 0); err != nil {
			t.Errorf("after %s: %v", q, err)
		}
		other := open(t)
		if n := exec(t, other, "SELECT count(*) FROM "+parent).Rows[0][0]; n != int64(1) {
			t.Errorf("after %s another session sees %v rows, want 1", q, n)
		}
		exec(t, s, "DELETE FROM "+parent)
	}

	// a dump that stops half way: its last lines would have put the settings back
	for _, dump := range [][]string{
		{"SET foreign_key_checks=0", "INSERT INTO " + parent + " VALUES (2)", "INSERT INTO nowhere VALUES (1)"},
		{"SET foreign_key_checks=0", "CREATE TABLE IF NOT EXISTS " + parent + " (id int)", "INSERT INTO nowhere VALUES (1)"},
	} {
		var st []db.Statement
		for _, q := range dump {
			st = append(st, db.Statement{Text: q})
		}
		if err := s.Apply(ctx, st); err == nil {
			t.Fatal("the dump has an error")
		}
		if v := fk(); v != int64(1) {
			t.Errorf("after a failed %q: foreign_key_checks = %v", dump[1], v)
		}
	}
	// the settings of a batch count for all of it
	if err := s.Apply(ctx, []db.Statement{{Text: "SET foreign_key_checks=0"}, {Text: "CREATE TABLE IF NOT EXISTS " + parent + " (id int)"},
		{Text: "INSERT INTO " + child + " VALUES (7, 99)"}, {Text: "SET foreign_key_checks=1"}}); err != nil {
		t.Errorf("a dump with its own settings: %v", err)
	}

	// a pinned connection keeps everything, transaction included
	pin, err := s.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for _, q := range []string{"SET @a = 5", "START TRANSACTION", "INSERT INTO " + parent + " VALUES (3)", "SET @b = 1"} {
		if _, err := pin.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := pin.Exec(ctx, "SELECT @a, (SELECT count(*) FROM "+parent+" WHERE id = 3)", 0); err != nil || r.Rows[0][0] != int64(5) || r.Rows[0][1] != int64(1) {
		t.Errorf("pinned: %+v %v", r, err)
	}
	if n := exec(t, s, "SELECT count(*) FROM "+parent+" WHERE id = 3").Rows[0][0]; n != int64(0) {
		t.Error("the pinned transaction was committed")
	}
}

// #70: reading a table's structure must not change how later results are encoded.
func TestIntegrationColumnsLeaveNoSetting(t *testing.T) {
	s := open(t)
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, b binary(2) NOT NULL DEFAULT 'ab')")
	want := exec(t, s, "SELECT @@character_set_results").Rows[0][0]
	if _, err := s.Columns(context.Background(), ref(name)); err != nil {
		t.Fatal(err)
	}
	for range 4 { // held together, so that every connection of the pool is looked at
		c, err := s.db().Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var got any
		if err := c.QueryRowContext(context.Background(), "SELECT @@character_set_results").Scan(&got); err != nil || fmt.Sprintf("%s", got) != fmt.Sprint(want) {
			t.Errorf("character_set_results = %s, want %v (%v)", got, want, err)
		}
	}
}

// #71: every row is on exactly one page, whatever the sorted column repeats.
func TestIntegrationSortedPagesShowEveryRowOnce(t *testing.T) {
	s := open(t)
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, kind int, pad char(100))")
	exec(t, s, "INSERT INTO "+name+" SELECT x.n * 100 + y.n, (x.n * 7 + y.n) % 3, 'x' FROM "+digits(50)+" x, "+digits(100)+" y")
	seen := map[any]int{}
	for off := 0; off < 5000; off += 300 {
		r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref(name), Sort: []db.Sort{{Column: "kind"}}, Limit: 300, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range r.Rows {
			seen[row[0]]++
		}
	}
	twice := 0
	for _, n := range seen {
		if n > 1 {
			twice++
		}
	}
	if len(seen) != 5000 || twice > 0 {
		t.Errorf("%d rows shown, %d of them more than once, want 5000 and 0", len(seen), twice)
	}
}

// #77: a date without a day or month is shown as it is stored, not as another date.
// A USE is a USE with a comment beside it: the session follows, and no pooled connection stays behind on the other database.
func TestIntegrationUseWithComments(t *testing.T) {
	root, ctx := open(t), context.Background()
	home, other := root.CurrentDatabase(), "manydb_use_test"
	if _, err := root.Exec(ctx, "CREATE DATABASE "+other, 0); err != nil {
		t.Skipf("the test user cannot create a database: %v", err)
	}
	t.Cleanup(func() { root.Exec(ctx, "DROP DATABASE "+other, 0) })
	agree := func(s db.Session, what, want string) {
		t.Helper()
		for range 4 {
			r, err := s.Exec(ctx, "SELECT DATABASE()", 0)
			if err != nil || r.Rows[0][0] != want || s.CurrentDatabase() != want {
				t.Fatalf("%q: the session says %s, the server %v (%v), want %s", what, s.CurrentDatabase(), r, err, want)
			}
		}
	}
	for _, q := range []string{"/*!50000 USE %s */ -- the copy", "-- go\nUSE %s", "USE %s -- the copy", "/* x */ USE %s", "USE %s /* x */;", "# a note\nUSE %s;", "USE /* c */ %s", "/*!50000 USE %s */"} {
		s := open(t)
		r, err := s.Exec(ctx, fmt.Sprintf(q, other), 0)
		if err != nil || r.Message != "Database changed" {
			t.Fatalf("%q: %v %v", q, r, err)
		}
		agree(s, q, other)
		pin, err := s.Pin(ctx) // a tab's own connection moves alone
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pin.Exec(ctx, fmt.Sprintf(q, home), 0); err != nil {
			t.Fatal(err)
		}
		agree(pin, q, home)
		agree(s, q, other)
		pin.Close()
	}
	s := open(t)
	for _, q := range []string{"/*!50000 USE %s */ -- the copy", "-- go\nUSE no_such_database", "/*!50000 USE no_such_database */", "/*!999999 USE " + other + " */", "/*!50000 SET @a = 1 */", "SELECT /*!40001 SQL_NO_CACHE */ 1"} {
		s.Exec(ctx, q, 0)
		agree(s, q, home)
	}
}

func TestIntegrationPartialDates(t *testing.T) {
	s := open(t, "SET SESSION sql_mode = 'ALLOW_INVALID_DATES'")
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, d date, dt datetime(3), ts timestamp(6) NULL, dt0 datetime)")
	exec(t, s, "INSERT INTO "+name+" VALUES (1, '2024-05-00', '2024-00-00 01:02:03', '2024-05-06 07:08:09.123456', '0000-00-00'), (2, '2024-05-06', '2024-05-06 07:08:09.120', NULL, '2024-05-06'), (3, '2024-02-31', NULL, NULL, NULL)")
	day := time.Date(2024, 5, 6, 0, 0, 0, 0, time.UTC)
	at := func(ns int) time.Time { return time.Date(2024, 5, 6, 7, 8, 9, ns, time.UTC) }
	want := [][]any{{int64(1), "2024-05-00", "2024-00-00 01:02:03.000", at(123456000), "0000-00-00 00:00:00"}, {int64(2), db.Day(day), at(120e6), nil, day}, {int64(3), "2024-02-31", nil, nil, nil}}
	rows, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref(name)})
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range [][][]any{rows.Rows, exec(t, s, "SELECT * FROM "+name+" ORDER BY id").Rows} {
		if fmt.Sprint(r) != fmt.Sprint(want) {
			t.Errorf("read %d:\n got %v\nwant %v", i, r, want)
		}
	}
	for _, r := range rows.Rows { // each value finds its row again as a key
		if err := save(s, db.Change{Kind: db.Update, ObjRef: ref(name), Key: []db.KeyVal{{Col: "id", Val: r[0]}, {Col: "d", Val: r[1]}}, Set: []db.KeyVal{{Col: "dt0", Val: "2020-01-01"}}}); err != nil {
			t.Errorf("key %v: %v", r[1], err)
		}
	}
}

// #96: MODIFY keeps the SRID of a spatial column.
func TestIntegrationModifyKeepsSRID(t *testing.T) {
	s := open(t)
	if s.maria {
		t.Skip("MariaDB has REF_SYSTEM_ID instead, which it does not list")
	}
	name := tempTable(t, s)
	ctx := context.Background()
	exec(t, s, "CREATE TABLE "+name+" (id int PRIMARY KEY, p point NOT NULL SRID 4326 COMMENT 'it''s', g geometry SRID 0, plain point, gen point GENERATED ALWAYS AS (p) STORED SRID 4326)")
	load := func() []db.Column {
		cols, err := s.Columns(ctx, ref(name))
		if err != nil {
			t.Fatal(err)
		}
		return cols
	}
	old := load()
	if !strings.Contains(old[1].Extra, "SRID 4326") || old[2].Extra != "SRID 0" || old[3].Extra != "" || !strings.Contains(old[4].Extra, "SRID 4326") {
		t.Errorf("%+v", old)
	}
	nw := append([]db.Column(nil), old...)
	nw[1].Nullable, nw[2].Name, nw[4].Name = true, "g2", "gen2"
	st, err := s.PlanTable(&db.TableDef{Name: name, Columns: old, PrimaryKey: []string{"id"}}, &db.TableDef{Name: name, Columns: nw, PrimaryKey: []string{"id"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if ddl, _ := s.DDL(ctx, ref(name)); strings.Count(ddl, "SRID 4326") != 2 || strings.Count(ddl, "SRID 0") != 1 {
		t.Errorf("%s", ddl)
	}
	if got := load(); !got[1].Nullable || got[2].Name != "g2" {
		t.Errorf("%+v", got)
	}
}

// A change to one property of a table must leave the others as they are.
func TestIntegrationStructureKeepsTheRest(t *testing.T) {
	s := open(t)
	if s.maria {
		t.Skip("the DDL below is MySQL's")
	}
	ctx := context.Background()
	at := func(d *db.TableDef, name string) *db.Index {
		return &d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == name })]
	}
	for what, tc := range map[string]struct {
		edit func(d *db.TableDef)
		want string
	}{
		"rename an index":     {func(d *db.TableDef) { at(d, "k_inv").Name = "k_new" }, "KEY `k_new` (`A, b`) COMMENT 'why; so' /*!80000 INVISIBLE */"},
		"make it unique":      {func(d *db.TableDef) { at(d, "k_inv").Unique = true }, "UNIQUE KEY `k_inv` (`A, b`) COMMENT 'why; so' /*!80000 INVISIBLE */"},
		"a full-text parser":  {func(d *db.TableDef) { at(d, "k_ft").Columns = []string{"txt", "txt2"} }, "FULLTEXT KEY `k_ft` (`txt`,`txt2`) /*!50100 WITH PARSER `ngram` */"},
		"a binary default":    {func(d *db.TableDef) { d.Columns[2].Nullable = false }, "`bin` varbinary(8) NOT NULL DEFAULT 0xFF00"},
		"swap two names":      {func(d *db.TableDef) { d.Columns[3].Name, d.Columns[4].Name = "txt2", "txt" }, "KEY `k_two` (`txt2`(5),`txt`(6))"},
		"rename a key column": {func(d *db.TableDef) { d.Columns[1].Name = "plain" }, "KEY `k_inv` (`plain`)"},
	} {
		name := tempTable(t, s)
		exec(t, s, "CREATE TABLE "+q(name)+" (id int PRIMARY KEY, `A, b` int, bin varbinary(8) DEFAULT 0xFF00, txt text, txt2 text, KEY k_inv (`A, b`) COMMENT 'why; so' INVISIBLE, FULLTEXT KEY k_ft (txt) WITH PARSER ngram, KEY k_two (txt(5), txt2(6)))")
		ref := db.ObjRef{Name: name, Kind: db.KindTable}
		old := &db.TableDef{Name: name, PrimaryKey: []string{"id"}}
		var err error
		if old.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if old.Indexes, err = s.Indexes(ctx, ref); err != nil {
			t.Fatal(err)
		}
		nw := *old
		nw.Columns, nw.Indexes = slices.Clone(old.Columns), slices.Clone(old.Indexes)
		if st, err := s.PlanTable(old, &nw); err != nil || len(st) > 0 {
			t.Fatalf("no change plans %v (%v)", st, err)
		}
		tc.edit(&nw)
		st, err := s.PlanTable(old, &nw)
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v\n%v", what, err, st)
			continue
		}
		if ddl, err := s.DDL(ctx, ref); err != nil || !strings.Contains(ddl, tc.want) {
			t.Errorf("%s: want %s in\n%s (%v)", what, tc.want, ddl, err)
		}
	}
}
