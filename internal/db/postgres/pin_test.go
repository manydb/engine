package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/db"
)

func TestPinKeepsTransactionAndTempTable(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	pin := must(s.(db.Pinner).Pin(ctx))
	for _, q := range []string{"BEGIN", "CREATE TEMP TABLE manydb_pin (a int)", "INSERT INTO manydb_pin VALUES (1),(2),(3)"} {
		must(pin.Exec(ctx, q, 0))
	}
	res := must(pin.Exec(ctx, "SELECT a FROM manydb_pin ORDER BY a", 2)) // temp table is visible on the pinned connection only
	if len(res.Rows) != 2 || !res.Truncated {
		t.Errorf("limit: %+v", res)
	}
	must(pin.Exec(ctx, "ROLLBACK", 0))
	if _, err := pin.Exec(ctx, "SELECT a FROM manydb_pin", 0); err == nil {
		t.Error("ROLLBACK should have removed the temp table")
	}
	pin.Close()
	if _, err := pin.Exec(ctx, "SELECT 1", 0); err == nil {
		t.Error("Exec after Close should fail")
	}
}

// A SELECT on a pinned connection is wrapped to stop at limit+1 rows; the count must be of the rows given back,
// not of the wrapped statement (300 rows used to report 301).
func TestPinnedCutResultCountsItsRows(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	pin := must(s.(db.Pinner).Pin(ctx))
	defer pin.Close()
	res := must(pin.Exec(ctx, "SELECT g FROM generate_series(1, 1000) g", 300))
	if len(res.Rows) != 300 || !res.Truncated || res.Affected != 300 {
		t.Errorf("cut: %d rows, truncated %v, affected %d", len(res.Rows), res.Truncated, res.Affected)
	}
	res = must(pin.Exec(ctx, "SELECT g FROM generate_series(1, 7) g", 300))
	if len(res.Rows) != 7 || res.Truncated || res.Affected != 7 {
		t.Errorf("whole: %d rows, truncated %v, affected %d", len(res.Rows), res.Truncated, res.Affected)
	}
}

type recExec struct {
	ran    []string
	failOn string
	err    error // of failOn; nil = boom
}

func (r *recExec) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	r.ran = append(r.ran, sql)
	if sql == r.failOn {
		if r.err != nil {
			return pgconn.CommandTag{}, r.err
		}
		return pgconn.CommandTag{}, errors.New("boom")
	}
	return pgconn.CommandTag{}, nil
}

func (r *recExec) QueryRow(context.Context, string, ...any) pgx.Row { panic("no row check planned") }

func TestPinnedApplyOwnsTransaction(t *testing.T) {
	stmts := []db.Statement{{Text: "UPDATE a"}, {Text: "UPDATE b"}, {Text: "UPDATE c"}}
	r := &recExec{}
	if err := (&session{}).applyOn(context.Background(), r, true, stmts); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.ran, "|"); got != "BEGIN|UPDATE a|UPDATE b|UPDATE c|COMMIT" {
		t.Errorf("order: %s", got)
	}
	r = &recExec{failOn: "UPDATE b"}
	if err := (&session{}).applyOn(context.Background(), r, true, stmts); err == nil {
		t.Fatal("no error")
	}
	if got := strings.Join(r.ran, "|"); got != "BEGIN|UPDATE a|UPDATE b|ROLLBACK" {
		t.Errorf("failure order: %s", got)
	}
	r = &recExec{} // the pin already holds a transaction: join it
	(&session{}).applyOn(context.Background(), r, false, stmts)
	if got := strings.Join(r.ran, "|"); got != "UPDATE a|UPDATE b|UPDATE c" {
		t.Errorf("joined: %s", got)
	}
}

// The terminal asks InTx on its UI loop: a statement that runs on the pinned connection must not hold the answer.
func TestPinnedInTxDoesNotWaitForAStatement(t *testing.T) {
	s := openTest(t)
	defer s.Close()
	ctx := context.Background()
	pin := must(s.(db.Pinner).Pin(ctx))
	defer pin.Close()
	must(pin.Exec(ctx, "BEGIN", 0))
	ran := make(chan error, 1)
	go func() { _, err := pin.Exec(ctx, "SELECT pg_sleep(2)", 0); ran <- err }()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	if !db.InTx(pin, false) || time.Since(start) > time.Second {
		t.Fatalf("in a transaction: %v, after %s", db.InTx(pin, false), time.Since(start))
	}
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	must(pin.Exec(ctx, "ROLLBACK", 0))
	if db.InTx(pin, true) {
		t.Fatal("still in a transaction after ROLLBACK")
	}
}
