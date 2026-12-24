package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

const cursorRows = 100000

// parts makes a table of cursorRows ids in ten parts, which ClickHouse reads in parallel.
func parts(t *testing.T, s db.Session, engine string) string { return padded(t, s, engine, 300) }

// padded is parts with a pad of that many characters: a short one for a test that sorts the whole table again and again,
// which takes 60 to 115 MB a query with 300, more than a small server that others use too may have left.
func padded(t *testing.T, s db.Session, engine string, pad int) string {
	t.Helper()
	ctx, n := context.Background(), tmpName()
	if _, err := s.Exec(ctx, "CREATE TABLE "+n+" (id UInt32, g UInt8, pad String) ENGINE = "+engine, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0) })
	s.Exec(ctx, "SYSTEM STOP MERGES "+n, 0)
	for i := range 10 {
		if _, err := s.Exec(ctx, fmt.Sprintf("INSERT INTO %s SELECT number + %d, number %% 7, repeat('x', %d) FROM numbers(%d)", n, i*cursorRows/10, pad, cursorRows/10), 0); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// inRoom runs f again for a while when the server, which others use too, has no memory left.
func inRoom(f func() error) error {
	err := f()
	for i := 0; i < 10 && noRoom(err); i++ {
		time.Sleep(time.Second)
		err = f()
	}
	return err
}

func openResult(t *testing.T, s db.Session, stmt string, limit int) (*db.Result, db.Cursor) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	res, cur, err := db.ExecCursor(ctx, s, stmt, limit)
	cancel() // the request is over; the cursor must outlive it
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	if cur == nil || !res.Truncated || len(res.Rows) != limit {
		t.Fatalf("%s: cursor %v, %d rows, truncated %v", stmt, cur, len(res.Rows), res.Truncated)
	}
	t.Cleanup(func() { cur.Close() })
	return res, cur
}

// rest reads cur to its end and returns how many rows and how many different first columns it and first hold.
func rest(t *testing.T, first *db.Result, cur db.Cursor, limit int) (rows, different int) {
	t.Helper()
	seen := map[any]bool{}
	for res := first; ; {
		for _, r := range res.Rows {
			seen[r[0]] = true
		}
		if rows += len(res.Rows); !res.Truncated {
			return rows, len(seen)
		}
		var err error
		if res, err = cur.Next(context.Background(), limit); err != nil {
			t.Fatalf("after %d rows: %v", rows, err)
		}
	}
}

func gone(t *testing.T, cur db.Cursor, why string) {
	t.Helper()
	var g *db.CursorGone
	if _, err := cur.Next(context.Background(), 100); !errors.As(err, &g) || !strings.Contains(g.Why, why) {
		t.Fatalf("want %q, got %v", why, err)
	}
}

// Load more reads on in the open result: every row once, whatever other clients write and whatever clause ends the
// statement, also for an account that may not change settings.
func TestCursorHoldsEveryRowOnce(t *testing.T) {
	s := open(t)
	n := parts(t, s, "MergeTree ORDER BY id")
	for who, x := range map[string]db.Session{"": s, "readonly = 1": readonlyUser(t, s)} {
		for _, stmt := range []string{"SELECT id FROM " + n, "SELECT id, pad FROM " + n + " FORMAT TSV", "SELECT id FROM " + n + " ORDER BY g", "WITH 1 AS one SELECT id, one FROM " + n + ";"} {
			for _, limit := range []int{777, 5000} {
				first, cur := openResult(t, x, stmt, limit)
				if rows, different := rest(t, first, cur, limit); rows != cursorRows || different != cursorRows {
					t.Errorf("%s %s by %d: %d rows, %d different", who, stmt, limit, rows, different)
				}
				gone(t, cur, "every row was read")
			}
		}
	}
	first, cur := openResult(t, s, "SELECT id FROM "+n+" SETTINGS max_block_size = 100", 1000)
	other := open(t).(*session)
	other.server = "another program"
	for _, q := range []string{"SYSTEM START MERGES " + n, "INSERT INTO " + n + " SELECT id + 1000000, g, pad FROM " + n, "ALTER TABLE " + n + " DELETE WHERE id % 2 = 0 SETTINGS mutations_sync = 1"} {
		if _, err := other.Exec(context.Background(), q, 0); err != nil {
			t.Fatal(err)
		}
	}
	if rows, different := rest(t, first, cur, 5000); rows != cursorRows || different != cursorRows {
		t.Errorf("while others write: %d rows, %d different", rows, different)
	}
}

