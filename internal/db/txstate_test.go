package db

import "testing"

func TestTxVerb(t *testing.T) {
	for stmt, want := range map[string]int{
		"begin;": 1, "BEGIN IMMEDIATE": 1, "begin exclusive transaction": 1, "BEGIN DEFERRED": 1, "BEGIN": 1, "  begin transaction isolation level serializable": 1, "start transaction read only": 1,
		"BEGIN WORK": 1, "-- note\nbegin": 1, "begin tran": 1,
		"commit": -1, "COMMIT;": -1, "end": -1, "rollback": -1, "ROLLBACK WORK": -1, "abort": -1, "commit and chain": -1,
		"rollback to savepoint a": 0, "begin\n  select 1;\nend": 0, "select 'begin'": 0, "update t set a = 1": 0, "": 0,
		"start replica": 0,
	} {
		if got := TxVerb("postgres", stmt); got != want {
			t.Errorf("TxVerb(%q) = %d, want %d", stmt, got, want)
		}
	}
	if !TxAfter("postgres", false, []string{"begin", "update t set a=1"}) || TxAfter("postgres", true, []string{"select 1", "rollback"}) {
		t.Error("TxAfter")
	}
}

func TestAutocommitOffOpensATransaction(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          int
	}{
		{"mysql", "SET autocommit=0", 1}, {"mysql", "set session autocommit = OFF", 1}, {"mysql", "SET @@autocommit := 0", 1}, {"mysql", "SET sql_mode = '', autocommit = 0", 1},
		{"mysql", "SET autocommit = 1", -1}, {"mysql", "SET GLOBAL autocommit = 0", 0}, {"mysql", "SET @x = 0", 0}, {"mysql", "SET x = 'autocommit = 0'", 0},
		{"mssql", "SET IMPLICIT_TRANSACTIONS ON", 1}, {"mssql", "SET IMPLICIT_TRANSACTIONS OFF", 0}, {"postgres", "SET autocommit = 0", 0},
	} {
		if got := TxVerb(c.dialect, c.stmt); got != c.want {
			t.Errorf("TxVerb(%s, %q) = %d, want %d", c.dialect, c.stmt, got, c.want)
		}
	}
}

func TestChangesSession(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"mysql", "SET foreign_key_checks = 0", true}, {"mysql", "/*!40101 SET NAMES utf8 */", true}, {"mysql", "LOCK TABLES t WRITE", true}, {"mysql", "CALL p()", true},
		{"mysql", "SELECT @n := 5", true}, {"mysql", "SELECT a INTO @n FROM t", true}, {"mysql", "SELECT GET_LOCK('a', 1)", true}, {"mysql", "CREATE TEMPORARY TABLE x (a int)", true},
		{"mysql", "SELECT @n", false}, {"mysql", "UPDATE t SET a = 1", false}, {"mysql", "SELECT ':= GET_LOCK('", false}, {"mysql", "CREATE TABLE temporary_x (temp int)", false},
		{"mysql", "LOAD DATA INFILE 'f' INTO TABLE t", false}, {"mysql", "SHOW TABLES", false},
		{"postgres", "SET search_path = x", true}, {"postgres", "CREATE TEMP TABLE x AS SELECT 1", true}, {"postgres", "SELECT set_config('a.b', '1', false)", true},
		{"postgres", "UPDATE t SET a = 1", false}, {"postgres", "CREATE TABLE t (temp int)", false}, {"postgres", "EXECUTE p", false},
		{"mssql", "SELECT * INTO #x FROM t", true}, {"mssql", "CREATE TABLE #x (a int)", true}, {"mssql", "SELECT * INTO x FROM t", false},
		{"sqlite", "CREATE TEMP TABLE x (a)", false},
	} {
		if got := ChangesSession(c.dialect, c.stmt); got != c.want {
			t.Errorf("ChangesSession(%s, %q) = %v", c.dialect, c.stmt, got)
		}
	}
	batch := func(text ...string) (out []Stmt) {
		for _, x := range text {
			out = append(out, Stmt{Text: x})
		}
		return out
	}
	for _, c := range []struct {
		stmts []Stmt
		want  bool
	}{
		{batch("SET @a = 1", "SELECT @a"), true}, {batch("SELECT 1", "BEGIN"), true}, {batch("BEGIN"), true},
		{batch("SET @a = 1"), false}, {batch("SELECT 1", "SET @a = 1"), false}, {batch("SELECT 1", "SELECT 2"), false}, {nil, false},
	} {
		if got := OneConnection("mysql", c.stmts); got != c.want {
			t.Errorf("OneConnection(%+v) = %v", c.stmts, got)
		}
	}
}

