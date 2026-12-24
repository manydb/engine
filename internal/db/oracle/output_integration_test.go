package oracle

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// What a statement prints with DBMS_OUTPUT is in its result's message, on a pooled and on a pinned connection.
func TestIntegrationOutput(t *testing.T) {
	pool := open(t, nil)
	pin, err := pool.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if _, err := pool.Exec(ctx, "CREATE OR REPLACE FUNCTION manydb_say(n NUMBER) RETURN NUMBER AS BEGIN DBMS_OUTPUT.PUT_LINE('row ' || n); RETURN n; END;", 0); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, "DROP FUNCTION manydb_say", 0)
	wide := strings.Repeat("漢", 10000) // 30000 bytes
	for name, s := range map[string]db.Session{"pooled": pool, "pinned": pin} {
		for _, c := range []struct {
			stmt  string
			limit int
			want  string
		}{
			{"BEGIN NULL; END;", 0, "Statement executed"},
			{"BEGIN DBMS_OUTPUT.PUT_LINE('hello'); DBMS_OUTPUT.PUT_LINE(NULL); DBMS_OUTPUT.PUT_LINE('  é 漢'); END;", 0, "Statement executed\nhello\n\n  é 漢"},
			{"BEGIN DBMS_OUTPUT.PUT_LINE(NULL); END;", 0, "Statement executed"},
			{"BEGIN NULL; END;", 0, "Statement executed"}, // nothing is shown twice
			{"SELECT manydb_say(level) n FROM dual CONNECT BY level <= 2", 0, "row 1\nrow 2"},
			{"SELECT 1 FROM dual", 0, ""},
			{"UPDATE authors SET bio = bio WHERE id = manydb_say(1)", 0, ""},
			{"BEGIN DBMS_OUTPUT.PUT_LINE(RPAD('x', 32767, 'x')); DBMS_OUTPUT.PUT_LINE('y'); END;", 0, "Statement executed\n" + strings.Repeat("x", 32767) + "\ny"},
			{"BEGIN FOR i IN 1..3 LOOP DBMS_OUTPUT.PUT_LINE(RPAD('漢', 20000, '漢')); END LOOP; END;", 0, "Statement executed\n" + wide + "\n" + wide + "\n" + wide},
		} {
			res, err := s.Exec(ctx, c.stmt, c.limit)
			if err != nil {
				t.Errorf("%s %.60s: %v", name, c.stmt, err)
				continue
			}
			if strings.HasPrefix(c.stmt, "UPDATE") {
				if !strings.HasPrefix(res.Message, "1 row affected\nrow 1") {
					t.Errorf("%s update: %q", name, res.Message)
				}
			} else if res.Message != c.want {
				t.Errorf("%s %.60s: %.200q (%d), want %.200q (%d)", name, c.stmt, res.Message, len(res.Message), c.want, len(c.want))
			}
		}
		// more than one round trip holds: the rest is counted, not lost without a word
		res, err := s.Exec(ctx, "BEGIN FOR i IN 1..100000 LOOP DBMS_OUTPUT.PUT_LINE('line ' || i); END LOOP; END;", 0)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(res.Message, "\n")
		if n := len(lines) - 2; lines[1] != "line 1" || lines[n] != fmt.Sprintf("line %d", n) || lines[n+1] != fmt.Sprintf("(%d more lines of DBMS_OUTPUT are not shown)", 100000-n) {
			t.Errorf("%s: %d lines, the last %q", name, n, lines[len(lines)-2:])
		}
		// a cut result cancels its query: the output is still read, and the connection still works
		if res, err := s.Exec(ctx, "SELECT manydb_say(level) n FROM dual CONNECT BY level <= 5000", 10); err != nil || !res.Truncated || !strings.HasPrefix(res.Message, "row 1\n") {
			t.Errorf("%s cut: %v %+v", name, err, res)
		}
		// a block that fails says what it printed, and leaves nothing for the next statement
		if _, err := s.Exec(ctx, "BEGIN DBMS_OUTPUT.PUT_LINE('step 1'); RAISE_APPLICATION_ERROR(-20001, 'boom'); END;", 0); err == nil || !strings.Contains(err.Error(), "boom") || !strings.HasSuffix(err.Error(), "printed before the error:\nstep 1") {
			t.Errorf("%s: %v", name, err)
		}
		if res, err := s.Exec(ctx, "BEGIN NULL; END;", 0); err != nil || res.Message != "Statement executed" {
			t.Errorf("%s after a failure: %+v %v", name, res, err)
		}
		// nor does a saved edit
		if err := s.Apply(ctx, []db.Statement{{Text: "UPDATE authors SET bio = bio WHERE id = manydb_say(1)"}}); err != nil {
			t.Fatal(err)
		}
		for range 9 { // every connection of the pool
			if res, err := s.Exec(ctx, "BEGIN NULL; END;", 0); err != nil || res.Message != "Statement executed" {
				t.Errorf("%s after a saved edit: %+v %v", name, res, err)
			}
		}
	}
	// reading the output does not commit what a statement left open: the locks of a query, on a pinned connection
	for _, st := range []string{"SELECT * FROM authors WHERE id = 1 FOR UPDATE", "SELECT manydb_say(1) FROM dual"} {
		if _, err := pin.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	locked := "BEGIN FOR r IN (SELECT id FROM authors WHERE id = 1 FOR UPDATE NOWAIT) LOOP NULL; END LOOP; END;"
	if _, err := pool.Exec(ctx, locked, 0); err == nil || !strings.Contains(err.Error(), "ORA-00054") {
		t.Errorf("the lock is gone: %v", err)
	}
	if res, err := pin.Exec(ctx, "UPDATE authors SET bio = bio WHERE id = 1", 0); err != nil || res.Message != "1 row affected\nrow 1" { // it commits, and its message has the line that waited
		t.Errorf("%+v %v", res, err)
	}
	if _, err := pool.Exec(ctx, locked, 0); err != nil {
		t.Error(err)
	}
	// a CALL prints too
	for name, s := range map[string]db.Session{"pooled": pool, "pinned": pin} {
		if _, err := pool.Exec(ctx, "CREATE OR REPLACE PROCEDURE bump_books AS BEGIN UPDATE books SET price = price + 1; DBMS_OUTPUT.PUT_LINE('bumped'); END;", 0); err != nil {
			t.Fatal(err)
		}
		if res, err := s.Exec(ctx, "CALL bump_books()", 0); err != nil || res.Message != "Statement executed\nbumped" {
			t.Errorf("%s CALL: %+v %v", name, res, err)
		}
		if _, err := pool.Exec(ctx, "BEGIN FOR r IN (SELECT id FROM books FOR UPDATE NOWAIT) LOOP NULL; END LOOP; END;", 0); err != nil {
			t.Errorf("%s CALL left its rows locked: %v", name, err)
		}
	}
	// nor does the browse of a view whose function prints: its lines are dropped
	if _, err := pool.Exec(ctx, "CREATE OR REPLACE VIEW manydb_loud AS SELECT manydb_say(id) n FROM authors", 0); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, "DROP VIEW manydb_loud", 0)
	loud := db.ObjRef{Schema: "MANYDB", Name: "MANYDB_LOUD", Kind: db.KindView}
	for name, s := range map[string]db.Session{"pooled": pool, "pinned": pin} {
		for _, f := range []db.FilterSet{{}, {Filters: []db.Filter{{Column: "N", Op: ">", Value: "0", Enabled: true}}}} {
			if res, err := s.Rows(ctx, db.RowQuery{ObjRef: loud, Limit: 10, Filters: f}); err != nil || len(res.Rows) == 0 || res.Message != "" {
				t.Fatalf("%s browse: %+v %v", name, res, err)
			}
			if _, err := s.Count(ctx, db.RowQuery{ObjRef: loud, Filters: f}, false); err != nil {
				t.Fatal(err)
			}
			for range 9 { // every connection of the pool
				if res, err := s.Exec(ctx, "BEGIN NULL; END;", 0); err != nil || res.Message != "Statement executed" {
					t.Errorf("%s after a browse: %+v %v", name, res, err)
				}
			}
		}
	}
	// inside a transaction of the user's
	for _, st := range []string{"BEGIN", "UPDATE authors SET bio = 'tx' WHERE id = 1"} {
		if _, err := pin.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := pin.Exec(ctx, "BEGIN DBMS_OUTPUT.PUT_LINE('in tx'); END;", 0); err != nil || res.Message != "Statement executed\nin tx" {
		t.Errorf("%+v %v", res, err)
	}
	if _, err := pin.Exec(ctx, "ROLLBACK", 0); err != nil {
		t.Fatal(err)
	}
	if res, err := pin.Exec(ctx, "SELECT bio FROM authors WHERE id = 1", 0); err != nil || res.Rows[0][0] != "none" {
		t.Errorf("reading the output ended the transaction: %+v %v", res, err)
	}
}

