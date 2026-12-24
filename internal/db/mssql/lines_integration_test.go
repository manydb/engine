package mssql

import (
	"fmt"
	"testing"

	"manydb/internal/db"
)

// #925: every result of a batch is shown, whatever line its statement stands on.
func TestIntegrationStatementsWithoutSemicolons(t *testing.T) {
	pool := open(t, nil)
	pin, err := pool.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for name, s := range map[string]db.Session{"pool": pool, "pin": pin} {
		for _, c := range [][2]string{
			{"PRINT 'a'\nSELECT 1 AS a", "a [[1]]"},
			{"SET NOCOUNT ON\nSELECT 1 AS a\nSET NOCOUNT OFF", " [[1]]"},
			{"SELECT 1 AS a\nSELECT 2 AS b", " [[1]] [[2]]"},
			{"UPDATE books SET price = price\nSELECT COUNT(*) FROM books", "3 rows affected [[3]]"},
			{"CREATE TABLE #t (a int)\nINSERT INTO #t VALUES (1), (2)\nSELECT a FROM #t ORDER BY a\nDROP TABLE #t", "2 rows affected [[1] [2]]"},
			{"DECLARE c CURSOR FOR SELECT id FROM books ORDER BY id\nOPEN c\nFETCH NEXT FROM c\nCLOSE c\nDEALLOCATE c", " [[1 1]]"}, // the second is the server's ROWSTAT
			{"UPDATE books SET price = price", "3 rows affected"},
			{"INSERT INTO nokey SELECT 'n', 1 WHERE 1 = 0", "0 rows affected"},
			{"PRINT 'a'\nIF 1 = 0 SELECT 1", "0 rows affected\na"},
			{"CREATE VIEW v AS SELECT 1 AS a", "Statement executed"},
			{"DROP VIEW v", "Statement executed"},
			{"BEGIN TRAN\nSELECT 1 AS a\nCOMMIT", " [[1]]"},
		} {
			res, err := s.Exec(ctx, c[0], 10)
			if err != nil {
				t.Errorf("%s %s: %v", name, c[0], err)
				continue
			}
			got := res.Message
			for _, r := range append([]*db.Result{res}, res.More...) {
				if r.HasRows {
					got += fmt.Sprint(" ", r.Rows)
				}
			}
			if got != c[1] {
				t.Errorf("%s %s\n got %q\nwant %q", name, c[0], got, c[1])
			}
		}
		if _, err := s.Exec(ctx, "PRINT 'a'\nSELECT 1 / 0", 10); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
