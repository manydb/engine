package sqlite

import (
	"context"
	"testing"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// The transactions that database/sql holds for Oracle, on a server every machine has: a batch joins the one the user
// opened, a failed batch takes only itself back, and what is not a lone verb is sent.
func TestHeldTransaction(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t, nil)
	pool := sqlbase.Base(s).B.(*sqlbase.SQLBackend).DB
	if _, err := pool.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	pin := func() *sqlbase.SQLBackend {
		t.Helper()
		b, err := sqlbase.NewSQL(pool, sqlbase.SQLOptions{HoldTx: true, OwnTx: true, Dialect: "oracle"}).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return b.(*sqlbase.SQLBackend)
	}
	do := func(b *sqlbase.SQLBackend, q string) {
		t.Helper()
		if _, err := b.Query(ctx, q, nil, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(b sqlbase.Backend, want int64) {
		t.Helper()
		res, err := b.Query(ctx, "SELECT COUNT(*) FROM t", nil, 0)
		if err != nil || res.Rows[0][0] != want {
			t.Errorf("%+v %v, want %d rows", res, err, want)
		}
	}
	insert := func(ids ...string) (out []db.Statement) {
		for _, id := range ids {
			out = append(out, db.Statement{Text: "INSERT INTO t VALUES (" + id + ")"})
		}
		return
	}
	for end, want := range map[string]int64{"ROLLBACK": 0, "COMMIT": 3, "": 0} { // "": the tab is closed
		b := pin()
		do(b, "DELETE FROM t")
		do(b, "BEGIN;")
		do(b, "INSERT INTO t VALUES (1)")
		if _, err := b.Run(ctx, insert("2", "3"), true); err != nil {
			t.Fatal(err)
		}
		if n, err := b.Run(ctx, insert("4", "4"), true); err == nil || n != 1 {
			t.Errorf("%d %v", n, err)
		}
		count(b, 3)
		if _, err := b.Query(ctx, "BEGIN", nil, 0); err == nil {
			t.Error("a second BEGIN")
		}
		if end != "" {
			do(b, end)
		}
		b.Close()
		p := pin()
		count(p, want)
		p.Close()
	}
	b := pin()
	defer b.Close()
	if _, err := b.Query(ctx, "BEGIN NULL; END;", nil, 0); err == nil {
		t.Error("a block was answered without sending it")
	}
	if _, err := b.Run(ctx, insert("8", "8"), true); err == nil {
		t.Error("a duplicate went in")
	}
	do(b, "DELETE FROM t") // all of it: the loop above runs in any order, and COMMIT leaves its rows
	count(b, 0)
}

// The state of a pinned tab's transaction is what the driver says after each statement and each save.
func TestPinnedSessionReportsTheDriversState(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t, nil)
	b := sqlbase.Base(s)
	state := false
	on := sqlbase.Open(b.E, b.Conn, sqlbase.NewSQL(b.B.(*sqlbase.SQLBackend).DB, sqlbase.SQLOptions{Dialect: "sqlite", OpenTx: func(any) bool { return state }}), "", "", "")
	p, err := on.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if db.InTx(p, true) {
		t.Error("a new connection has no transaction")
	}
	state = true
	if _, err := p.Exec(ctx, "SELECT 1", 0); err != nil || !db.InTx(p, false) {
		t.Errorf("after a statement: %v", err)
	}
	state = false
	if err := p.Apply(ctx, []db.Statement{{Text: "DELETE FROM nokey"}}); err != nil || db.InTx(p, true) {
		t.Errorf("after a save: %v", err)
	}
}
