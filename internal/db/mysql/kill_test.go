package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// fakeConn answers whoami and fails every other statement as the driver does after a cancel.
type fakeConn struct {
	fullConn
	who   string
	info  string // what the connection does, as the process list says
	sent  *[]string
	stop  func() // cancels while the statement runs
	state string // after the KILL
	first string // before it
}

func (f fakeConn) Close() error { return nil }
func (f fakeConn) QueryContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	if q == "slow" {
		if f.stop != nil {
			f.stop()
		}
		return nil, context.Cause(ctx)
	}
	if strings.HasPrefix(q, "SELECT state") {
		return &fakeRows{who: f.state}, nil
	}
	if strings.Contains(q, "processlist") {
		return &fakeRows{who: "1 0 " + f.first + " " + f.info}, nil
	}
	return &fakeRows{who: f.who}, nil
}
func (f fakeConn) ExecContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	*f.sent = append(*f.sent, q)
	return nil, ctx.Err()
}

type fakeRows struct {
	who  string
	done bool
}

func (*fakeRows) Columns() []string { return []string{"a"} }
func (*fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(v []driver.Value) error {
	if r.done {
		return io.EOF
	}
	v[0], r.done = []byte(r.who), true
	return nil
}

type fakeConnector struct{ c fakeConn }

func (f fakeConnector) Connect(context.Context) (driver.Conn, error) { return f.c, nil }
func (fakeConnector) Driver() driver.Driver                          { return nil }

func TestCancelKillsOnTheServer(t *testing.T) {
	for _, tc := range []struct {
		name, side string
		info       string
		cause      error
		cancel     bool
		want       []string
		late       bool // it may be saved
	}{
		{"cancelled", "9 db1 3306", "slow", nil, true, []string{"KILL 7"}, false},
		{"a statement that only failed", "9 db1 3306", "slow", nil, false, nil, false},
		{"enough rows", "9 db1 3306", "slow", errEnough, true, nil, false},
		{"the second connection is on another server", "9 db2 3306", "slow", nil, true, nil, true},
		{"a proxy sent it elsewhere: the connection does something else", "9 db1 3306", "delete from t", nil, true, nil, true},
		{"it had just ended", "9 db1 3306", "", nil, true, nil, true},
		{"it was being committed", "9 db1 3306", "slow", nil, true, []string{"KILL 7"}, true},
	} {
		var sent []string
		state := ""
		if tc.late {
			state = "waiting for handler commit"
		}
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		stop := func() {
			if tc.cancel {
				cancel(tc.cause)
			}
		}
		c, err := killConnector{fakeConnector{fakeConn{who: "7 db1 3306", sent: &sent, stop: stop}}, fakeConnector{fakeConn{who: tc.side, info: tc.info, sent: &sent, state: state}}}.Connect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		k := c.(*killConn)
		for i := range 2 { // a second cancel sends nothing more
			_, err := k.QueryContext(ctx, "slow", nil)
			if err != nil && tc.cancel && !errors.Is(err, context.Cause(ctx)) && !errors.Is(err, ctx.Err()) || i == 0 && db.OutcomeUnknown(err) != tc.late {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
		if !slices.Equal(sent, tc.want) || k.dead != (tc.cancel && tc.cause == nil) {
			t.Errorf("%s: sent %v, dead %v", tc.name, sent, k.dead)
		}
	}
}

// Inside a transaction nothing is saved without a COMMIT, and a read has nothing to save.
func TestALateCancelIsNoDoubtInATransaction(t *testing.T) {
	c := &killConn{id: "7", side: nil, dead: false}
	c.side = fakeConnector{fakeConn{who: "9 elsewhere 1"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		inTx bool
		q    string
		want bool
	}{{false, "update t set a = 1", true}, {true, "update t set a = 1", false}, {false, "select 1", false}} {
		c.dead, c.inTx = false, tc.inTx
		if err := c.outcome(ctx, tc.q, ctx.Err()); db.OutcomeUnknown(err) != tc.want {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	// typed transactions: DDL ends one, without autocommit the next write opens another
	ok := context.Background()
	for _, tc := range []struct {
		ran  []string
		q    string
		want bool
	}{
		{[]string{"START TRANSACTION"}, "update t set a = 1", false},
		{[]string{"BEGIN", "ALTER TABLE t ADD c int"}, "update t set a = 1", true},
		{[]string{"BEGIN", "CREATE TEMPORARY TABLE x (a int)"}, "update t set a = 1", false},
		{[]string{"SET autocommit = 0", "ALTER TABLE t ADD c int"}, "update t set a = 1", false},
		{[]string{"SET autocommit = 0", "COMMIT"}, "update t set a = 1", false},
		{[]string{"SET autocommit = 0", "SET autocommit = 1"}, "update t set a = 1", true},
		{[]string{"BEGIN"}, "ALTER TABLE t ADD c int", true},
	} {
		c.dead, c.inTx, c.typed = false, false, db.TxTrack{}
		for _, q := range tc.ran {
			c.outcome(ok, q, nil)
		}
		if err := c.outcome(ctx, tc.q, ctx.Err()); db.OutcomeUnknown(err) != tc.want {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

// A commit that ends between the KILL and the second look leaves no row: the look before the KILL has seen it.
func TestCommitThatEndedDuringTheKill(t *testing.T) {
	var sent []string
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &killConn{id: "7", on: "db1 3306", side: fakeConnector{fakeConn{who: "9 db1 3306", info: "update t set a = 1", first: "waiting_for_handler_commit", sent: &sent}}}
	if err := c.outcome(ctx, "update t set a = 1", ctx.Err()); !db.OutcomeUnknown(err) || len(sent) != 1 {
		t.Errorf("%v, sent %v", err, sent)
	}
}

func TestRunsKnowsItsStatement(t *testing.T) {
	for _, tc := range []struct {
		info, q string
		want    bool
	}{
		{"update t set a = 'x' where id = 1", "  update t set a = ? where id = ?", true},
		{"select 1", "select 1;", false}, // not sent like this: the script is split before
		{"select a\nfrom t", "select a\r\nfrom t", true},
		{"update t set n = n + 1", "call p()", false},
		{"select 2", "select 1", false},
	} {
		if got := runs(tc.info, tc.q); got != tc.want {
			t.Errorf("%q / %q: %v", tc.info, tc.q, got)
		}
	}
}

// Inside a procedure the list names another statement: only a connection no proxy shares may be ended then.
func TestOursInsideAProcedure(t *testing.T) {
	for _, tc := range []struct {
		row, q string
		direct bool
		want   bool
	}{
		{"1 3 updating update t set n = n + 1", "call p()", true, true},
		{"1 3  update t set n = n + 1", "insert into t values (1)", true, true}, // a trigger
		{"1 3 updating update t set n = n + 1", "call p()", false, false},
		{"0 3 updating update t set n = n + 1", "call p()", true, false},
		{"1 90 updating update t set n = n + 1", "call p()", true, false}, // at work since before we sent anything
		{"", "call p()", true, false},                                     // idle: CONCAT with NULL
		{"1 90 User_sleep slow", "slow", false, true},
	} {
		c := &killConn{direct: tc.direct, since: time.Now().Add(-5 * time.Second)}
		if _, got := c.ours(tc.row, tc.q); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

func TestGreeting(t *testing.T) {
	packet := append([]byte{60, 0, 0, 0, 10}, "8.4.0\x00\x07\x01\x00\x00salt"...)
	for _, cut := range []int{1, 4, 5, 9, 12, len(packet)} { // the network hands it over in any pieces
		g := &greeting{}
		g.feed(packet[:cut])
		g.feed(packet[cut:])
		if !g.isFrom("263") || !g.isFrom("4294967559") || g.isFrom("7") || g.isFrom("") {
			t.Errorf("cut at %d: %+v", cut, g)
		}
	}
	g := &greeting{}
	g.feed([]byte{9, 0, 0, 0, 255, 1, 2, 'e', 0, 0, 0, 0, 0}) // an error packet
	if g.isFrom("0") {
		t.Error("an error is no greeting")
	}
}
