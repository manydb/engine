package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// fakeConn answers whoami and fails every other statement as the driver does after a cancel.
type fakeConn struct {
	fullConn
	who  string
	info string // what the connection does, as the process list says
	sent *[]string
}

func (f fakeConn) Close() error { return nil }
func (f fakeConn) QueryContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	if q == "slow" {
		return nil, context.Cause(ctx)
	}
	if strings.Contains(q, "processlist") {
		return &fakeRows{who: f.info}, nil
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
	}{
		{"cancelled", "9 db1 3306", "slow", nil, true, []string{"KILL 7"}},
		{"a statement that only failed", "9 db1 3306", "slow", nil, false, nil},
		{"enough rows", "9 db1 3306", "slow", errEnough, true, nil},
		{"the second connection is on another server", "9 db2 3306", "slow", nil, true, nil},
		{"a proxy sent it elsewhere: the connection does something else", "9 db1 3306", "delete from t", nil, true, nil},
		{"it had just ended", "9 db1 3306", "", nil, true, nil},
	} {
		var sent []string
		c, err := killConnector{fakeConnector{fakeConn{who: "7 db1 3306", sent: &sent}}, fakeConnector{fakeConn{who: tc.side, info: tc.info, sent: &sent}}}.Connect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		if tc.cancel {
			cancel(tc.cause)
		}
		k := c.(*killConn)
		for range 2 { // a second cancel sends nothing more
			if _, err := k.QueryContext(ctx, "slow", nil); err != nil && tc.cancel && !errors.Is(err, context.Cause(ctx)) {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
		if !slices.Equal(sent, tc.want) || k.dead != (tc.cancel && tc.cause == nil) {
			t.Errorf("%s: sent %v, dead %v", tc.name, sent, k.dead)
		}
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
		{"update t set n = n + 1", "call p()", true},
		{"", "call p()", false},
		{"select 2", "select 1", false},
	} {
		if got := runs(tc.info, tc.q); got != tc.want {
			t.Errorf("%q / %q: %v", tc.info, tc.q, got)
		}
	}
}
