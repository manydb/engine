package db

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// T-SQL needs no ; between statements, so what follows a SELECT decides whether the text only reads (#60). Every
// spelling of a hidden DELETE below was seen to empty a table on SQL Server 2022.
func TestReadOnlyTSQL(t *testing.T) {
	for stmt, want := range map[string]bool{
		"SELECT * FROM t\nDELETE FROM t":                                false,
		"SELECT 1 EXEC sp_who":                                          false,
		"SELECT 1\nDROP TABLE t":                                        false,
		"SELECT 1\ntruncate table t":                                    false,
		"SELECT 1 -- note\rDELETE FROM t":                               false,
		"SELECT 1DELETE FROM t":                                         false,
		"SELECT 1eDELETE FROM t":                                        false,
		"SELECT 1\u00a0DELETE FROM t":                                   false,
		"SELECT 1 a\u200bDELETE FROM t":                                 false,
		"SELECT 1 # DELETE FROM t":                                      false,
		"SELECT 'a'DELETE FROM t":                                       false,
		"SELECT [a]DELETE FROM t":                                       false,
		"SHOW 1 DELETE FROM t":                                          false,
		"WITH c AS (SELECT 1 a) SELECT * FROM c EXEC p":                 false,
		"WITH c AS (SELECT 1 a) DELETE FROM c":                          false,
		"WITH c AS (SELECT 1 a) SELECT * INTO x FROM c":                 false,
		"SELECT * FROM t OPTION (MERGE JOIN) MERGE t USING s ON 1 = 1;": false,
		"SELECT 1 SET IDENTITY_INSERT t ON":                             false,
		"SELECT 1 USE other":                                            false,
		"SELECT 1 AS a END CONVERSATION '0'":                            false,
		"SELECT 1 AS a END CONVERSATION @h":                             false,
		"SELECT 1 AS a ADD SIGNATURE TO p BY CERTIFICATE c":             false,
		"SELECT 1 AS a BULK INSERT t FROM 'f'":                          false,
		"SELECT 1 AS a WAITFOR (RECEIVE * FROM q), TIMEOUT 1":           false,
		"SELECT 1 AS a OPEN MASTER KEY DECRYPTION BY PASSWORD = 'x'":    false,
		"SELECT NEXT VALUE FOR s":                                       false,
		"SELECT NEXT VALUE FOR dbo.s AS n FROM t":                       false,
		"SELECT 1; DISABLE TRIGGER x ON t":                              false,
		"SELECT 1; ENABLE TRIGGER x ON t":                               false,
		"SELECT 1; RECEIVE * FROM q":                                    false,
		"SELECT 1; SEND ON CONVERSATION @h":                             false,
		"SELECT 1; MOVE CONVERSATION @h TO @g":                          false,
		"SELECT 1; GET CONVERSATION GROUP @g FROM q":                    false,
		"SELECT conversation, receive, value FROM next":                 true,
		"SELECT * FROM a JOIN b ON conversation = b.id":                 true,
		"SELECT CASE WHEN 1 = 1 THEN 2 END conversation FROM t":         true,
		"SELECT 1 AS receive, 2 AS disable, 3 AS signature, 4 AS send":  true,
		"SELECT 1 BEGIN TRAN":                                           false,

		"SELECT [delete], \"update\", t.[drop] FROM [exec] AS [create]":    true,
		"SELECT 1 AS 'delete', 'EXEC p' x -- DROP TABLE t\nFROM t":         true,
		"SELECT /* DELETE /* nested */ FROM t */ 1":                        true,
		"SELECT @update, @@ROWCOUNT, #drop.a, a#delete FROM #drop":         true,
		"SELECT updated_at, deleted, set_name, 0xDE, 1e-5 FROM inserts":    true,
		"SELECT * FROM a INNER MERGE JOIN b ON a.i = b.i":                  true,
		"SELECT * FROM a OPTION (MERGE JOIN, HASH UNION)":                  true,
		"SELECT * FROM a OPTION (USE HINT ('X'), RECOMPILE)":               true,
		"SELECT * FROM t ORDER BY id OFFSET 5 ROWS FETCH NEXT 5 ROWS ONLY": true,
		"WITH c AS (SELECT 1 a), d AS (SELECT * FROM c) SELECT * FROM d":   true,
		"SELECT naïve, 日本 FROM tablé;":                                     true,
	} {
		if got := IsReadOnly("mssql", stmt); got != want {
			t.Errorf("IsReadOnly(mssql, %q) = %v, want %v", stmt, got, want)
		}
	}
}

