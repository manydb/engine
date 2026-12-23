package mysql

import (
	"context"
	"slices"
	"testing"

	"manydb/internal/db"
)

func TestPinKeepsTransaction(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	tbl := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(tbl)+" (a int) ENGINE=InnoDB")
	pin, err := s.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for _, st := range []string{"BEGIN", "INSERT INTO " + q(tbl) + " VALUES (1)"} {
		if _, err := pin.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	if r := exec(t, s, "SELECT a FROM "+q(tbl)); len(r.Rows) != 0 {
		t.Errorf("uncommitted row visible outside the pin: %v", r.Rows)
	}
	if _, err := pin.Exec(ctx, "ROLLBACK", 0); err != nil {
		t.Fatal(err)
	}
	if r, err := pin.Exec(ctx, "SELECT a FROM "+q(tbl), 0); err != nil || len(r.Rows) != 0 {
		t.Errorf("after rollback: %v %v", r, err)
	}
	var _ db.Session = pin
}

// A pinned connection has no transaction of its own for a commit: what went through is in the user's, and sent again it would
// be there twice. A transaction that the server ended takes it along.
func TestPinnedCommitNamesTheSavedChanges(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	tbl := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(tbl)+" (a int PRIMARY KEY) ENGINE=InnoDB")
	exec(t, s, "INSERT INTO "+q(tbl)+" VALUES (1)")
	ins := func(a string) db.Change {
		return db.Change{Kind: db.Insert, ObjRef: ref(tbl), Set: []db.KeyVal{{Col: "a", Val: a}}}
	}
	changes := []db.Change{ins("5"), ins("1"), ins("6")}
	pin, err := s.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if _, err := pin.Exec(ctx, "BEGIN", 0); err != nil {
		t.Fatal(err)
	}
	for sess, want := range map[db.Session][]bool{s: nil, pin: {true, false, false}} {
		st, err := sess.Plan(changes)
		if err != nil {
			t.Fatal(err)
		}
		if err = sess.Apply(ctx, st); err == nil || !slices.Equal(db.SavedChanges(st, err), want) {
			t.Errorf("%T: saved %v, %v", sess, db.SavedChanges(st, err), err)
		}
	}
	if r := exec(t, s, "SELECT a FROM "+q(tbl)); len(r.Rows) != 1 {
		t.Errorf("outside the transaction: %v", r.Rows)
	}
}
