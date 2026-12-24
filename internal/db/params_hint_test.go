package db

import (
	"strings"
	"testing"
)

// The messages are those of the servers, taken from runs of the statements.
func TestParamsHint(t *testing.T) {
	mysql := func(near string) string {
		return "query: Error 1064 (42000): You have an error in your SQL syntax; check the manual that corresponds to your MySQL server version for the right syntax to use near '" + near + "' at line 1"
	}
	house := func(at, token, rest string) string {
		return "query: code: 62, message: Syntax error: failed at position " + at + " ('" + token + "'): " + rest + ". Expected one of: ALL, DISTINCT ON"
	}
	const colon, question = "query_params = true asks", `query_params = true and param_format = "question" ask`
	for _, c := range []struct{ dialect, stmt, msg, param, set string }{
		{"postgres", "select :a", `ERROR: syntax error at or near ":" (SQLSTATE 42601) at line 1, column 8`, ":a", colon},
		{"postgres", "select 'é',\n 'ü', :größe from t", `ERROR: syntax error at or near ":" (SQLSTATE 42601) at line 2, column 7`, ":größe", colon},
		{"postgres", "select ?", `ERROR: syntax error at end of input (SQLSTATE 42601) at line 1, column 9`, "?", question},
		{"postgres", "select 1 where 1 = ? and 2 = 2", `ERROR: syntax error at or near "and" (SQLSTATE 42601) at line 1, column 22`, "?", question},
		{"postgres", "select $a", `ERROR: syntax error at or near "$" (SQLSTATE 42601) at line 1, column 8`, "$a", `param_format = "dollar" ask`},
		{"postgres", "select $1", `ERROR: bind message supplies 0 parameters, but prepared statement "" requires 1 (SQLSTATE 08P01)`, "", ""},
		{"postgres", "select * frm t where a = :a", `ERROR: syntax error at or near "frm" (SQLSTATE 42601) at line 1, column 10`, "", ""},
		{"postgres", "select a[1:2] from t", `ERROR: relation "t" does not exist (SQLSTATE 42P01) at line 1, column 20`, "", ""},
		{"postgres", "select j ? 'a' frm t", `ERROR: syntax error at or near "t" (SQLSTATE 42601) at line 1, column 20`, "", ""},
		{"mysql", "select 1 where 1 = :a and 2 = 2", mysql(":a and 2 = 2"), ":a", colon},
		{"mysql", "select ?", mysql("?"), "?", question},
		{"mysql", "select ${a}", mysql("{a}"), "${a}", `param_format = "brace" ask`},
		{"mysql", "select * frm t where a = :a", mysql("frm t where a = :a"), "", ""},
		{"mysql", "select @a @b", mysql("@b"), "", ""}, // variables of its own
		{"mysql", "select '12:30'::time", mysql("::time"), "", ""},
		{"sqlite", "select :a", `missing named argument "a"`, ":a", colon},
		{"sqlite", "select ?", `missing argument with index 1`, "?", question},
		{"sqlite", "select ${a}", `SQL logic error: unrecognized token: "$" (1)`, "${a}", `param_format = "brace" ask`},
		{"sqlite", "select * from nosuch where a = :a", `SQL logic error: no such table: nosuch (1)`, "", ""},
		{"sqlite", "select '12:30'::time", `SQL logic error: unrecognized token: ":" (1)`, "", ""},
		{"duckdb", "select :a", "Parser Error: syntax error at or near \":\"\n\nLINE 1: SELECT * FROM (select :a\n", ":a", colon},
		{"duckdb", "select ?", "Prepared statement parameters cannot be used directly\nTo use", "?", question},
		{"clickhouse", "select 'é', :a", house("14", ":", ":a"), ":a", colon},
		{"clickhouse", "select ?", house("8", "?", "?"), "?", question},
		{"clickhouse", "select $a", "query: code: 47, message: Unknown expression identifier '$a' in scope SELECT `$a`", "$a", `param_format = "dollar" ask`},
		{"clickhouse", "select * frm t where a = :a", house("14", "t", "t where a = :a"), "", ""},
		{"mssql", "select @a", `mssql: Must declare the scalar variable "@a".`, "@a", `param_format = "at" ask`},
		{"mssql", "exec p @a = 1", `mssql: '@a' is not a parameter for procedure p.`, "", ""},
		{"mongo", "db.a.find({x: :v})", `unexpected ":"`, "", ""},
	} {
		got := ParamsHint(c.dialect, c.stmt, c.msg, "colon", false, func() string { return "C-d M-v" })
		if c.param == "" {
			if got != "" {
				t.Errorf("%s: %s: %q", c.dialect, c.stmt, got)
			}
			continue
		}
		if !strings.HasPrefix(got, c.param+" was sent as it is written. C-d M-v asks for its value") || !strings.Contains(got, c.set+" on every run.") {
			t.Errorf("%s: %s: %q", c.dialect, c.stmt, got)
		}
	}
	// with query_params on only the format is missing; without a key the action is named
	got := ParamsHint("sqlite", "select ?", "missing argument with index 1", "colon", true, func() string { return "" })
	if want := `? was sent as it is written. The action "variables" asks for its value and runs the statement with it; [editor] param_format = "question" asks on every run.`; got != want {
		t.Errorf("%q", got)
	}
}
