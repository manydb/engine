package db

import "testing"

var blankRunes = []string{"\u00a0", "\v", "\f", "\u0085", "\u1680", "\u2000", "\u2003", "\u200a", "\u200b", "\u2028", "\u2029", "\u202f", "\u205f", "\u2060", "\u3000", "\ufeff"}

// #932: what a page or a document leaves behind the last ; is no statement.
func TestBlanksAreNoStatement(t *testing.T) {
	if st := Split("postgres", "select 1;\u00a0-- a\u2028b"); len(st) != 1 {
		t.Errorf("a line end only JavaScript knows: %+v", st)
	}
	sql := []string{"postgres", "mysql", "sqlite", "duckdb", "clickhouse", "mssql", "oracle", "cql", "bigquery", "snowflake", "athena", "partiql", "mongo", "influxql", "influxsql", "elasticsearch"}
	for _, d := range append(sql, "redis") {
		for _, b := range blankRunes {
			one := "select 1;" + b
			if d == "redis" {
				one = "GET a\n" + b + "\n"
			}
			texts := []string{one, one + " \n" + b + b, one + "\n/* c" + b + " */" + b}
			if d == "redis" {
				texts = texts[:2]
			}
			for _, text := range texts {
				if st := Split(d, text); len(st) != 1 {
					t.Errorf("%s: %q is %d statements: %+v", d, text, len(st), st)
				}
			}
			if st := Split(d, b+"\n "+b); len(st) != 0 {
				t.Errorf("%s: %q alone: %+v", d, b, st)
			}
			if NothingToRun(d, b) == nil {
				t.Errorf("%s: %q is something to run", d, b)
			}
		}
		if NothingToRun(d, "") == nil || d != "redis" && NothingToRun(d, " /* c */ ;") == nil {
			t.Errorf("%s: nothing is something to run", d)
		}
	}
}

func TestBlanksHideNoStatement(t *testing.T) {
	for _, c := range []struct{ dialect, text string }{
		{"mongo", "// c\u2028db.t.drop()"},    // the line ends there
		{"mysql", "--\u00a0x"},                // no comment to MySQL
		{"mysql", "/*!50000 drop table t */"}, // code to MySQL
		{"postgres", "/* c */\u00a0delete from t"},
		{"mssql", "\u00a0/* c */ delete from t"},
		{"sqlite", "\u200bx"},
		{"elasticsearch", "# c\n\u00a0select 1"},
		{"redis", "\u00a0DEL a"},
		{"mongo", "\u00a0// c\u2028db.t.drop()"},
	} {
		if st := Split(c.dialect, c.text); len(st) != 1 {
			t.Errorf("%s: %q is %d statements", c.dialect, c.text, len(st))
		}
		if NothingToRun(c.dialect, c.text) != nil {
			t.Errorf("%s: %q is not sent", c.dialect, c.text)
		}
	}
}
