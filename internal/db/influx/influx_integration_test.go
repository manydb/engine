package influx

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func realServer(t *testing.T, env, url string) db.Session {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	if u := os.Getenv(env); u != "" {
		url = u
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// checkServer writes a few points and reads them back; both query languages answer the same rows. table is a new
// name each time, as InfluxDB 3 cannot drop a table with a statement.
func checkServer(t *testing.T, s db.Session, table, when, hour string) {
	exec := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	exec("INSERT " + table + `,city=New\ York n=9223372036854775807i,temp=0.1,note="it's; \"x\"" 1700000000123456789`)
	exec("INSERT " + table + ",city=Oslo n=-9223372036854775808i 1700000001000000000")
	exec(fmt.Sprintf("INSERT %s,city=Oslo ok=true %d", table, time.Now().UnixNano()))

	ref := db.ObjRef{Name: table, Kind: db.KindTable}
	objs, err := s.Objects(ctx, "")
	found := false
	for _, o := range objs {
		found = found || o.ObjRef == ref
	}
	if err != nil || !found {
		t.Errorf("%v %v", objs, err)
	}
	cols, err := s.Columns(ctx, ref)
	at := map[string]int{}
	for i, c := range cols {
		at[c.Name] = i
	}
	if err != nil || len(cols) != 6 {
		t.Fatalf("%+v %v", cols, err)
	}
	read := func(q db.RowQuery) [][]any {
		t.Helper()
		if q.ObjRef = ref; q.Limit == 0 {
			q.Limit = 10
		}
		r, err := s.Rows(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows
	}
	rows := read(db.RowQuery{Key: []string{"time"}})
	if len(rows) != 3 {
		t.Fatalf("old points are missing: %v", rows)
	}
	last := rows[2] // newest first
	for name, want := range map[string]any{"time": when, "city": "New York", "n": int64(math.MaxInt64), "temp": 0.1, "note": `it's; "x"`, "ok": nil} {
		if !reflect.DeepEqual(last[at[name]], want) {
			t.Errorf("%s: %#v, want %#v", name, last[at[name]], want)
		}
	}
	if rows = read(db.RowQuery{Limit: 1, Key: []string{"time"}}); len(rows) != 1 || rows[0][at["ok"]] != true {
		t.Errorf("%v", rows)
	}
	flt := func(col, op, v string) db.RowQuery {
		return db.RowQuery{Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: v, Enabled: true}}}}
	}
	for _, c := range []struct {
		q db.RowQuery
		n int
	}{{flt("city", "=", "New York"), 1}, {flt("n", ">", "5"), 1}, {flt("note", "Contains", `s; "`), 1}, {flt("time", "<", "2023-11-14T22:13:21Z"), 1}, {flt("time", ">", "now() - "+hour), 1}} {
		if rows := read(c.q); len(rows) != c.n {
			t.Errorf("%+v: %v", c.q.Filters, rows)
		}
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, false); err != nil || n.N != 3 {
		t.Errorf("%v %v", n, err)
	}
	if r, err := s.Exec(ctx, "SELECT * FROM "+table, 2); err != nil || len(r.Rows) != 2 || !r.Truncated {
		t.Errorf("%+v %v", r, err)
	}
	if _, err := s.Exec(ctx, "SELECT FROM WHERE", 0); err == nil || strings.Contains(err.Error(), "{") {
		t.Errorf("%v", err)
	}
	if _, err := s.Exec(ctx, "INSERT bad", 0); err == nil {
		t.Error("a line that does not parse was accepted")
	}
}

// TestRealServer1 runs InfluxQL against the influxdb service of docker-compose.yml.
func TestRealServer1(t *testing.T) {
	s := realServer(t, "MANYDB_TEST_URL_INFLUXDB", "influxdb://manydb:manydb@127.0.0.1:58086/manydb")
	if s.Caps().Dialect != "influxql" || !strings.HasPrefix(s.ServerInfo(), "InfluxDB 1.") {
		t.Fatalf("%s %s", s.Caps().Dialect, s.ServerInfo())
	}
	table := fmt.Sprintf("it_%d", time.Now().UnixNano())
	checkServer(t, s, table, "2023-11-14T22:13:20.123456789Z", "1h")
	if _, err := s.Exec(ctx, "DROP MEASUREMENT "+table, 0); err != nil {
		t.Error(err)
	}
}

// TestRealServer3 runs SQL against the influxdb3 service.
func TestRealServer3(t *testing.T) {
	s := realServer(t, "MANYDB_TEST_URL_INFLUXDB3", "influxdb://127.0.0.1:58181/manydb")
	if s.Caps().Dialect != "influxsql" {
		t.Fatalf("%s %s", s.Caps().Dialect, s.ServerInfo())
	}
	checkServer(t, s, fmt.Sprintf("it_%d", time.Now().UnixNano()), "2023-11-14T22:13:20.123456789", "INTERVAL '1 hour'")
}
