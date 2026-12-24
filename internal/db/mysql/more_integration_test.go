package mysql

import (
	"context"
	"testing"
)

// #393: every result of a procedure is kept, and an error behind the first one is still reported.
func TestIntegrationSeveralResults(t *testing.T) {
	s := open(t)
	name := tempTable(t, s) // a name of its own
	t.Cleanup(func() { s.Exec(context.Background(), "DROP PROCEDURE IF EXISTS "+name, 0) })
	exec(t, s, "CREATE PROCEDURE "+name+"(bad INT) BEGIN SELECT 'first' AS a; SELECT 'second' AS b UNION SELECT 'x'; DO 1; SELECT 3 AS c; IF bad THEN SIGNAL SQLSTATE '45000'; END IF; END")
	r := exec(t, s, "CALL "+name+"(0)")
	if len(r.More) != 2 || r.Rows[0][0] != "first" || r.More[0].Columns[0].Name != "b" || len(r.More[0].Rows) != 2 || r.More[1].Rows[0][0] != int64(3) {
		t.Errorf("%+v", r)
	}
	if _, err := s.Exec(context.Background(), "CALL "+name+"(1)", 0); err == nil {
		t.Error("the error is lost")
	}
}
