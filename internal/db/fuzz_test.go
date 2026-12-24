package db

import (
	"strings"
	"testing"
	"unicode"
)

// bare drops terminators and the blanks Split trims but scan keeps.
func bare(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ';' { // a blank, not nothing: deleting it could join "/*" and "*/" around it into a comment the text never had
			return ' '
		}
		if unicode.IsSpace(r) && !strings.ContainsRune(" \t\n\r", r) { // likewise a blank: "/**\f/" must not become "/**/"
			return ' '
		}
		return r
	}, s)
}

var fuzzDialects = []string{"postgres", "mysql", "clickhouse", "mongo", "redis", "sqlite", "duckdb", "mssql", "oracle", "snowflake", "bigquery", "athena", "elasticsearch", "influxql", "influxsql"}

// bareFor is bare for a dialect: a line holding only the batch terminator (/ on Oracle, GO on SQL Server) is a
// terminator too, not code.
func bareFor(dialect, s string) string {
	if dialect == "oracle" || dialect == "mssql" {
		lines := strings.Split(s, "\n")
		for i, l := range lines {
			if t := strings.TrimSpace(l); dialect == "oracle" && t == "/" || dialect == "mssql" && strings.EqualFold(t, "GO") {
				lines[i] = ""
			}
		}
		s = strings.Join(lines, "\n")
	}
	return bare(s)
}

// lostCode reports code in what Split left out. The comments of Elasticsearch requests (# and // too, as in Kibana's
// console) are not those of its SQL, which hasCode knows.
func lostCode(dialect, s string) bool {
	s = bareFor(dialect, s)
	if dialect == "elasticsearch" {
		return esSkip(s, 0) < len(s)
	}
	return hasCode(dialect, s)
}

func FuzzSplit(f *testing.F) {
	for _, s := range []string{"select 1; select 2", "DELIMITER $$\nbegin a; end$$\nDELIMITER ;\nselect 1;", "select $a$;$a$; -- c\nselect 'x;'", "/* ; */ a;b",
		"CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT CASE WHEN 1 THEN 2 END; UPDATE a SET x = 1; END; SELECT 1", "BEGIN\n  p; q;\nEND;\n/\nSELECT q'[a;b']' FROM dual;\n/\n",
		"CREATE PROC p AS BEGIN SELECT 1; END\nGO\nSELECT [a;]]b] /* /* nested */ ; */;\ngo\n", `select '''a;'b''', """c;""" # x;` + "\n" + `from t; select r'\';'`, "select $$ a;b $$ // c;\n; select 'a\\';b'",
		"l: BEGIN SELECT 1; IF a THEN RETURN; END IF; END l; SELECT 1", "DECLARE x INT; BEGIN FOR i IN 1 TO 3 LOOP SELECT CASE WHEN 1 THEN 2 END; END LOOP; END; CREATE TASK t AS BEGIN SELECT 1; END",
		"#0", "# a; b\nGET /_search\n{}\n// c\nselect 1; # d"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		for _, d := range fuzzDialects {
			custom := d == "mysql" && strings.Contains(strings.ToUpper(text), "DELIMITER")
			end := 0
			for _, s := range Split(d, text) {
				if s.Start < end || s.End < s.Start || s.End > len(text) || text[s.Start:s.End] != s.Text {
					t.Fatalf("%s: bad statement %+v in %q", d, s, text)
				}
				// Whatever lies between statements must be whitespace, terminators or comments, never code.
				if gap := text[end:s.Start]; !custom && d != "redis" && lostCode(d, gap) {
					t.Fatalf("%s: lost code %q in %q", d, gap, text)
				}
				end = s.End
			}
			if tail := text[end:]; !custom && d != "redis" && lostCode(d, tail) {
				t.Fatalf("%s: lost code %q in %q", d, tail, text)
			}
		}
	})
}

func FuzzIsReadOnly(f *testing.F) {
	for _, s := range []string{"select 1", "delete from t", "/*! drop table t */", "with a as (select 1) select * from a", "db.a.find({})"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, stmt string) {
		for _, d := range fuzzDialects {
			IsReadOnly(d, stmt)
		}
	})
}
