package db

import (
	"embed"
	"strings"
	"testing"
)

//go:embed testdata/classify/*.txt
var classifyLists embed.FS

// The two sides of the read-only check, held together: what each engine's list calls a read has to pass on a read-only
// connection and in the MCP server's read tool, what it calls a write must not. A line is a statement, or several; ⏎
// stands for a line feed and ␍ for a carriage return. "side effects" are reads by their form that call something the read
// tool refuses by name.
func TestReadAndWriteLists(t *testing.T) {
	lexers := map[string][]string{"cockroach": {"postgres", "postgres+" + LexCockroach}, "mysql": {"mysql", "mysql+" + LexPlain, "mysql+" + LexAnsi}}
	files, err := classifyLists.ReadDir("testdata/classify")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		name := strings.TrimSuffix(f.Name(), ".txt")
		text, err := classifyLists.ReadFile("testdata/classify/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		of := lexers[name]
		if of == nil {
			of = []string{name}
		}
		section, count := "", map[string]int{}
		for _, line := range strings.Split(strings.ReplaceAll(string(text), "\r\n", "\n"), "\n") {
			if s, ok := strings.CutPrefix(line, "== "); ok {
				section = s
				continue
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			count[section]++
			stmt := strings.NewReplacer("⏎", "\n", "␍", "\r").Replace(line)
			for _, lexer := range of {
				read := true
				for _, st := range Split(lexer, stmt) {
					read = read && IsReadOnly(lexer, st.Text)
				}
				fn := SideEffect(lexer, stmt)
				switch section {
				case "reads":
					if !read || fn != "" {
						t.Errorf("%s: a read is refused (read %v, function %q): %s", lexer, read, fn, line)
					}
				case "writes":
					if read {
						t.Errorf("%s: a write passes: %s", lexer, line)
					}
				case "side effects":
					if fn == "" {
						t.Errorf("%s: no function found: %s", lexer, line)
					}
				default:
					t.Fatalf("%s: section %q", f.Name(), section)
				}
			}
		}
		if count["reads"] == 0 || count["writes"] == 0 {
			t.Errorf("%s: %v", name, count)
		}
	}
}

// A name that is also a verb is passed over, the verb itself never: every write below, with every such name in every place
// in front of it (§), stays a write.
func TestNamesHideNoWrite(t *testing.T) {
	names := []string{"a", "t", "from", "or", "by", "order", "partition", "select", "with", "into", "distinct", "recursive", "materialized", "set", "using"}
	for w := range writeWords {
		names = append(names, w, strings.ToLower(w))
	}
	before := []string{"WITH § AS (SELECT 1) ", "WITH a AS (SELECT 1 AS §) ", "WITH a AS (SELECT 1), § (§) AS (SELECT § FROM § ORDER BY §) ", "WITH a AS (SELECT 1), ", "WITH a AS (SELECT a.§) ",
		"WITH RECURSIVE § AS (SELECT 1 §) SEARCH DEPTH FIRST BY § SET § ", "WITH § AS NOT MATERIALIZED (SELECT 1) CYCLE §, § SET § USING § ", "WITH 1 AS § ", "WITH 1 AS §, (SELECT §) AS § ",
		"EXPLAIN ANALYZE WITH § AS (SELECT §, 1 AS §) ", "WITH § AS (SELECT 1) (", "WITH a AS (SELECT 1 AS §) SELECT § FROM (", "WITH a AS (SELECT §), § AS (", "WITH § AS (SELECT * FROM § WHERE § = 1), a AS MATERIALIZED (("}
	writes := []string{"INSERT INTO § VALUES (1)", "INSERT § VALUES (1)", "INSERT OR IGNORE INTO § VALUES (1)", "REPLACE § VALUES (1)", "UPDATE § SET § = 1", "UPDATE OR IGNORE t SET § = §", "UPDATE .t SET § = 1",
		"DELETE FROM §", "DELETE § WHERE § = 1", "MERGE INTO § USING § ON true WHEN MATCHED THEN DELETE", "MERGE § USING a ON 1 = 1 WHEN MATCHED THEN DELETE", "TRUNCATE §", "TRUNCATE TABLE §", "DROP TABLE §",
		"CREATE TABLE § AS SELECT 1 AS §", "ALTER TABLE § DROP COLUMN §", "COPY § FROM 'x'", "COPY (SELECT §) TO 'x'", "CALL §()", "GRANT § TO §", "EXECUTE §", "SELECT § INTO x FROM §", "SELECT §, § INTO x"}
	for _, d := range []string{"postgres", "mysql", "sqlite", "duckdb", "clickhouse", "oracle", "snowflake", "bigquery", "athena", "influxsql", "elasticsearch"} {
		for _, name := range names {
			for _, b := range before {
				for _, w := range writes {
					if s := strings.ReplaceAll(b+w, "§", name); IsReadOnly(d, s) {
						t.Errorf("%s: a write passes: %s", d, s)
					}
				}
			}
		}
	}
}
