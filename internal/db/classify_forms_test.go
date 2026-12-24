package db

import (
	"strings"
	"testing"
)

type readCase struct {
	stmt string
	read bool
}

func checkReads(t *testing.T, dialect string, cases []readCase) {
	t.Helper()
	for _, c := range cases {
		if got := IsReadOnly(dialect, c.stmt); got != c.read {
			t.Errorf("IsReadOnly(%s, %q) = %v, want %v", dialect, c.stmt, got, c.read)
		}
	}
}

// The forms in which CockroachDB runs a write, tried on the server, and the reads next to them.
func TestReadOnlyCockroachForms(t *testing.T) {
	checkReads(t, "postgres", []readCase{
		// statement sources
		{"TABLE [DELETE FROM t WHERE id = 8 RETURNING id]", false},
		{"SELECT * FROM (TABLE [DELETE FROM t RETURNING id])", false},
		{"SELECT * FROM ([DELETE FROM t WHERE id = 1 RETURNING id] CROSS JOIN (VALUES (1)) v)", false},
		{"SELECT * FROM a, [UPSERT INTO t VALUES (1) RETURNING id]", false},
		{"SELECT * FROM a JOIN /* x */ [INSERT INTO t VALUES (1) RETURNING id] ON true", false},
		{"SELECT * FROM [EXPLAIN ANALYZE SELECT 1]", false},
		{"TABLE [SHOW TABLES]", true},
		{"SELECT * FROM ([SHOW TABLES] CROSS JOIN (VALUES (1)) v)", true},
		{"SELECT * FROM [EXPLAIN DELETE FROM t]", true},
		{"SELECT a[1], (b)[2:3], ARRAY[[1], ARRAY[2]], ('{1}'::int[])[1] FROM t", true},
		// strings and comments
		{`WITH c AS (SELECT b'\'' a) DELETE FROM t WHERE v = 'v7'`, false},
		{"WITH c AS (SELECT b'a'\n'\\'' a) DELETE FROM t WHERE v = 'v7'", false},
		{`SELECT b'\'' INTO t -- '`, false},
		{`SELECT b'\''; DELETE FROM t -- '`, false},
		{`SELECT b'\' INTO t -- '`, false}, // the other way round: a plain string to PostgreSQL
		{`SELECT b'it\'s', x'00', B'01', e'\''`, true},
		{`SELECT ab'\' INTO t -- '`, false}, // no b'...': the end of a name
		{"WITH c AS (SELECT 1 a) -- \r ' \n DELETE FROM t WHERE v = 'v7' -- '", false},
		{"SELECT 1 -- \r INTO t", false},
		{"SELECT 1 -- it's\r\nFROM t", true},
		{"SELECT $a$'$a$ INTO t -- '", false},
		{"SELECT 1 /* /* */ ' */ INTO t -- '", false},
		// a CTE holds any statement that answers with rows
		{"WITH c AS (RESTORE TABLE t FROM LATEST IN 'nodelocal://1/b') SELECT 1", false},
		{"WITH a AS (SELECT 1), c (x) AS NOT MATERIALIZED ((RESTORE TABLE t FROM LATEST IN 'b')) SELECT 1", false},
		{"WITH c AS (EXPORT INTO CSV 'nodelocal://1/b' FROM TABLE t) SELECT 1", false},
		{"WITH c AS (SET CLUSTER SETTING a.b = 1) SELECT 1", false},
		{"WITH show AS (RESTORE TABLE t FROM LATEST IN 'nodelocal://1/b') SELECT 1", false},
		{"WITH c AS (SHOW JOBS) SELECT 1 FROM c", true},
		{"WITH c AS (SELECT 1) SELECT * FROM json_to_record('{}') AS (a int)", true},
		{"WITH RECURSIVE c (n) AS MATERIALIZED (VALUES (1) UNION ALL SELECT n + 1 FROM c) SELECT CAST(n AS text) FROM c WINDOW w AS (PARTITION BY n)", true},
		{"WITH c AS (((SELECT 1))) (SELECT * FROM c)", true},
	})
	if SideEffect("postgres", `SELECT b'\'', dblink('x') -- '`) == "" || EscapesReadOnly("postgres", "SELECT 1 -- \r '\n, dblink('x') -- '") == "" {
		t.Error("a function behind a CockroachDB string or comment is not found")
	}
}

