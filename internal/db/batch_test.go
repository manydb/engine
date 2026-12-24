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

// #583: like #387, for the scripting languages of BigQuery and Snowflake.
func TestSplitScriptBlocks(t *testing.T) {
	both := [][]string{
		{"IF (FALSE) THEN SELECT 1; DELETE FROM a; ELSEIF (TRUE) THEN DELETE FROM b; ELSE IF (TRUE) THEN SELECT IF(1,2,3); END IF; SELECT 2; END IF", "SELECT 1"},
		{"BEGIN SELECT 1; DELETE FROM a; END", "SELECT 1"},
		{"-- c\n/* d */ begin\u00a0select 1; delete from a; end", "SELECT 1"},
		{"BEGIN BEGIN TRANSACTION; DELETE FROM a; COMMIT; EXCEPTION WHEN x THEN BEGIN ROLLBACK; SELECT 1; END; IF (TRUE) THEN SELECT 1; END IF; DELETE FROM b; END", "SELECT 1"},
		{"BEGIN EXCEPTION WHEN x THEN IF (TRUE) THEN SELECT 1; DELETE FROM a; END IF; DELETE FROM b; END", "SELECT 1"},
		{"WHILE (x < 3) DO SELECT CASE WHEN a THEN IF(1,2,3) ELSE 1 END; DELETE FROM a; END WHILE", "SELECT 1"},
		{"LOOP DELETE FROM a; BREAK; END LOOP", "SELECT 1"},
		{"REPEAT SELECT REPEAT('a', 2); DELETE FROM a; UNTIL (CASE WHEN x THEN TRUE END) END REPEAT", "SELECT 1"},
		{"FOR r IN (SELECT 1 AS x) DO DELETE FROM a; SELECT 1; END FOR", "SELECT 1"},
		{"CASE (x) WHEN 1 THEN SELECT CASE WHEN 1 THEN 2 END; DELETE FROM a; ELSE BEGIN SELECT 1; END; END CASE", "SELECT 1"},
		{"BEGIN MERGE INTO a USING b ON a.x = b.x WHEN MATCHED THEN UPDATE SET y = 1 WHEN NOT MATCHED THEN INSERT (x) VALUES (1); DELETE FROM a; END", "SELECT 1"},
		{"BEGIN SELECT r.end, r.begin, 'END', `END`, x AS y FROM r; DELETE FROM a; END", "SELECT 1"},
		{"BEGIN", "DELETE FROM a", "COMMIT", "BEGIN TRANSACTION", "DELETE FROM a", "ROLLBACK"},
		{"CREATE OR REPLACE PROCEDURE d.p(begin INT64) BEGIN SELECT 1; DELETE FROM a; END", "SELECT 1"},
		{"BEGIN CREATE PROCEDURE p() BEGIN SELECT 1; IF (TRUE) THEN DELETE FROM b; END IF; END; DELETE FROM a; END", "SELECT 1"},
		{"DROP TABLE IF EXISTS a", "CREATE TABLE IF NOT EXISTS a (x INT)", "CREATE TABLE b AS SELECT CASE WHEN 1 THEN 2 END AS y", "SELECT begin, declare FROM t", "SELECT 1"},
	}
	for dialect, own := range map[string][][]string{
		"bigquery": {
			{"SELECT 1", "DECLARE x INT64 DEFAULT 3; SELECT x; DELETE FROM a WHERE b = x"},
			{"# c\r IF a THEN RETURN; END IF; DELETE FROM a; DELETE FROM b"},
			{"IF a THEN RAISE USING MESSAGE = 'x'; END IF; DELETE FROM a"},
			{"SELECT 1", "RETURN; DELETE FROM a"},
			{"l: BEGIN SELECT 1; LEAVE l; DELETE FROM a; END l", "l: LOOP BREAK l; END LOOP l", "SELECT 1"},
			{"BEGIN DECLARE x INT64; m: WHILE x < 3 DO SET x = 1; CONTINUE m; END WHILE m; DELETE FROM a; END", "SELECT 1"},
			{"CREATE PROCEDURE p() BEGIN RETURN; DELETE FROM a; END", "SELECT 1"},
			{"CREATE TEMP FUNCTION f(x INT64) AS (CASE WHEN x = 1 THEN 2 END)", "CREATE TABLE FUNCTION f() AS SELECT 1", "SELECT 1"},
		},
		"snowflake": {
			{"DECLARE x INT DEFAULT 1; c CURSOR FOR SELECT 1; BEGIN OPEN c; DELETE FROM a; RETURN x; END", "SELECT 1"},
			{"DECLARE p PROCEDURE() RETURNS INT AS BEGIN SELECT 1; DELETE FROM a; END; BEGIN CALL p(); DELETE FROM b; END", "SELECT 1"},
			{"BEGIN LET x := 1; SELECT v:loop, :begin, v:case FROM t; DECLARE y INT; BEGIN DELETE FROM a; END; DELETE FROM b; END", "SELECT 1"},
			{"FOR i IN 1 TO 3 LOOP DELETE FROM a; IF (i = 1) THEN CONTINUE; END IF; END LOOP", "WHILE (TRUE) LOOP DELETE FROM a; BREAK; END LOOP", "SELECT 1"},
			{"// c\nCREATE OR REPLACE SECURE PROCEDURE p(begin DATE) RETURNS INT LANGUAGE SQL AS DECLARE x INT; BEGIN SELECT 1; DELETE FROM a; END", "SELECT 1"},
			{"CREATE PROCEDURE p() RETURNS INT LANGUAGE SQL AS $$ BEGIN SELECT 1; DELETE FROM a; END; $$", "SELECT 1"},
			{"CREATE TASK IF NOT EXISTS t SCHEDULE = '1 minute' AS BEGIN SELECT 1; DELETE FROM a; END", "ALTER TASK t MODIFY AS BEGIN DELETE FROM a; END", "ALTER TASK t RESUME", "SELECT 1"},
			{"CREATE ALERT l SCHEDULE = '1 minute' IF (EXISTS (SELECT 1)) THEN BEGIN DELETE FROM a; SELECT 1; END", "SELECT 1"},
			{"WITH p AS PROCEDURE() RETURNS INT LANGUAGE SQL AS BEGIN SELECT 1; DELETE FROM a; END CALL p()", "WITH p AS (SELECT 1) SELECT * FROM p", "SELECT 1"},
			{"BEGIN SELECT start, end FROM a; DELETE FROM a; END", "BEGIN WORK", "BEGIN NAME x", "BEGIN name := 1; DELETE FROM a; END", "SELECT 1"},
			{"BEGIN IF (a) THEN RETURN 1; END IF; END", "DELETE FROM a"},
		},
	} {
		for _, want := range append(own, both...) {
			if got := texts(dialect, strings.Join(want, "; ")); !reflect.DeepEqual(got, want) {
				t.Errorf("%s\ngot  %q\nwant %q", dialect, got, want)
			}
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
		block         bool
		ddl           string
	}{
		{"mssql", "IF 1 = 1 SELECT 'yes' AS y", true, ""},
		{"mssql", "DECLARE @n int = 1; SELECT @n", true, ""},
		{"mssql", "DECLARE @n int; SELECT TOP (1) @n = a FROM t; UPDATE t SET a = @n", true, ""},
		{"mssql", "IF EXISTS (SELECT 1 FROM t) INSERT INTO u SELECT a FROM t UNION ALL SELECT 2", true, ""},
		{"mssql", "DECLARE @n int; DROP TABLE t; SELECT @n", true, "DROP"},
		{"mssql", "SELECT 1 DROP TABLE t", false, "DROP"},
		{"mssql", "SELECT [drop], 'DROP' FROM t", false, ""},
		{"mssql", "DROP TABLE IF EXISTS t", false, "DROP"},
		{"mssql", "BEGIN TRAN", false, ""},
		{"mssql", "CREATE PROC p AS BEGIN SELECT 1; END", false, "CREATE"},
		{"mysql", "IF 1 THEN DROP TABLE t; END IF", true, "DROP"},
		{"mysql", "l: LOOP LEAVE l; END LOOP", true, ""},
		{"mysql", "BEGIN", false, ""},
		{"postgres", "BEGIN; DROP TABLE t", false, ""},
		{"bigquery", "BEGIN SELECT 1; EXECUTE IMMEDIATE 'x'; END", true, "EXECUTE"},
		{"bigquery", "l: LOOP DROP TABLE t; END LOOP", true, "DROP"},
		{"bigquery", "DECLARE x INT64; DELETE FROM t WHERE a = x", true, ""},
		{"bigquery", "RETURN; TRUNCATE TABLE t", true, "TRUNCATE"},
		{"bigquery", "BEGIN TRANSACTION", false, ""},
		{"snowflake", "IF (TRUE) THEN GRANT ROLE a TO USER b; END IF", true, "GRANT"},
		{"snowflake", "WITH p AS PROCEDURE() RETURNS INT AS BEGIN DROP TABLE t; END CALL p()", true, "DROP"},
		{"snowflake", "BEGIN NAME x", false, ""},
		{"snowflake", "SELECT 1", false, ""},
	} {
		if got := Compound(c.dialect, c.stmt); got != c.block || BuriedDDL(c.dialect, c.stmt) != c.ddl {
			t.Errorf("%s %q: compound %v, ddl %q", c.dialect, c.stmt, got, BuriedDDL(c.dialect, c.stmt))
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

// #925: T-SQL needs no ; between statements, so one text can answer with several results.
func TestSeveralReads(t *testing.T) {
	for stmt, want := range map[string]bool{
		"SELECT 1 AS a\nSELECT 2 AS b": true, "WITH q AS (SELECT 1 a) SELECT a FROM q SELECT 2": true,
		"SELECT 1": false, "SELECT 1 UNION ALL SELECT 2 EXCEPT SELECT 3": false, "WITH q AS (SELECT 1 a) SELECT a FROM q": false, "SELECT (SELECT 1), [select], 'SELECT'": false,
	} {
		if got := SeveralReads("mssql", stmt); got != want {
			t.Errorf("%q: %v", stmt, got)
		}
		if _, paged := PageStatement("mssql", stmt, 10, 0); paged == want || CursorStatement("mssql", stmt) == want {
			t.Errorf("%q: paged %v, cursor %v", stmt, paged, !want)
		}
	}
	if SeveralReads("postgres", "SELECT 1 SELECT 2") {
		t.Error("only T-SQL")
	}
	for stmt, want := range map[string]bool{
		"UPDATE t SET a = 1 SELECT 2": true, "SELECT 1": false, "SET @i = 1 UPDATE t SET a = 1 SELECT 2": false, "UPDATE t SET a = 1 SELECT * FROM t FOR JSON AUTO": false, "UPDATE t SET a = 1 OUTPUT inserted.a": false,
	} {
		if got := CountsBesideRows(stmt); got != want {
			t.Errorf("%q: %v", stmt, got)
		}
	}
}