func TestCopyFromStdin(t *testing.T) {
	for stmt, want := range map[string]bool{
		"COPY t FROM stdin": true, "copy public.t (a, \"from\") FROM STDIN WITH (FORMAT csv)": true, "-- dump\nCOPY t (a) FROM stdin": true,
		"COPY t FROM '/tmp/stdin'": false, "COPY t TO STDOUT": false, "COPY (SELECT * FROM stdin) TO STDOUT": false, "SELECT * FROM stdin": false, "": false,
	} {
		if got := CopyFromStdin(stmt); got != want {
			t.Errorf("CopyFromStdin(%q) = %v", stmt, got)
		}
	}
}

func TestMovesNames(t *testing.T) {
	for stmt, want := range map[string]bool{
		"USE other": true, "SET search_path = x": true, "set local search_path to x": true, "SET SCHEMA 'x'": true, "SET ROLE bob": true, "RESET ALL": true,
		"ALTER SESSION SET CURRENT_SCHEMA = x": true, "SELECT set_config('search_path', 'x', false)": true, "CREATE TEMP TABLE t (a int)": true,
		"create or replace local temporary view t as select 1": true, "SELECT * INTO TEMP t FROM b": true,
		"BEGIN": false, "SET statement_timeout = 5": false, "SET CONSTRAINTS ALL DEFERRED": false, "CREATE TABLE t (temp int)": false, "CREATE TABLE temp (a int)": false,
		"SELECT temp, role FROM t": false, "ALTER TABLE t SET SCHEMA x": false, "SELECT 'USE x'": false, "": false,
	} {
		if got := MovesNames("postgres", stmt); got != want {
			t.Errorf("MovesNames(%q) = %v", stmt, got)
		}
	}
}

// Only a statement that is the verb and nothing else may be answered without sending it.
func TestLoneTxVerb(t *testing.T) {
	for _, d := range []string{"oracle", "mssql"} {
		for stmt, want := range map[string]int{
			"BEGIN": 1, "begin;": 1, "-- c\nBEGIN /* x */ TRANSACTION ;": 1, "BEGIN TRAN": 1, "COMMIT": -1, "commit work;": -1, "ROLLBACK": -1, "rollback tran": -1,
			"BEGIN TRANSACTION\nUPDATE t SET a = 1\nCOMMIT": 0, "BEGIN TRAN t1": 0, "BEGIN UPDATE t SET a = 1 END": 0, "BEGIN TRY SELECT 1 END TRY": 0, "BEGIN NULL; END;": 0,
			"COMMIT TRAN t1": 0, "ROLLBACK TRAN t1": 0, "ROLLBACK TO a": 0, "COMMIT COMMENT 'x'": 0, "COMMIT SELECT 1": 0, "BEGIN;UPDATE t SET a = 1": 0,
			"END": 0, "END;": 0, "END TRY": 0, "ABORT": 0, "SAVE TRANSACTION a": 0, "": 0, "SELECT 'BEGIN'": 0, "'BEGIN'": 0, `"BEGIN"`: 0,
		} {
			if got := LoneTxVerb(d, stmt); got != want {
				t.Errorf("%s %q = %d, want %d", d, stmt, got, want)
			}
		}
	}
	if TxVerb("postgres", "END") != -1 || TxVerb("mssql", "END") != 0 {
		t.Error("END ends a transaction on PostgreSQL and a block on SQL Server")
	}
	got := Split("oracle", "BEGIN;\nUPDATE t SET a = 1;\nCOMMIT;\nBEGIN NULL; END;\n/\nBEGIN\n  p; END;")
	if len(got) != 5 || got[0].Text != "BEGIN" || got[3].Text != "BEGIN NULL; END;" {
		t.Errorf("%+v", got)
	}
}

func TestTxAfterStatementsThatCommit(t *testing.T) {
	for _, c := range []struct {
		stmts []string
		want  bool
	}{
		{[]string{"BEGIN", "ALTER TABLE t ADD c int"}, false},
		{[]string{"BEGIN", "TRUNCATE t"}, false},
		{[]string{"BEGIN", "DROP TEMPORARY TABLE t"}, true},
		{[]string{"BEGIN", "DROP PREPARE s"}, true},
		{[]string{"BEGIN", "ANALYZE TABLE t"}, false},
		{[]string{"BEGIN", "SET @a = 1"}, true},
		{[]string{"SET autocommit = 0", "CREATE TABLE t (a int)"}, false},
		{[]string{"SET autocommit = 0", "CREATE TABLE t (a int)", "INSERT INTO t VALUES (1)"}, true},
		{[]string{"SET autocommit = 0", "INSERT INTO t VALUES (1)", "SET autocommit = 1", "INSERT INTO t VALUES (1)"}, false},
	} {
		if got := TxAfter("mysql", false, c.stmts); got != c.want {
			t.Errorf("%q: %v", c.stmts, got)
		}
	}
	if !TxAfter("postgres", false, []string{"BEGIN", "ALTER TABLE t ADD c int"}) {
		t.Error("PostgreSQL keeps DDL in the transaction")
	}
}