func TestCursorEnds(t *testing.T) {
	s := open(t)
	n := parts(t, s, "MergeTree ORDER BY id")
	sel := "SELECT id, pad FROM " + n
	running := func(want int) {
		t.Helper()
		var got any
		for range 300 { // the server notices a client that left when it writes to it
			rows, err := s.(*session).rows(context.Background(), "SELECT count() FROM system.processes WHERE startsWith(query, 'SELECT id, pad FROM "+n+"')")
			if err != nil {
				t.Fatal(err)
			}
			if got = rows[0][0]; got == uint64(want) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%v open queries on the server, want %d", got, want)
	}

	_, cur := openResult(t, s, sel, 100)
	running(1)
	cur.Close()
	gone(t, cur, "it was closed")
	running(0)

	_, cur = openResult(t, s, sel, 100) // a page that is cancelled ends the result and says so
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cur.Next(ctx, cursorRows); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	running(0)

	_, cur = openResult(t, s, sel, 100) // a change goes first: DROP TABLE ... SYNC would wait for the open result
	if _, err := s.Exec(context.Background(), "CREATE TABLE "+n+"_2 AS "+n, 0); err != nil {
		t.Fatal(err)
	}
	gone(t, cur, "a change was sent")
	_, cur = openResult(t, s, "SELECT * FROM "+n, 100)
	start := time.Now()
	if err := s.Apply(context.Background(), []db.Statement{{Text: "DROP TABLE " + n + "_2 SYNC"}}); err != nil || time.Since(start) > db.CursorIdle/2 { // the wait would last until the result goes for not being used
		t.Fatal(err, time.Since(start))
	}
	gone(t, cur, "a change was sent")

	// A result without an end: one whose last rows are computed and not sent yet, the server can end without an error
	// (#616). Not SYNC: the server ends the query only once somebody reads the block it is sending, which comes next.
	big := "SELECT number, '" + n + "' FROM system.numbers"
	_, cur = openResult(t, s, big, 100)
	if _, err := s.(*session).rows(context.Background(), "KILL QUERY WHERE startsWith(query, 'SELECT number, ''"+n+"') ASYNC"); err != nil {
		t.Fatal(err)
	}
	for { // what had arrived may still be read; then it breaks off, and never ends as if it were whole
		res, err := cur.Next(context.Background(), 5000)
		if err != nil {
			if !strings.Contains(err.Error(), "cancelled") && !strings.Contains(err.Error(), "EOF") {
				t.Error(err)
			}
			break
		}
		if !res.Truncated {
			t.Fatal("a killed query ended like a whole result")
		}
	}

	var all []db.Cursor
	for range db.MaxCursors + 1 {
		_, c := openResult(t, s, sel, 100)
		all = append(all, c)
	}
	gone(t, all[0], "more than")
	if _, err := all[1].Next(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if err := s.UseDatabase(context.Background(), "default"); err != nil {
		t.Fatal(err)
	}
	gone(t, all[1], "the connection was closed")
	if err := s.UseDatabase(context.Background(), "manydb"); err != nil {
		t.Fatal(err)
	}

	old := db.CursorIdle
	db.CursorIdle = 200 * time.Millisecond
	defer func() { db.CursorIdle = old }()
	_, cur = openResult(t, s, sel, 100)
	time.Sleep(500 * time.Millisecond)
	gone(t, cur, "not used")
	running(0)
}

// An error in the middle of a result, and a limit of the account that the open result runs into, never look like its end.
func TestCursorBreaksOffWithTheError(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for stmt, want := range map[string]string{
		"SELECT number, throwIf(number = 900000, 'boom') FROM numbers(1000000) SETTINGS max_block_size = 1000, max_threads = 1":                                   "boom",
		"SELECT number, repeat('x', 100) FROM numbers(100000000) SETTINGS max_execution_time = 1":                                                                 "code: 159",
		"SELECT number, groupArray(number) OVER (ORDER BY number ROWS 5 PRECEDING) FROM numbers(100000) SETTINGS max_result_rows = 70000, max_block_size = 10000": "code: 396",
	} {
		res, cur, err := db.ExecCursor(ctx, s, stmt, 1000)
		if err == nil && cur == nil {
			t.Fatalf("%s: no cursor", stmt)
		}
		if want == "code: 159" {
			time.Sleep(1500 * time.Millisecond)
		}
		for err == nil && res.Truncated {
			res, err = cur.Next(ctx, 20000)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", stmt, err)
		}
	}
}

// Open results are running queries of the account: they make room for the next statement where it allows few of them.
func TestCursorMakesRoom(t *testing.T) {
	s := open(t)
	n := parts(t, s, "MergeTree ORDER BY id")
	u := tmpName()
	for _, q := range []string{"CREATE USER " + u + " IDENTIFIED BY 'x' SETTINGS max_concurrent_queries_for_user = 1", "GRANT SELECT ON *.* TO " + u} {
		if _, err := s.Exec(context.Background(), q, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { s.Exec(context.Background(), "DROP USER "+u, 0) })
	x := openAs(t, s, u, nil)
	_, cur := openResult(t, x, "SELECT id, pad FROM "+n, 100)
	if _, err := x.Exec(context.Background(), "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
	gone(t, cur, "no room")
}

// The network goes away while a result is open.
func TestCursorAfterALostConnection(t *testing.T) {
	s := open(t)
	n := parts(t, s, "MergeTree ORDER BY id")
	var mu sync.Mutex
	var conns []net.Conn
	x := openAs(t, s, "", func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		return c, err
	})
	_, cur := openResult(t, x, "SELECT id, pad FROM "+n, 100)
	mu.Lock()
	for _, c := range conns {
		c.Close()
	}
	mu.Unlock()
	for rows := 100; ; {
		res, err := cur.Next(context.Background(), 5000)
		if err != nil {
			break
		}
		if rows += len(res.Rows); !res.Truncated {
			t.Fatalf("ended after %d rows as if it were whole", rows)
		}
	}
	if _, err := x.Exec(context.Background(), "SELECT 1", 0); err != nil {
		t.Fatal(err)
	}
}

// The client's read timeout is for silence, not for the time a result is open.
func TestCursorOutlivesTheReadTimeout(t *testing.T) {
	s := open(t).(*session)
	n := parts(t, s, "MergeTree ORDER BY id")
	s.opts.ReadTimeout = time.Second
	if err := s.UseDatabase(context.Background(), "manydb"); err != nil {
		t.Fatal(err)
	}
	first, cur := openResult(t, s, "SELECT id, pad FROM "+n, 100)
	time.Sleep(1500 * time.Millisecond)
	if rows, different := rest(t, first, cur, 5000); rows != cursorRows || different != cursorRows {
		t.Errorf("%d rows, %d different", rows, different)
	}
}

func openAs(t *testing.T, s db.Session, user string, dial db.DialFunc) db.Session {
	t.Helper()
	o := s.(*session).opts
	host, port, _ := net.SplitHostPort(o.Addr[0])
	c := config.Connection{Driver: config.ClickHouse, Host: host, User: user, Password: "x", Database: s.CurrentDatabase()}
	fmt.Sscan(port, &c.Port)
	if user == "" {
		c.User, c.Password = o.Auth.Username, o.Auth.Password
	}
	x, err := driver{}.Open(context.Background(), c, dial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}

// Both UIs connect and read under a deadline.
func TestReadonlyAccountUnderADeadline(t *testing.T) {
	s := open(t)
	u := tmpName()
	for _, q := range []string{"CREATE USER " + u + " IDENTIFIED BY 'x' SETTINGS readonly = 1", "GRANT SELECT ON *.* TO " + u} {
		if _, err := s.Exec(context.Background(), q, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { s.Exec(context.Background(), "DROP USER "+u, 0) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o := s.(*session).opts
	host, port, _ := net.SplitHostPort(o.Addr[0])
	c := config.Connection{Driver: config.ClickHouse, Host: host, User: u, Password: "x", Database: "manydb"}
	fmt.Sscan(port, &c.Port)
	x, err := driver{}.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	if _, err := x.Exec(ctx, "SELECT 1", 10); err != nil {
		t.Error(err)
	}
	short, stop := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer stop()
	start := time.Now()
	if _, err := s.Exec(short, "SELECT count() FROM numbers(1000000000000) WHERE NOT ignore(sipHash64(number))", 10); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}