// EXPLAIN ANALYZE runs what it explains, so only what reads by its first word is a read.
func TestReadOnlyExplain(t *testing.T) {
	for _, d := range []string{"postgres", "duckdb"} {
		checkReads(t, d, []readCase{
			{"EXPLAIN ANALYZE CANCEL QUERY 'x'", false},
			{"EXPLAIN ANALYZE (PLAN) PAUSE JOB 1", false},
			{"EXPLAIN ANALYZE SET CLUSTER SETTING a.b = 1", false},
			{"EXPLAIN ANALYZE RESTORE FROM LATEST IN 'x'", false},
			{"EXPLAIN ANALYZE CHECKPOINT", false},
			{"EXPLAIN ANALYSE VERBOSE REFRESH MATERIALIZED VIEW v", false},
			{"EXPLAIN (ANALYZE, FORMAT 'json') EXECUTE p", false},
			{`EXPLAIN ("analyze") DELETE FROM t`, false},
			{`EXPLAIN (COSTS off, "analyze" true) (REFRESH MATERIALIZED VIEW v)`, false},
			{"EXPLAIN ANALYZE (DELETE FROM t)", false},
			{"EXPLAIN ANALYZE", false},
			{"EXPLAIN ANALYZE SELECT 1", true},
			{"EXPLAIN (ANALYZE, BUFFERS) (SELECT 1)", true},
			{`EXPLAIN ("analyze") SELECT 1`, true},
			{"EXPLAIN ANALYZE (DEBUG) WITH a AS (SELECT 1) TABLE a", true},
			{"EXPLAIN ANALYZE SHOW TABLES", true},
			{"EXPLAIN ANALYZE FROM t", true},
			{"EXPLAIN DELETE FROM t", true},
			{"EXPLAIN (VERBOSE) DELETE FROM t", true},
			{"EXPLAIN PAUSE JOB 1", true},
			{"EXPLAIN SELECT analyze FROM t", true},
		})
	}
	checkReads(t, "mysql", []readCase{{"EXPLAIN ANALYZE FORMAT=TREE SELECT 1", true}, {"DESC ANALYZE FORMAT=TREE DELETE FROM t", false}, {"DESCRIBE ANALYZE SELECT 1", true}, {"DESC t", true}, {"DESCRIBE UPDATE t SET a = 1", true}, {"EXPLAIN ANALYZE FORMAT=TREE DELETE FROM t", false}, {"EXPLAIN FORMAT=JSON UPDATE t SET a = 1", true}})
}

// Whatever a CockroachDB session is asked, its own reading never makes a read of what PostgreSQL's calls a write.
func TestCockroachReadingOnlyAdds(t *testing.T) {
	for _, s := range []string{`SELECT b'\' INTO t -- '`, "SELECT 1 -- \r INTO t", "DELETE FROM t -- b'\r"} {
		if len(readings("postgres", s)) < 2 || IsReadOnly("postgres", s) {
			t.Errorf("%q: %v", s, readings("postgres", s))
		}
	}
}

