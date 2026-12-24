package mssql

import (
	"fmt"
	"testing"

	"manydb/internal/db"
)

// #387: a script goes to the server in the pieces that db.Split makes, and the run goes on after an error.
func TestIntegrationBlocks(t *testing.T) {
	s := open(t, nil)
	run := func(text string) (out []string) {
		t.Helper()
		for _, st := range db.Split("mssql", text) {
			r, err := s.Exec(ctx, st.Text, 0)
			switch {
			case err != nil:
				out = append(out, "error: "+err.Error())
			case r.HasRows:
				out = append(out, fmt.Sprint(r.Rows))
			default:
				out = append(out, r.Message)
			}
		}
		return out
	}
	run("CREATE TABLE a (x int); INSERT INTO a VALUES (1), (2); CREATE TABLE b (x int); INSERT INTO b VALUES (1), (2)")
	const left = "SELECT (SELECT COUNT(*) FROM a), (SELECT COUNT(*) FROM b)"
	for _, c := range []struct{ text, want string }{
		{"IF 1 = 0\nBEGIN\n  DELETE FROM a;\n  DELETE FROM b;\nEND\n;" + left, "[0 rows affected [[2 2]]]"},
		{"WHILE 1 = 0 BEGIN PRINT 'x'; INSERT INTO b VALUES (100); END;" + left, "[0 rows affected [[2 2]]]"},
		{"IF DB_NAME() <> 'x' RETURN; DELETE FROM a", "[0 rows affected]"},
		{"IF 1 = 1 SELECT 'yes' AS y", "[[[yes]]]"},
		{"DECLARE @n int = 1; SELECT @n AS n; SELECT 2", "[[[1]] [[2]]]"},
		{"DECLARE @n int; SELECT @n = MAX(x) FROM a; UPDATE b SET x = x + 0 WHERE x <= @n", "[3 rows affected]"},
		{"DECLARE @n int = 1; UPDATE b SET x = x + 0; SELECT @n", "[[[1]]]"},
		{"BEGIN TRY BEGIN TRAN; DELETE FROM a; SELECT 1 / 0; COMMIT; END TRY BEGIN CATCH ROLLBACK; SELECT 'undone'; END CATCH;" + left, "[[] [[2 2]]]"},
		{"IF 1 = 0 DELETE FROM a; ELSE DELETE FROM b WHERE x = 5; " + left, "[0 rows affected [[2 2]]]"},
	} {
		if got := fmt.Sprint(run(c.text)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.text, got, c.want)
		}
	}
}
