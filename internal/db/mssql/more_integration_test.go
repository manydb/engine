package mssql

import (
	"fmt"
	"strings"
	"testing"
)

// #393: a procedure, a batch or a loop can answer with several results.
func TestIntegrationSeveralResults(t *testing.T) {
	s := open(t, nil)
	for _, q := range []string{"CREATE TABLE n (i int)", "CREATE PROCEDURE p1 AS BEGIN SELECT 1 AS a; INSERT INTO n VALUES (1), (2); SELECT i FROM n; SELECT 'x' AS b, 2 AS c WHERE 1 = 0; END"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.Exec(ctx, "EXEC p1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.More) != 2 || len(r.More[0].Rows) != 1 || !r.More[0].Truncated || len(r.More[1].Rows) != 0 || len(r.More[1].Columns) != 2 {
		t.Errorf("%+v", r.More)
	}
	if r, err = s.Exec(ctx, "EXEC sp_help 'n'", 0); err != nil || len(r.More) < 3 {
		t.Errorf("sp_help: %+v %v", r, err)
	}
	r, err = s.Exec(ctx, "DECLARE @i int = 0; WHILE @i < 60 BEGIN SELECT @i AS i; SET @i += 1; END", 0)
	if err != nil || len(r.More) != 50 || fmt.Sprint(r.More[49].Rows) != "[[50]]" || !strings.Contains(r.Message, "60 results; the last 9 are not shown") {
		t.Errorf("loop: %+v %v", r, err)
	}
	if _, err = s.Exec(ctx, "BEGIN SELECT 1; SELECT 1 / 0; SELECT 2; END", 0); err == nil {
		t.Error("the error behind the first result is lost")
	}
}
