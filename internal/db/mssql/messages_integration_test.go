package mssql

import (
	"context"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// #847: what PRINT and RAISERROR up to severity 10 say is in the result's message, on a pooled and on a pinned connection.
func TestIntegrationMessages(t *testing.T) {
	pool := open(t, nil)
	if _, err := pool.Exec(ctx, "CREATE PROCEDURE say @n int AS BEGIN PRINT concat('got ', @n); SELECT @n AS n; RAISERROR('done', 0, 1) WITH NOWAIT; END", 0); err != nil {
		t.Fatal(err)
	}
	pin, err := pool.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for name, s := range map[string]db.Session{"pool": pool, "pin": pin} {
		for _, c := range []struct {
			stmt, want string
			rows       int
		}{
			{"PRINT 'only print'", "Statement executed\nonly print", 0},
			{"RAISERROR('note %d', 10, 1, 5) WITH NOWAIT", "Statement executed\nnote 5", 0},
			{"DECLARE @i int = 0; WHILE @i < 3 BEGIN SET @i += 1; PRINT concat('step ', @i); END", "Statement executed\nstep 1\nstep 2\nstep 3", 0},
			{"PRINT N'é 漢'; UPDATE books SET price = price WHERE id = 1", "1 row affected\né 漢", 0},
			{"SELECT 1 AS a", "", 1},
			{"EXEC say 7", "got 7\ndone", 1},
			{"BEGIN PRINT 'a'; SELECT 1 AS a; PRINT 'b'; SELECT 2 AS b; PRINT 'c'; END", "a\nb\nc", 1},
			{"DECLARE @t table (a int); PRINT 'x'; INSERT @t VALUES (1), (2)", "2 rows affected\nx", 0},
		} {
			res, err := s.Exec(ctx, c.stmt, 10)
			if err != nil {
				t.Errorf("%s %s: %v", name, c.stmt, err)
			} else if res.Message != c.want || len(res.Rows) != c.rows {
				t.Errorf("%s %s:\n%q, %d rows\n%q, %d rows", name, c.stmt, res.Message, len(res.Rows), c.want, c.rows)
			}
		}
		if _, err := s.Exec(ctx, "PRINT 'step 1'; RAISERROR('boom', 16, 1)", 0); err == nil || !strings.Contains(err.Error(), "boom") || !strings.HasSuffix(err.Error(), "printed before the error:\nstep 1") {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := s.Exec(ctx, "INSERT INTO books (id) SELECT id FROM books", 0); err == nil || strings.Contains(err.Error(), "printed before") {
			t.Errorf("%s: the server's own line next to an error: %v", name, err)
		}
		res, err := s.Exec(ctx, "SET NOCOUNT ON; DECLARE @i int = 0; WHILE @i < 5000 BEGIN SET @i += 1; PRINT replicate('x', 100); END", 0)
		if err != nil || !strings.HasSuffix(res.Message, "more messages are not shown)") || len(res.Message) > maxMessages+200 {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := s.Exec(ctx, "SELECT 1 a\nGO 3\nSELECT 2 b", 0); err == nil || !strings.HasPrefix(err.Error(), "GO 3 is not supported") {
			t.Errorf("%s: %v", name, err)
		}
		if err := s.Apply(ctx, []db.Statement{{Text: "PRINT 1\nGO 3"}}); err == nil || !strings.Contains(err.Error(), "GO 3 is not supported") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := pin.Exec(ctx, "SET STATISTICS IO ON", 0); err != nil {
		t.Fatal(err)
	}
	if res, err := pin.Exec(ctx, "SELECT count(*) FROM books", 10); err != nil || !strings.Contains(res.Message, "logical reads") {
		t.Errorf("%v %+v", err, res)
	}
	soon, cancel := context.WithTimeout(ctx, time.Second) // a cancelled one says what it had printed
	defer cancel()
	if _, err := pool.Exec(soon, "RAISERROR('early', 0, 1) WITH NOWAIT; WAITFOR DELAY '00:00:20'", 0); err == nil || !strings.HasSuffix(err.Error(), "early") {
		t.Errorf("cancelled: %v", err)
	}
}