// Which versioned comments a server runs is not known here, so a statement is a read only when it is one with and
// without each of them. All of these were tried on MySQL 8.4 and MariaDB 11.4.
func TestReadOnlyMySQLComments(t *testing.T) {
	for _, d := range []string{"mysql", "mysql+plain", "mysql+ansi"} {
		checkReads(t, d, []readCase{
			{"WITH c AS (SELECT 1 a) /*!99999 ' */ DELETE FROM t WHERE v='a'", false},
			{"WITH c AS (SELECT 1 a) /*M!999999 ' */ DELETE FROM t WHERE v='a'", false},
			{"WITH c AS (SELECT 1 a) /*!99999 /* ' */ ' */ DELETE FROM t WHERE v='a'", false},
			{"/*!50000 WITH c AS (SELECT 1 a) /*!99999 ' */ DELETE FROM t WHERE v='a' */", false},
			{"/*!99999 SELECT */ /*!50000 DELETE FROM t WHERE v='a' */", false},
			{"/*!99999 SELECT */ /*!50000 FLUSH TABLES */", false},
			{"/*!99999 SELECT 1 */ DROP TABLE t", false},
			{"SELECT 1 /*!99999 ' */ INTO OUTFILE '/tmp/x' -- '", false},
			{"SELECT 1 /*!99999 # */ INTO OUTFILE '/tmp/x'", false},
			{"SELECT 1 /*!99999 -- */ INTO OUTFILE '/tmp/x'", false},
			{"SELECT 1 /*!99999 ` */ INTO OUTFILE '/tmp/x' -- `", false},
			{"SELECT 1 /*!50000 INTO OUTFILE '/tmp/x' */", false},
			{"SELECT 1 /*! INTO @x */", false},
			{"SELECT 1 /*M!100100 INTO @x */", false},
			{"SELECT 1 /*M!100100 /* */ , 2 */", false},                                                         // where it ends differs between the two
			{"SELECT 1 /*!50001 , 1 */ /*!50002 , 1 */ /*!50003 , 1 */ /*!50004 , 1 */ /*!50005 , 1 */", false}, // too many to try
			{"SELECT /*!40001 SQL_NO_CACHE */ * FROM t /*!50100 WHERE a = 'it''s' */", true},
			{"/*!50000 SELECT */ /*!50000 1 */", true},
			{"SELECT '/*!99999 ', 1 -- INTO", true},
			{"SELECT 1 /* it's /*!99999 */", true},
			{"SELECT 1 /*! , 2 */", true},
			// -- and what follows it
			{"WITH c AS (SELECT 1 a) --\f'\nDELETE FROM t WHERE v='a'", false},
			{"WITH c AS (SELECT 1 a) --\v'\nDELETE FROM t WHERE v='a'", false},
			{"WITH c AS (SELECT 1 a) --\x01'\nDELETE FROM t WHERE v='a'", false},
			{"WITH c AS (SELECT 1 a) --\x7f'\nDELETE FROM t WHERE v='a'", false},
			{"SELECT 5--3 INTO @x", false},
			{"SELECT 1 --\x01 a", false},
			{"SELECT 5--/*!50000 3, */ 1 INTO @x", false},
			{"SELECT 1 /*!99999 a", false},
			{"SELECT NEXTVAL\v(s)", false},
			{"SELECT NEXTVAL\f/* x */(s)", false},
			// other literals
			{"SELECT x'00', b'01', 0x27, N'a', _utf8mb4'b' FROM t", true},
		})
	}
	checkReads(t, "mysql", []readCase{{`WITH c AS (SELECT N'\'' a) DELETE FROM t`, false}, {`SELECT N'\' INTO @x -- '`, true}, {`SELECT 1 /*!99999 '\' */ INTO @x -- '`, false}})
}

