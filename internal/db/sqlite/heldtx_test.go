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
		b, err := sqlbase.NewSQL(pool, sqlbase.SQLOptions{HoldTx: true, Dialect: "oracle"}).Pin(ctx)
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
	do(b, "DELETE FROM t WHERE id = 8")
	count(b, 0)
}
