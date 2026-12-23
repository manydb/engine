package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/config"
	"manydb/internal/db"
)

// openCounting opens a session whose connections are counted, with a 200,000-row table of its own, and returns a
// function that reports the backend the next statement runs on.
func openCounting(t *testing.T) (s db.Session, table string, dials *atomic.Int64, pid func() any) {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	url := os.Getenv("MANYDB_TEST_URL_POSTGRES")
	if url == "" {
		url = "postgresql://manydb:manydb@127.0.0.1:55432/manydb"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	if c.SSLMode == "" || c.SSLMode == "prefer" { // pgx then asks for TLS first and dials again when the server has none: here a dial has to be a connection
		c.SSLMode = "disable"
	}
	dials = new(atomic.Int64)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	d, err := db.Lookup("postgres")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if s, err = d.Open(ctx, c, dial); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	table = tempName()
	for _, q := range []string{"CREATE TABLE " + table + " (id int PRIMARY KEY, v text)", "INSERT INTO " + table + " SELECT g, repeat('x', 200) FROM generate_series(1, 200000) g"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE "+table, 0) })
	return s, table, dials, func() any {
		t.Helper()
		res, err := s.Exec(ctx, "SELECT pg_backend_pid()", 0)
		if err != nil {
			t.Fatalf("the statement after a cut result: %v", err)
		}
		return res.Rows[0][0]
	}
}

// A result cut at the row limit is stopped from a second connection of the pool and its own connection is used
// again: before, each one took 100 ms and its connection was closed, so the next statement had to log in again (two
// new connections per cut result). The statement after a cut result must never be the one that is stopped.
func TestIntegrationCutResultKeepsItsConnection(t *testing.T) {
	s, table, dials, pid := openCounting(t)
	ctx := context.Background()
	first, before := pid(), dials.Load()
	const cuts = 40
	for i := 0; i < cuts; i++ {
		limit := 1 + i*7
		res, err := s.Exec(ctx, "SELECT * FROM "+table, limit)
		if err != nil || !res.Truncated || len(res.Rows) != limit || len(res.Columns) != 2 || res.Columns[0].Type != "int4" {
			t.Fatalf("cut at %d: %v, %d rows, columns %v", limit, err, len(res.Rows), res.Columns)
		}
		if p := pid(); p != first {
			t.Fatalf("after cut result %d the next statement ran on backend %v, not on %v: the connection was not used again", i, p, first)
		}
		if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: table}}, false); err != nil || n.N != 200000 {
			t.Fatalf("a count after cut result %d: %v %v", i, n, err)
		}
	}
	if got := dials.Load() - before; got != 1 {
		t.Errorf("%d cut results opened %d connections, want 1 (the one they are stopped from)", cuts, got)
	}
	// a result that ends by itself at the limit is not cut, and one row more is: both leave a working session
	for _, n := range []int{50, 51} {
		res, err := s.Exec(ctx, fmt.Sprintf("SELECT * FROM %s ORDER BY id LIMIT %d", table, n), 50)
		if err != nil || len(res.Rows) != 50 || res.Truncated != (n > 50) {
			t.Fatalf("LIMIT %d read with a limit of 50: %v, %d rows, truncated %v", n, err, len(res.Rows), res.Truncated)
		}
		pid()
	}
}