// A carriage return alone ends a -- comment for PostgreSQL and SQL Server, but not for MySQL and SQLite.
func TestCarriageReturnEndsComment(t *testing.T) {
	const q = "WITH x AS (-- note\rDELETE FROM t RETURNING 1) SELECT * FROM x"
	if IsReadOnly("postgres", q) {
		t.Error("the DELETE after the carriage return runs on PostgreSQL")
	}
	for d, want := range map[string]int{"postgres": 2, "mssql": 2, "mysql": 1, "sqlite": 1} {
		if got := len(Split(d, "SELECT 1 -- note\r; DELETE FROM t")); got != want {
			t.Errorf("%s: %d statements, want %d", d, got, want)
		}
	}
}

func TestSplitPostgresBodies(t *testing.T) {
	for _, stmts := range [][]string{
		{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT CASE WHEN true THEN 2 END; END", "SELECT 3"},
		{"create or replace procedure p(a int)\nbegin atomic\n  insert into t values (a);\nend", "SELECT 3"},
		{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1 AS end; SELECT x.end FROM x; END", "SELECT 3"},
		{"CREATE RULE r AS ON INSERT TO t DO ALSO (INSERT INTO a VALUES (1); INSERT INTO b VALUES (2))", "SELECT 3"},
		{"CREATE FUNCTION begin(a int) RETURNS int LANGUAGE sql AS 'SELECT 1; SELECT 2'", "SELECT 3"},
		{"CREATE FUNCTION f() RETURNS int LANGUAGE sql RETURN 1", "BEGIN", "CREATE TABLE function_log (a int)", "END"},
		{"SELECT (1", "SELECT 2"}, // a missing parenthesis must not swallow what follows
	} {
		var got []string
		for _, s := range Split("postgres", strings.Join(stmts, "; ")+";") {
			got = append(got, s.Text)
		}
		if !reflect.DeepEqual(got, stmts) {
			t.Errorf("got  %q\nwant %q", got, stmts)
		}
	}
}

// Each ; used to read the routine again from its CREATE: 5,000 inner statements took 8 seconds, now milliseconds (#78).
func TestSplitLongRoutineIsLinear(t *testing.T) {
	for d, wrap := range map[string][2]string{
		"mysql": {"CREATE PROCEDURE p() BEGIN\n", "END;\n"}, "sqlite": {"CREATE TRIGGER p AFTER INSERT ON t BEGIN\n", "END;\n"},
		"oracle": {"CREATE PACKAGE BODY p IS\n", "END;\n/\n"}, "mssql": {"CREATE PROCEDURE p AS BEGIN\n", "END\nGO\n"},
		"postgres": {"CREATE PROCEDURE p() BEGIN ATOMIC\n", "END;\n"}, "cql": {"BEGIN BATCH\n", "APPLY BATCH;\n"},
	} {
		text := wrap[0] + strings.Repeat("  UPDATE t SET a = 1 WHERE id = 5;\n", 20000) + wrap[1] + "SELECT 1"
		start := time.Now()
		if n := len(Split(d, text)); n != 2 {
			t.Errorf("%s: %d statements, want 2", d, n)
		}
		if took := time.Since(start); took > 5*time.Second { // the old way needed over two minutes for this
			t.Errorf("%s: took %v", d, took)
		}
	}
}

func TestParamsSkipHashComments(t *testing.T) {
	for _, c := range []struct {
		dialect, sql string
		want         []string
	}{
		{"mysql", "SELECT 1 # don't :a\n, :id", []string{"id"}},
		{"mariadb", "# it's\nSELECT :id", []string{"id"}},
		{"mysql", "SELECT '#', :id", []string{"id"}},
		{"mysql", "SELECT 5--:id", []string{"id"}}, // no blank after --: two minus signs
		{"mysql", "SELECT 5 -- :id", nil},
		{"postgres", "SELECT a #> '{x}', :id", []string{"id"}}, // an operator there
	} {
		if got := Params(c.sql, "colon", c.dialect); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %q: %v, want %v", c.dialect, c.sql, got, c.want)
		}
	}
}

// SQL Server refuses a MERGE without its ; (#473), and Split takes the last one off.
func TestEndMerge(t *testing.T) {
	const merge = "MERGE m USING s ON m.i = s.i WHEN NOT MATCHED THEN INSERT VALUES (s.i)"
	for script, want := range map[string][]string{
		merge + "; SELECT 1;":                           {merge + "\n;", "SELECT 1"},
		merge + " -- done":                              {merge + " -- done\n;"},
		merge + "; -- done\nGO\nSELECT 2":               {merge + "\n;", "SELECT 2"},
		"WITH c AS (SELECT 1 a) merge m USING c ON 1=1": {"WITH c AS (SELECT 1 a) merge m USING c ON 1=1\n;"},
		"IF 1 = 1 BEGIN " + merge + "; END;":            {"IF 1 = 1 BEGIN " + merge + "; END\n;"},
		"DECLARE @i int = 1; " + merge + " OUTPUT @i;":  {"DECLARE @i int = 1; " + merge + " OUTPUT @i\n;"},
		"CREATE PROCEDURE p AS " + merge + ";\nGO":      {"CREATE PROCEDURE p AS " + merge + ";"},
		"SELECT 'merge', [merge] -- MERGE":              {"SELECT 'merge', [merge] -- MERGE"},
	} {
		var got []string
		for _, s := range Split("mssql", script) {
			got = append(got, EndMerge(s.Text))
			if strings.Contains(strings.ToUpper(s.Text), "MERGE M ") && IsReadOnly("mssql", EndMerge(s.Text)) {
				t.Errorf("a read: %q", s.Text)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q\n got %q\nwant %q", script, got, want)
		}
	}
}

func TestGoCount(t *testing.T) {
	for stmt, want := range map[string]string{
		"SELECT 1 a\nGO 3\nSELECT 2 b":               "GO 3",
		"SELECT 1 a\r\n  go\t20 \r\nSELECT 2":        "go\t20",
		"GO 3":                                       "GO 3",
		"PRINT 'x\nGO 3\n' -- '\nGO 4":               "GO 4",
		"SELECT 'x\nGO 3\n'":                         "",
		"SELECT 1 /*\nGO 3\n*/":                      "",
		"SELECT 1 AS [a\nGO 3\n]":                    "",
		"SELECT 1 -- \n":                             "",
		"SELECT go 3":                                "",
		"SELECT 1 a, 3 AS go\nFROM t WHERE go > \n3": "",
	} {
		if got, ok := GoCount(stmt); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", stmt, got, ok)
		}
	}
	if s := Split("mssql", "SELECT 0\nGO\nSELECT 1 a\nGO 3\nSELECT 2 b"); len(s) != 2 { // what stands before a plain GO still runs
		t.Errorf("%v", s)
	}
}

func TestCountsRows(t *testing.T) {
	for stmt, want := range map[string]bool{
		"PRINT 'insert'": false, "DECLARE @i int = 0; WHILE @i < 3 BEGIN SET @i += 1; PRINT @i END": false, "SET NOCOUNT ON": false, "RAISERROR('update', 10, 1)": false,
		"UPDATE t SET a = 1": true, "IF 1 = 1 delete t": true, "WITH c AS (SELECT 1 a) INSERT t SELECT a FROM c": true, "BEGIN MERGE t USING s ON 1 = 1 WHEN MATCHED THEN DELETE; END": true, "SELECT * INTO b FROM a": true,
	} {
		if got := CountsRows(stmt); got != want {
			t.Errorf("%s: %v", stmt, got)
		}
	}
}
