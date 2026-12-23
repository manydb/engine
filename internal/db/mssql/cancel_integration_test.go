package mssql

import (
	"context"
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
	cancelled := func(s db.Session, q string) error {
		c, cancel := context.WithCancel(ctx)
		time.AfterFunc(700*time.Millisecond, cancel)
		_, err := s.Exec(c, q, 0)
		if err == nil {
			t.Errorf("%s: not cancelled", q)
		}
		return err
	}
	const write = "UPDATE late SET a = a + 1 WAITFOR DELAY '00:00:05'"
	err := cancelled(s, write)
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