// trips counts the round trips of a connection: a write that follows a read.
type trips struct {
	net.Conn
	n    *atomic.Int64
	read *atomic.Bool
}

func (c trips) Read(b []byte) (int, error) { c.read.Store(true); return c.Conn.Read(b) }

func (c trips) Write(b []byte) (int, error) {
	if c.read.Swap(false) {
		c.n.Add(1)
	}
	return c.Conn.Write(b)
}

// Reading the output costs a statement one round trip, asking for the types of a query's columns another, and a catalog query has neither.
func TestIntegrationOutputRoundTrips(t *testing.T) {
	open(t, nil).Close()
	c, err := config.ParseURL(testURL())
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int64
	var read atomic.Bool
	s, err := (drv{}).Open(ctx, c, func(ctx context.Context, network, addr string) (net.Conn, error) {
		nc, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return trips{nc, &n, &read}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := sqlbase.Base(s)
	count := func(run func() error) int64 {
		t.Helper()
		if err := run(); err != nil { // the first run of a text may cost more
			t.Fatal(err)
		}
		was := n.Load()
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return n.Load() - was
	}
	for _, text := range []string{"SELECT 1 FROM dual", "BEGIN NULL; END;", "BEGIN DBMS_OUTPUT.PUT_LINE('x'); END;"} {
		plain := count(func() error { _, err := base.Q(ctx, text); return err })
		count(func() error { _, err := s.Exec(ctx, text, 0); return err }) // clears what the plain run left
		with := count(func() error { _, err := s.Exec(ctx, text, 0); return err })
		t.Logf("%s: %d round trips, %d with the output", text, plain, with)
		more := int64(1)
		if strings.HasPrefix(text, "SELECT") {
			more = 2
		}
		if with > plain+more {
			t.Errorf("%s: %d round trips, %d without the output", text, with, plain)
		}
	}
}

// An account that may not use DBMS_OUTPUT works like every other one, and shows no output.
func TestIntegrationWithoutOutput(t *testing.T) {
	defer func(s string) { enableOutput = s }(enableOutput)
	enableOutput = "BEGIN manydb_no_such_package.enable(NULL); END;" // what a connection without the right gets: PLS-00201
	s, other := open(t, nil), open(t, nil)
	if _, err := s.Exec(ctx, "CREATE OR REPLACE PROCEDURE bump_books AS BEGIN UPDATE books SET price = 77; DBMS_OUTPUT.PUT_LINE('bumped'); END;", 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if res, err := s.Exec(ctx, "CALL bump_books()", 0); err != nil || res.Message != "Statement executed" {
			t.Fatalf("%+v %v", res, err)
		}
		if res, err := other.Exec(ctx, "SELECT DISTINCT price FROM books", 0); err != nil || fmt.Sprint(res.Rows) != "[[77]]" {
			t.Errorf("the CALL is not committed: %+v %v", res, err)
		}
	}
	if _, err := s.Exec(ctx, "BEGIN DBMS_OUTPUT.PUT_LINE('x'); RAISE_APPLICATION_ERROR(-20001, 'boom'); END;", 0); err == nil || strings.Contains(err.Error(), "printed") {
		t.Errorf("%v", err)
	}
}
