package mysql

import (
	"context"
	"slices"
	"strings"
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

// ROLLBACK does not take back what a table without transactions was given, and the commit was reported as one of which nothing is saved.
func TestFailedCommitOnATableWithoutTransactions(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	old, inno := tempTable(t, s), tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(old)+" (a int PRIMARY KEY, v int) ENGINE=MyISAM")
	exec(t, s, "CREATE TABLE "+q(inno)+" (a int PRIMARY KEY, v int) ENGINE=InnoDB")
	exec(t, s, "INSERT INTO "+q(old)+" VALUES (1, 1)")
	exec(t, s, "INSERT INTO "+q(inno)+" VALUES (1, 1)")
	ins := func(table, a string) db.Change {
		return db.Change{Kind: db.Insert, ObjRef: ref(table), Set: []db.KeyVal{{Col: "a", Val: a}}}
	}
	edit := func(table string, a int64) db.Change {
		return db.Change{Kind: db.Update, ObjRef: ref(table), Key: []db.KeyVal{{Col: "a", Val: a}}, Set: []db.KeyVal{{Col: "v", Val: "9"}}}
	}
	for _, c := range []struct {
		changes []db.Change
		want    []bool
	}{
		{[]db.Change{edit(old, 1), ins(old, "2"), ins(old, "1"), ins(old, "3")}, []bool{true, true, false, false}},
		{[]db.Change{edit(inno, 1), edit(old, 1), ins(inno, "1")}, []bool{false, true, false}}, // only what InnoDB was given is taken back
		{[]db.Change{ins(old, "1"), ins(old, "7")}, nil},
		{[]db.Change{edit(inno, 1), ins(inno, "1")}, nil},
	} {
		st, err := s.Plan(c.changes)
		if err != nil {
			t.Fatal(err)
		}
		err = s.Apply(ctx, st)
		if err == nil || !slices.Equal(db.SavedChanges(st, err), c.want) || db.OutcomeUnknown(err) || strings.Contains(err.Error(), "stay applied") != (c.want != nil) {
			t.Errorf("saved %v, want %v: %v", db.SavedChanges(st, err), c.want, err)
		}
	}
	if r := exec(t, s, "SELECT v FROM "+q(inno)); len(r.Rows) != 1 || db.FormatValue(r.Rows[0][0]) != "1" {
		t.Errorf("the InnoDB table: %v", r.Rows)
	}
	if r := exec(t, s, "SELECT a FROM "+q(old)+" ORDER BY a"); len(r.Rows) != 2 {
		t.Errorf("the MyISAM table: %v", r.Rows)
	}
}
