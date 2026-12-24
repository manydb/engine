package oracle

import (
	"context"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// Oracle has no autocommit for the locks of a query: they stayed on a pooled connection and blocked every writer.
func TestIntegrationForUpdateGivesItsLocksBack(t *testing.T) {
	s := open(t, nil)
	one(t, s, "NUMBER", "1")
	c, err := s.(db.Pinner).Pin(ctx) // a second connection, taken before the pool holds the locks
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if res, err := s.Exec(ctx, "SELECT * FROM stuff FOR UPDATE", 10); err != nil || len(res.Rows) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := c.Exec(short, "UPDATE stuff SET v = 'x' WHERE k = 1", 0); err != nil {
		t.Fatalf("still locked: %v", err)
	}
}

func TestIntegrationCompileErrorsAreShown(t *testing.T) {
	s := open(t, nil)
	defer s.Exec(ctx, "DROP PROCEDURE manydb_bad", 0)
	res, err := s.Exec(ctx, "CREATE OR REPLACE PROCEDURE manydb_bad AS\nBEGIN\n  nosuch(1);\nEND;", 0)
	if err != nil || !strings.Contains(res.Message, "compilation errors") || !strings.Contains(res.Message, "line 3") || !strings.Contains(res.Message, "NOSUCH") {
		t.Errorf("%+v %v", res, err)
	}
	if res, err = s.Exec(ctx, "CREATE OR REPLACE PROCEDURE manydb_bad AS BEGIN NULL; END;", 0); err != nil || res.Message != "Statement executed" {
		t.Errorf("%+v %v", res, err)
	}
}

func TestIntegrationWithFunction(t *testing.T) {
	s := open(t, nil)
	st := db.Split("oracle", "WITH FUNCTION f(n NUMBER) RETURN NUMBER IS BEGIN RETURN n * 2; END;\nSELECT f(4) FROM dual\n/\nSELECT 2 FROM dual;")
	if len(st) != 2 {
		t.Fatalf("%+v", st)
	}
	if res, err := s.Exec(ctx, st[0].Text, 0); err != nil || res.Rows[0][0] != int64(8) {
		t.Errorf("%+v %v", res, err)
	}
}

// A statement that waits for a lock hears no cancel through a forwarded port: it must end anyway.
func TestIntegrationCancelWhileLocked(t *testing.T) {
	s := open(t, nil)
	one(t, s, "NUMBER", "1")
	defer func(d time.Duration) { cancelGrace = d }(cancelGrace)
	cancelGrace = time.Second
	c, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Exec(ctx, "SELECT * FROM stuff FOR UPDATE", 10); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(context.Context) error{
		"exec": func(ctx context.Context) error { _, err := s.Exec(ctx, "UPDATE stuff SET v = 'x'", 0); return err },
		"query": func(ctx context.Context) error {
			_, err := s.Exec(ctx, "SELECT * FROM stuff FOR UPDATE", 0)
			return err
		},
		"apply": func(ctx context.Context) error {
			return s.Apply(ctx, []db.Statement{{Text: "UPDATE stuff SET v = 'x'"}})
		},
	} {
		short, cancel := context.WithTimeout(ctx, time.Second)
		end := make(chan error, 1)
		go func() { end <- f(short) }()
		select {
		case err := <-end:
			if err == nil {
				t.Errorf("%s: went through the lock", name)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: still waiting", name)
		}
		cancel()
	}
	if res, err := s.Exec(ctx, "SELECT v FROM stuff", 0); err != nil || len(res.Rows) != 1 {
		t.Errorf("the pool after it: %+v %v", res, err)
	}
}

// The driver panics on an object type inside a cursor. That costs its connection and nothing else.
func TestIntegrationDriverPanic(t *testing.T) {
	s := open(t, nil)
	b := sqlbase.Base(s).B.(*sqlbase.SQLBackend)
	defer s.Exec(ctx, "DROP TYPE manydb_ty", 0)
	if _, err := s.Exec(ctx, "CREATE OR REPLACE TYPE manydb_ty AS OBJECT (a NUMBER, b VARCHAR2(5))", 0); err != nil {
		t.Fatal(err)
	}
	const q = "SELECT CURSOR(SELECT manydb_ty(1, 'x') FROM dual) FROM dual"
	limit := b.DB.Stats().MaxOpenConnections
	for range 3 * limit {
		if _, err := s.Exec(ctx, q, 0); err == nil {
			t.Skip("the driver reads object types now")
		}
	}
	if st := b.DB.Stats(); st.OpenConnections > limit || st.InUse != 0 {
		t.Errorf("connections left behind: %+v", st)
	}
	if res, err := s.Exec(ctx, "SELECT 1 FROM dual", 0); err != nil || len(res.Rows) != 1 {
		t.Errorf("%+v %v", res, err)
	}
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Exec(ctx, q, 0)
	end := make(chan bool)
	go func() { p.Exec(ctx, "ROLLBACK", 0); p.Close(); close(end) }()
	select {
	case <-end:
	case <-time.After(20 * time.Second):
		t.Error("the tab cannot be closed after the panic")
	}
}

// Closing a tab ends a statement that nobody can cancel.
func TestIntegrationCloseWhileLocked(t *testing.T) {
	s := open(t, nil)
	one(t, s, "NUMBER", "1")
	holder, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.Exec(ctx, "SELECT * FROM stuff FOR UPDATE", 10); err != nil {
		t.Fatal(err)
	}
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	end := make(chan error, 1)
	go func() { _, err := p.Exec(ctx, "UPDATE stuff SET v = 'x'", 0); end <- err }()
	time.Sleep(500 * time.Millisecond)
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := p.Exec(short, "SELECT 1 FROM dual", 0); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("a second statement on the busy tab: %v", err)
	}
	p.Close()
	select {
	case err := <-end:
		if err == nil {
			t.Error("went through the lock")
		}
	case <-time.After(20 * time.Second):
		t.Error("still waiting after the tab was closed")
	}
}
