package db

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCursorStatement(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"postgres", "select * from t order by a limit 5000;", true},
		{"postgres", "with x as (select 1) select * from x", true},
		{"postgres", "select * from t for update", false},
		{"postgres", "select * into x from t", false},
		{"postgres", "with d as (delete from t returning *) select * from d", false},
		{"postgres", "select 1; select 2", false},
		{"postgres", "delete from t returning *", false},
		{"postgres", "show all", false},
		{"mysql", "select * from t lock in share mode", false},
		{"mysql", "select * from `mysql`.`general_log`", false},
		{"mssql", "select * from dbo.t", true},
		{"mssql", "select * from t with (updlock)", false},
		{"mssql", "select * from other.dbo.t", false},
		{"mssql", "select * from [other]..[t]", false},
		{"redis", "GET a", false},
	} {
		if got := CursorStatement(c.dialect, c.stmt); got != c.want {
			t.Errorf("%s %q: %v", c.dialect, c.stmt, got)
		}
	}
}

// fakeRaw counts what the hub does with a driver's cursor.
type fakeRaw struct{ cancelled, closed atomic.Int32 }

func (f *fakeRaw) hold(server string, owner any, next func(int) (*Result, error)) Cursor {
	return HoldCursor(server, owner, RawCursor{Next: next, Cancel: func() { f.cancelled.Add(1) }, Close: func() { f.closed.Add(1) }})
}

func more(int) (*Result, error) { return &Result{Truncated: true}, nil }

func TestYieldForClosesOnlyForWritesOnThatServer(t *testing.T) {
	var a, b fakeRaw
	ca := a.hold("s1", 1, more)
	defer b.hold("s2", 2, more).Close()
	for _, st := range []string{"select 1", "begin", "commit", "set search_path to x"} {
		YieldFor("s1", "postgres", st)
	}
	if a.closed.Load() != 0 {
		t.Fatal("closed for a statement that writes nothing")
	}
	YieldFor("s1", "postgres", "drop table t")
	if a.closed.Load() != 1 || a.cancelled.Load() != 1 || b.closed.Load() != 0 {
		t.Fatalf("a %d/%d b %d", a.cancelled.Load(), a.closed.Load(), b.closed.Load())
	}
	var gone *CursorGone
	if _, err := ca.Next(context.Background(), 1); !errors.As(err, &gone) {
		t.Fatal(err)
	}
	ca.Close()
	if a.closed.Load() != 1 {
		t.Fatal("closed twice")
	}
}

// A write must not wait for a slow page: it cancels the read and goes on once the read has ended.
func TestYieldStopsARunningPage(t *testing.T) {
	stop, began := make(chan struct{}), make(chan struct{})
	var closed atomic.Bool
	c := HoldCursor("s3", 1, RawCursor{
		Next:   func(int) (*Result, error) { close(began); <-stop; return nil, errors.New("canceling statement") },
		Cancel: func() { close(stop) }, Close: func() { closed.Store(true) }})
	got := make(chan error)
	go func() { _, err := c.Next(context.Background(), 1); got <- err }()
	<-began
	YieldCursors("s3")
	if !closed.Load() {
		t.Fatal("the yield came back before the cursor was closed")
	}
	var gone *CursorGone
	if err := <-got; !errors.As(err, &gone) || !strings.Contains(gone.Why, "change was sent") {
		t.Fatal(err)
	}
}

func TestCursorEndsWithTheRowsOrAnError(t *testing.T) {
	var a, b fakeRaw
	c := a.hold("s4", 1, func(int) (*Result, error) { return &Result{Rows: [][]any{{1}}}, nil })
	if r, err := c.Next(context.Background(), 5); err != nil || len(r.Rows) != 1 || a.closed.Load() != 1 || a.cancelled.Load() != 0 {
		t.Fatalf("%v closed %d cancelled %d", err, a.closed.Load(), a.cancelled.Load())
	}
	c = b.hold("s4", 1, func(int) (*Result, error) { return nil, errors.New("connection reset") })
	var gone *CursorGone
	if _, err := c.Next(context.Background(), 5); !errors.As(err, &gone) || gone.Why != "connection reset" || b.closed.Load() != 1 {
		t.Fatal(err)
	}
}

func TestCursorIdleAndCap(t *testing.T) {
	old := CursorIdle
	CursorIdle = 30 * time.Millisecond
	defer func() { CursorIdle = old }()
	var a fakeRaw
	a.hold("s5", 1, more)
	for i := 0; a.closed.Load() == 0; i++ {
		if i > 200 {
			t.Fatal("never closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	CursorIdle = time.Minute
	var first, rest fakeRaw
	first.hold("s5", 7, more)
	for range MaxCursors - 1 {
		rest.hold("s5", 7, more)
	}
	if first.closed.Load() != 0 {
		t.Fatal("closed too early")
	}
	rest.hold("s5", 7, more)
	if first.closed.Load() != 1 || rest.closed.Load() != 0 {
		t.Fatal("the oldest must go")
	}
	CloseCursors(7)
	if rest.closed.Load() != MaxCursors {
		t.Fatalf("%d closed with the pool", rest.closed.Load())
	}
}
