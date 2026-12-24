package mssql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"manydb/internal/db"
)

// A write that is saved when the cancel arrives is not reported as cancelled only; one in an open transaction is.
func TestIntegrationCancelSaysThatAWriteMayBeSaved(t *testing.T) {
	s, ctx := open(t, nil), context.Background()
	run := func(s db.Session, q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	run(s, "CREATE TABLE late (id int PRIMARY KEY, a int)")
	run(s, "INSERT INTO late VALUES (1, 1)")
	run(s, "CREATE TABLE gate (a int)")
	run(s, "INSERT INTO gate VALUES (1)")
	// The write saves its row and then waits for a lock, and the cancel is sent once the server says that it does. A
	// WAITFOR ends early now and then: the statement was over before the cancel.
	holder, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	run(holder, "BEGIN TRANSACTION")
	run(holder, "UPDATE gate SET a = a")
	waits := fmt.Sprintf("SELECT COUNT(*) FROM sys.dm_exec_requests WHERE blocking_session_id = %v", run(holder, "SELECT @@SPID").Rows[0][0])
	pool := s
	cancelled := func(s db.Session, q string) error {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		go func() {
			for c.Err() == nil {
				if r, err := pool.Exec(c, waits, 0); err == nil && r.Rows[0][0] == int64(1) {
					cancel()
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		_, err := s.Exec(c, q, 0)
		if err == nil || c.Err() != context.Canceled {
			t.Errorf("%s: not cancelled: %v, %v", q, err, c.Err())
		}
		return err
	}
	const write = "UPDATE late SET a = a + 1 UPDATE gate SET a = a"
	err = cancelled(s, write)
	if r := run(s, "SELECT a FROM late"); r.Rows[0][0] != int64(2) || !db.OutcomeUnknown(err) {
		t.Errorf("saved %v, but %v", r.Rows[0][0], err)
	}
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run(p, "BEGIN TRANSACTION")
	err = cancelled(p, write)
	p.Close()
	if r := run(s, "SELECT a FROM late"); r.Rows[0][0] != int64(2) || db.OutcomeUnknown(err) {
		t.Errorf("in a transaction: %v, %v", r.Rows[0][0], err)
	}
}