// An open result (the rest of a cut SELECT, kept for Load more) is closed the same way, and its connection goes back
// to the pool. A result read to its end is not stopped at all.
func TestIntegrationClosedCursorKeepsItsConnection(t *testing.T) {
	s, table, dials, pid := openCounting(t)
	ctx := context.Background()
	first, before := pid(), dials.Load()
	const cuts = 20
	for i := 0; i < cuts; i++ {
		res, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM "+table+" ORDER BY id", 50)
		if err != nil || cur == nil || !res.Truncated || len(res.Rows) != 50 {
			t.Fatalf("cut result %d: %v, cursor %v, %d rows", i, err, cur != nil, len(res.Rows))
		}
		if i%2 == 1 { // a page of Load more first
			if next, err := cur.Next(ctx, 70); err != nil || len(next.Rows) != 70 || !next.Truncated || next.Rows[0][0] != int64(51) {
				t.Fatalf("the next page of cut result %d: %v, %d rows", i, err, len(next.Rows))
			}
		}
		cur.Close()
		if p := pid(); p != first {
			t.Fatalf("after closing open result %d the next statement ran on backend %v, not on %v: the connection was not used again", i, p, first)
		}
	}
	if got := dials.Load() - before; got != 1 {
		t.Errorf("closing %d open results opened %d connections, want 1 (the one they are stopped from)", cuts, got)
	}
	// read to the end: nothing to stop
	before = dials.Load()
	res, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM "+table+" WHERE id <= 120 ORDER BY id", 50)
	if err != nil || cur == nil || len(res.Rows) != 50 {
		t.Fatalf("a small result: %v, %d rows", err, len(res.Rows))
	}
	if rest, err := cur.Next(ctx, 500); err != nil || len(rest.Rows) != 70 || rest.Truncated {
		t.Fatalf("its rest: %v, %d rows", err, len(rest.Rows))
	}
	cur.Close()
	if p := pid(); p != first || dials.Load() != before {
		t.Errorf("a result read to its end: backend %v (was %v), %d new connections", p, first, dials.Load()-before)
	}
	// a page that is given up while the server still works on it (each row fills the server's send buffer, so rows
	// arrive as they are made, one every 20 ms)
	res, cur, err = db.ExecCursor(ctx, s, "SELECT id, repeat('x', 9000), pg_sleep(0.02) FROM "+table+" ORDER BY id", 2)
	if err != nil || cur == nil || len(res.Rows) != 2 {
		t.Fatalf("a slow result: %v, %d rows", err, len(res.Rows))
	}
	short, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	if _, err := cur.Next(short, 1000); err == nil {
		t.Fatal("a page stopped after 150 ms came back whole")
	}
	cur.Close()
	if p := pid(); p != first {
		t.Errorf("after a page was given up the next statement ran on backend %v, not on %v", p, first)
	}
}

// A write closes every open result of its server at once. They are stopped one after the other from one connection,
// not each from a new one.
func TestIntegrationResultsClosedTogetherShareOneConnection(t *testing.T) {
	s, table, dials, _ := openCounting(t)
	ctx := context.Background()
	var open []db.Cursor
	for i := 0; i < db.MaxCursors; i++ {
		res, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM "+table+" ORDER BY id", 50)
		if err != nil || cur == nil || !res.Truncated {
			t.Fatalf("open result %d: %v, cursor %v", i, err, cur != nil)
		}
		open = append(open, cur)
	}
	before := dials.Load()
	if _, err := s.Exec(ctx, "UPDATE "+table+" SET v = 'y' WHERE id = 1", 0); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load() - before; got != 1 {
		t.Errorf("closing %d open results for a write opened %d connections, want 1 (the one they are stopped from)", len(open), got)
	}
	for i, cur := range open {
		var gone *db.CursorGone
		if _, err := cur.Next(ctx, 10); !errors.As(err, &gone) {
			t.Errorf("open result %d after the write: %v, want it gone", i, err)
		}
	}
	before = dials.Load()
	for i := 0; i < db.MaxCursors+1; i++ { // the connections of the results and the one they were stopped from are all there
		if _, err := s.Exec(ctx, "SELECT 1", 0); err != nil {
			t.Fatal(err)
		}
	}
	if got := dials.Load() - before; got != 0 {
		t.Errorf("%d connections were opened after the results were closed: theirs were not kept", got)
	}
}

