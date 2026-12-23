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
	checkReads(t, "mysql", []readCase{{"EXPLAIN ANALYZE FORMAT=TREE SELECT 1", true}, {"EXPLAIN ANALYZE FORMAT=TREE DELETE FROM t", false}, {"EXPLAIN FORMAT=JSON UPDATE t SET a = 1", true}})
}

// Whatever a CockroachDB session is asked, its own reading never makes a read of what PostgreSQL's calls a write.
func TestCockroachReadingOnlyAdds(t *testing.T) {
	for _, s := range []string{`SELECT b'\' INTO t -- '`, "SELECT 1 -- \r INTO t", "DELETE FROM t -- b'\r"} {
		if len(readings("postgres", s)) != 2 || IsReadOnly("postgres", s) {
			t.Errorf("%q: %v", s, strings.Join(readings("postgres", s), " "))
		}
	}
}
