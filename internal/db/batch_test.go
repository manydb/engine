package db

import (
	"reflect"
	"strings"
	"testing"
)

// #387: the statements of a block were sent one by one, so those behind a false IF ran.
func TestSplitTSQLBlocks(t *testing.T) {
	for _, want := range [][]string{ // joined with "; " and split again
		{"IF 1 = 0\nBEGIN\n  DELETE FROM a;\n  DELETE FROM b;\nEND", "SELECT 1"},
		{"SELECT 1", "WHILE 1 = 0 BEGIN PRINT 'x'; INSERT INTO t VALUES (100); END", "SELECT 2"},
		{"BEGIN TRY DELETE FROM a; COMMIT; END TRY BEGIN CATCH ROLLBACK; SELECT 1; END CATCH", "SELECT 2"},
		{"BEGIN TRY DELETE FROM a; END TRY BEGIN CATCH ROLLBACK; THROW; END CATCH; SELECT 2"}, // THROW ends the batch
		{"IF @@SERVERNAME = 'prod' RETURN; DELETE FROM a; DELETE FROM b"},
		{"SELECT 1; IF 1 = 0 GOTO done; DELETE FROM a; done: SELECT 2"}, // the label may stand before the GOTO
		{"IF 1 = 0 SELECT 1; ELSE SELECT 2", "SELECT 3"},
		{"IF 1 = 0 BEGIN SELECT 1; END ELSE BEGIN SELECT 2; SELECT CASE WHEN 1 = 1 THEN 3 END; END", "SELECT 3"},
		{"IF 1 = 0 DELETE FROM a", "DELETE FROM b"}, // an IF without a block is over at its ;
		{"DECLARE @n int = 1; SELECT 5; SELECT @N AS n", "SELECT * FROM t"},
		{"DECLARE @a int; SET @a = 1; DECLARE @b int = @a; SELECT 1; SELECT @b", "SELECT @@ROWCOUNT"},
		{"DECLARE c CURSOR FOR SELECT a FROM t; OPEN c; FETCH NEXT FROM c; CLOSE c; DEALLOCATE c", "SELECT 1"},
		{"BEGIN TRAN", "DELETE FROM a", "COMMIT", "BEGIN TRANSACTION t1", "ROLLBACK", "BEGIN DISTRIBUTED TRAN", "COMMIT"},
		{"DROP TABLE IF EXISTS a", "CREATE TABLE a (x int)", "SELECT throw FROM a", "SELECT 1"},
		{"SELECT CASE WHEN 1 = 1 THEN 2 END", "SELECT 'BEGIN', [begin], 1 -- BEGIN\n", "SELECT 2"},
		{"BEGIN SELECT 1; END CONVERSATION @h; SELECT 2; END", "SELECT 3"},
	} {
		if got := texts("mssql", strings.Join(want, "; ")+";"); !reflect.DeepEqual(got, trimAll(want)) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
	got := texts("mssql", "DECLARE @n int = 1; SELECT 1;\nGO\nSELECT @n;\nBEGIN SELECT 1;\ngo\nCREATE PROC p @n int AS SELECT 1; SELECT @n\nGO\nSELECT 2")
	if want := []string{"DECLARE @n int = 1", "SELECT 1", "SELECT @n", "BEGIN SELECT 1", "CREATE PROC p @n int AS SELECT 1; SELECT @n", "SELECT 2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("GO: %q", got)
	}
	if st := Split("mssql", "BEGIN SELECT 1;\n-- name: x\nSELECT 2; END"); len(st) != 1 || st[0].Label != "x" {
		t.Errorf("label: %+v", st)
	}
}

func trimAll(in []string) (out []string) {
	for _, s := range in {
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func TestSplitMariaDBBlocks(t *testing.T) {
	for _, want := range [][]string{
		{"IF 1=0 THEN DELETE FROM a; DELETE FROM b; END IF", "SELECT 1"},
		{"-- c\nif 1=0 then select if(1,2,3); elseif 2 then select 1; else if 1 then select 2; end if; select 3; end if", "SELECT 1"},
		{"WHILE @x < 3 DO SET @x = @x + 1; DO IF(1,2,3); END WHILE", "SELECT @x"},
		{"l: LOOP SET @x = 1; LEAVE l; END LOOP l", "SELECT 1"},
		{"REPEAT SET @x = REPEAT('a', 2); UNTIL CASE WHEN 1 THEN 1 END END REPEAT", "SELECT 1"},
		{"FOR i IN 1..3 DO INSERT INTO t VALUES (i); SELECT 1 FOR UPDATE; END FOR", "SELECT 1"},
		{"CASE 1 WHEN 1 THEN SELECT CASE WHEN 1 THEN IF(1,2,3) ELSE IF(1,2,3) END; ELSE BEGIN END; END CASE", "SELECT 1"},
		{"BEGIN NOT ATOMIC DECLARE EXIT HANDLER FOR SQLEXCEPTION BEGIN ROLLBACK; END; IF 1 THEN SELECT 1; END IF; SELECT 2; END", "SELECT 1"},
		{"BEGIN", "DELETE FROM a", "COMMIT", "BEGIN WORK", "ROLLBACK"},
		{"DROP TABLE IF EXISTS a", "CREATE TABLE IF NOT EXISTS a (x INT)", "SELECT IF(1,2,3), CASE 1 WHEN 1 THEN 2 END"},
	} {
		if got := texts("mysql", strings.Join(want, "; ")+";"); !reflect.DeepEqual(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
}

// A file is read in pieces: a statement that text after the piece may still join has to wait for it.
func TestSplitPartKeepsWhatMayGoOn(t *testing.T) {
	for text, want := range map[string]int{
		"SELECT 1; SELECT 2; SELECT 3": 2, "SELECT 1; DECLARE @n int; SELECT 2; SELECT 3": 1, "DECLARE @n int; SELECT 2;\nGO\nSELECT 3; SELECT 4": 3,
		"SELECT 1; IF 1 = 0 BEGIN SELECT 2; SELECT 3": 1, "": 0, "DECLARE @n int": 0,
	} {
		if _, _, sure := SplitPart("mssql", ";", text); sure != want {
			t.Errorf("%q: %d, want %d", text, sure, want)
		}
	}
}

func TestCompound(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		block, rows   bool
		ddl           string
	}{
		{"mssql", "IF 1 = 1 SELECT 'yes' AS y", true, true, ""},
		{"mssql", "DECLARE @n int = 1; SELECT @n", true, true, ""},
		{"mssql", "DECLARE @n int; SELECT TOP (1) @n = a FROM t; UPDATE t SET a = @n", true, false, ""},
		{"mssql", "IF EXISTS (SELECT 1 FROM t) INSERT INTO u SELECT a FROM t UNION ALL SELECT 2", true, false, ""},
		{"mssql", "DECLARE @n int; DROP TABLE t; SELECT @n", true, true, "DROP"},
		{"mssql", "SELECT 1 DROP TABLE t", false, false, "DROP"},
		{"mssql", "SELECT [drop], 'DROP' FROM t", false, false, ""},
		{"mssql", "DROP TABLE IF EXISTS t", false, false, "DROP"},
		{"mssql", "BEGIN TRAN", false, false, ""},
		{"mssql", "CREATE PROC p AS BEGIN SELECT 1; END", false, false, "CREATE"},
		{"mysql", "IF 1 THEN DROP TABLE t; END IF", true, false, "DROP"},
		{"mysql", "l: LOOP LEAVE l; END LOOP", true, false, ""},
		{"mysql", "BEGIN", false, false, ""},
		{"postgres", "BEGIN; DROP TABLE t", false, false, ""},
	} {
		rows := c.dialect == "mssql" && BatchRows(c.stmt)
		if got := Compound(c.dialect, c.stmt); got != c.block || rows != c.rows || BuriedDDL(c.dialect, c.stmt) != c.ddl {
			t.Errorf("%s %q: compound %v, rows %v, ddl %q", c.dialect, c.stmt, got, rows, BuriedDDL(c.dialect, c.stmt))
		}
		if c.block && IsReadOnly(c.dialect, c.stmt) {
			t.Errorf("%s %q is taken for a read", c.dialect, c.stmt)
		}
	}
	if TxVerb("mysql", "BEGIN NOT ATOMIC SELECT 1; END") != 0 || TxVerb("postgres", "BEGIN NOT DEFERRABLE") != 1 {
		t.Error("BEGIN NOT ATOMIC starts a block, not a transaction")
	}
	if !OneConnection("mssql", []Stmt{{Text: "DECLARE @n int; BEGIN TRAN; UPDATE t SET a = @n"}}) || OneConnection("mssql", []Stmt{{Text: "IF 1 = 1 UPDATE t SET a = 1"}}) {
		t.Error("a batch that begins a transaction needs a connection of its own")
	}
	if !MovesNames("mssql", "DECLARE @n int; USE other; SELECT @n") || MovesNames("mssql", "SELECT 1 OPTION (USE HINT ('x'))") {
		t.Error("USE inside a batch")
	}
}