func TestSideEffectMySQLComments(t *testing.T) {
	for _, s := range []string{
		"SELECT LENGTH( /*!99999 ' */ LOAD_FILE('/etc/passwd')) -- '",
		"SELECT 1 /*M!999999 ' */ INTO OUTFILE '/tmp/x' -- '",
		"SELECT 1 /*!50000 INTO */ DUMPFILE '/tmp/x'",
		"SELECT 1 --\x7f'\n INTO OUTFILE '/tmp/x' -- '",
		"SELECT 5--/*!50000 3 */ INTO OUTFILE '/tmp/x'",
		"SELECT 1 INTO /* x */\nOUTFILE '/tmp/x'",
	} {
		if SideEffect("mysql", s) == "" {
			t.Errorf("SideEffect(%q): not found", s)
		}
		if fn := EscapesReadOnly("mysql", s); (fn == "") != strings.Contains(s, "LOAD_FILE") { // reading a file changes nothing
			t.Errorf("EscapesReadOnly(%q) = %q", s, fn)
		}
	}
	for _, s := range []string{"SELECT SLEEP\v(1)", "SELECT SLEEP\u00a0(1)", "SELECT `sleep` (1)", "SELECT SLEEP/*!50000 (*/1)"} {
		if got := SideEffect("mysql", s); got != "sleep" {
			t.Errorf("SideEffect(%q) = %q", s, got)
		}
	}
	for _, s := range []string{"SELECT /*!40001 SQL_NO_CACHE */ 'into outfile' FROM t", "SELECT sys_exec FROM t", "SELECT 1 /* INTO OUTFILE */"} {
		if a, b := SideEffect("mysql", s), EscapesReadOnly("mysql", s); b != "" || a != "" {
			t.Errorf("%q: %q %q", s, a, b)
		}
	}
	if got := EscapesReadOnly("mysql", "1=1) INTO  OUTFILE '/tmp/x' -- "); got != "into outfile" { // a condition typed in the filter bar
		t.Errorf("%q", got)
	}
}

// Which character ends a line comment differs between the servers, and where it is not known both ways have to be a read.
func TestReadOnlyLineEnds(t *testing.T) {
	for _, d := range fuzzDialects {
		if d == "mongo" || d == "redis" { // JavaScript has its own rules, and Redis has no comments
			continue
		}
		write := "DROP TABLE t"
		for _, end := range []string{"\r", "\u2028", "\u2029", "\u0085", "\v", "\f"} {
			for _, s := range []string{
				"-- " + end + write + " /*\nSELECT 1 */",
				"SELECT 1 -- a" + end + "; " + write,
				"-- a" + end + "SELECT 1 -- b\n" + end + "; " + write,
				"-- " + end + "SELECT ' \n " + write + " -- '",
			} {
				ro := true
				for _, st := range Split(d, s) {
					ro = ro && IsReadOnly(d, st.Text)
				}
				if ro {
					t.Errorf("%s: %q passes as a read", d, s)
				}
			}
		}
		for _, s := range []string{"-- a\r\nSELECT 1 -- b\r\n", "-- a\rSELECT 1", "SELECT 'a\rb' -- it's\r\n"} {
			if d == "influxql" && strings.Contains(s, "'a") { // a string may hold no line end there
				continue
			}
			if !IsReadOnly(d, s) {
				t.Errorf("%s: %q is no read any more", d, s)
			}
		}
	}
	for _, c := range [][2]string{{"cql", "// \rTRUNCATE t /*\nSELECT */"}, {"bigquery", "# \rDELETE FROM t WHERE true /*\nSELECT */"}, {"snowflake", "// \rDROP TABLE t /*\nSELECT */"}} {
		if IsReadOnly(c[0], c[1]) {
			t.Errorf("%s: %q passes as a read", c[0], c[1])
		}
	}
	for _, d := range []string{"cql", "bigquery"} {
		if got := Split(d, "SELECT 1 -- a\r; SELECT 2"); len(got) != 2 {
			t.Errorf("%s: %+v", d, got)
		}
	}
	for _, c := range [][2]string{{"postgres", "SELECT 1 -- \u2028'\n, dblink('x') -- '"}, {"mysql", "SELECT 1 -- \r'\n, sys_exec('x') -- '"}, {"snowflake", "SELECT 1 // it's\n, SYSTEM$ABORT_SESSION(1) -- '"}} {
		if SideEffect(c[0], c[1]) == "" {
			t.Errorf("%s: %q: not found", c[0], c[1])
		}
	}
	if got := mustBind("SELECT 1 -- a\r, :v", "colon", map[string]string{"v": "7"}, "cql"); got != "SELECT 1 -- a\r, 7" {
		t.Errorf("%q", got)
	}
}