// The statement that stops a cut result signals one backend only: the one with that pid that is running that
// statement. Behind a pooler the pid a connection knows is not its backend's, and may be another one's.
func TestIntegrationStopSignalsOnlyTheStatementItIsFor(t *testing.T) {
	c := testServer(t)
	ctx := context.Background()
	s := openVia(t, c, nil, nil).(*session)
	const long = "SELECT pg_backend_pid(), pg_sleep(30)"
	var pid string
	done := make(chan error, 1)
	if err := s.use(ctx, func(busy *conn) error {
		pid = strconv.FormatUint(uint64(busy.PgConn().PID()), 10)
		if busy.on == "" {
			t.Fatal("the connection does not know which server it is on")
		}
		go func() { _, err := busy.Exec(ctx, long); done <- err }()
		on := busy.on
		ask := func(pid, stmt string) (sent, found bool) {
			t.Helper()
			err := s.use(ctx, func(o *conn) error { return o.QueryRow(ctx, stopSQL, pid, stmt, on).Scan(&sent) })
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal(err)
			}
			return sent, err == nil
		}
		for i := 0; ; i++ { // until the statement is running
			if i > 200 {
				t.Fatal("the statement did not start")
			}
			var n int
			s.use(ctx, func(o *conn) error {
				return o.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE pid = $1 AND state = 'active' AND query = $2", pid, long).Scan(&n)
			})
			if n == 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, found := ask(pid, "SELECT pg_backend_pid(), pg_sleep(31)"); found {
			t.Error("a backend that runs another statement was signalled")
		}
		if _, found := ask("2147483647", long); found {
			t.Error("a pid that is no backend was signalled")
		}
		on = "2001-01-01 00:00:00+00 192.0.2.1 5432"
		if _, found := ask(pid, long); found {
			t.Error("the backend with this pid on another server was signalled")
		}
		on = busy.on
		select {
		case err := <-done:
			t.Fatalf("the statement ended: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if sent, found := ask(pid, long); !found || !sent {
			t.Fatalf("the backend that runs the statement: found %v, signalled %v", found, sent)
		}
		var pe *pgconn.PgError
		if err := <-done; !errors.As(err, &pe) || pe.Code != "57014" {
			t.Errorf("the statement ended with %v, want it cancelled", err)
		}
		if _, found := ask(pid, long); found { // over: nothing is signalled, so nothing can reach what the backend runs next
			t.Error("a backend whose statement is over was signalled")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A column's type reads the same however long its result is. A custom type has to be asked for, and the connection
// of a cut result cannot be asked: it is busy with the rest of the result, or given up. Before, such a column read
// "oid:16761" in a cut result and by its name in a whole one.
func TestIntegrationCustomTypeNamesInCutResults(t *testing.T) {
	c := testServer(t)
	ctx := context.Background()
	setup := openVia(t, c, nil, nil)
	table := tempName()
	mood, code := table+"_mood", table+"_code"
	for _, q := range []string{
		"CREATE TYPE " + mood + " AS ENUM ('sad', 'ok', 'happy')",
		"CREATE DOMAIN " + code + " AS text CHECK (VALUE <> '')",
		"CREATE TABLE " + table + " (id int PRIMARY KEY, mood " + mood + ", moods " + mood + "[], code " + code + ", pad text)",
		"INSERT INTO " + table + " SELECT g, 'ok', '{sad,happy}', 'c', repeat('x', 200) FROM generate_series(1, 100000) g",
	} {
		if _, err := setup.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{"DROP TABLE " + table, "DROP DOMAIN " + code, "DROP TYPE " + mood} {
			setup.Exec(context.Background(), q, 0)
		}
	})
	types := func(res *db.Result) string {
		var out []string
		for _, col := range res.Columns {
			out = append(out, col.Type)
		}
		return fmt.Sprint(out)
	}
	sel := "SELECT id, mood, moods, code FROM " + table
	want := fmt.Sprint([]string{"int4", mood, mood + "[]", "text"}) // a domain is reported as the type it is made of
	for _, tc := range []struct {
		name, sql string
		cut       bool
	}{
		{"whole", sel + " WHERE id <= 3", false},
		{"cut while the statement runs", sel, true},
		{"cut when the statement is over", sel + " WHERE id <= 51", true},
	} {
		// a new session each time: a type's name is kept per session once it was asked for
		s := openVia(t, c, nil, nil)
		res, err := s.Exec(ctx, tc.sql, 50)
		if err != nil || res.Truncated != tc.cut {
			t.Fatalf("%s: %v, truncated %v", tc.name, err, res.Truncated)
		}
		if got := types(res); got != want {
			t.Errorf("%s: column types %s, want %s", tc.name, got, want)
		}
		s = openVia(t, c, nil, nil)
		res, cur, err := db.ExecCursor(ctx, s, tc.sql, 50)
		if err != nil || (cur != nil) != tc.cut {
			t.Fatalf("%s, kept open: %v, cursor %v", tc.name, err, cur != nil)
		}
		if got := types(res); got != want {
			t.Errorf("%s, kept open: column types %s, want %s", tc.name, got, want)
		}
		if cur != nil {
			if page, err := cur.Next(ctx, 1); err != nil {
				t.Errorf("%s, the next page: %v", tc.name, err)
			} else if got := types(page); got != want {
				t.Errorf("%s, the next page: column types %s, want %s", tc.name, got, want)
			}
			cur.Close()
		}
	}
}
