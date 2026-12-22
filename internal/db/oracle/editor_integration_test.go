package oracle

import (
	"context"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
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
