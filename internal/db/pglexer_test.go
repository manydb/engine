package db

import (
	"context"
	"slices"
	"testing"
)

// What PostgreSQL runs has to be code to the checks too: each statement calls dblink_exec outside every string and comment.
func TestPostgresCodeIsNotTakenForText(t *testing.T) {
	for name, sql := range map[string]string{
		"a $ inside a name":                "SELECT 1 AS a$$b$, dblink_exec('x', 'y')",
		"a name with a $ before a string":  `SELECT a$E'x\', dblink_exec('x', 'y') -- '`,
		"a name with a letter beyond a-z":  `SELECT éE'x\', dblink_exec('x', 'y') -- '`,
		"a string that goes on":            "SELECT E'a'\n'\\' ' || dblink_exec('x', 'y') || ' '",
		"a string that goes on, a comment": "SELECT E'a' -- c\n -- d\r'\\' ' || dblink_exec('x', 'y') || ' '",
		"a backtick":                       "SELECT 1 ` dblink_exec('x', 'y') ` 2",
		"a backtick before a quote":        "SELECT '`', dblink_exec('x', 'y'), '`'",
		"a vertical tab":                   "SELECT dblink_exec\v('x', 'y')",
		"nested comments":                  "SELECT /* /* */ ' */ dblink_exec('x', 'y') -- '",
		"a tag beyond a-z":                 "SELECT $é$ ' $é$, dblink_exec('x', 'y') -- '",
	} {
		if SideEffect("postgres", sql) == "" || EscapesReadOnly("postgres", sql) == "" {
			t.Errorf("%s: not seen in %q", name, sql)
		}
	}
	for name, sql := range map[string]string{
		"a string":              "SELECT '` dblink_exec(1) `'",
		"a comment":             "SELECT 1 /* ` /* dblink_exec(1) */ ` dblink_exec(1) */ -- ` dblink_exec(1)",
		"a dollar string":       "SELECT $a$ ` dblink_exec(1) $b$ $a$",
		"a string that goes on": "SELECT 'a'\n'dblink_exec(1)'",
		"an escaped quote":      `SELECT E'\' dblink_exec(1)'`,
	} {
		if got := SideEffect("postgres", sql); got != "" {
			t.Errorf("%s: %q in %q", name, got, sql)
		}
	}
	if got := strip("mysql", "SELECT `a ; b` FROM t", func(s string) string { return "<" + s + ">" }, nil); got != "SELECT  <a ; b>  FROM t" {
		t.Errorf("a backtick quotes a name on MySQL: %q", got)
	}
}

// The splitter and the classifier read the same rules.
func TestPostgresSplitAndClassifyReadTheSameText(t *testing.T) {
	for name, sql := range map[string]string{
		"a backtick":            "SELECT 1 ` 2; DELETE FROM t; SELECT 1 ` 2",
		"a string that goes on": "SELECT E'a'\n'\\' '; DELETE FROM t; SELECT ' '",
		"a tag beyond a-z":      "SELECT $é$ ' $é$; DELETE FROM t; SELECT ' '",
		"a name with a $":       "SELECT 1 a$$b$; DELETE FROM t; SELECT 1 a$$b$",
		"a type with a $":       `SELECT a$E'x\'; DELETE FROM t; SELECT ' '`,
	} {
		if got := Split("postgres", sql); len(got) != 3 {
			t.Errorf("%s: %d statements in %q", name, len(got), sql)
		}
		if IsReadOnly("postgres", sql) {
			t.Errorf("%s: %q passes as a read", name, sql)
		}
	}
	for _, sql := range []string{
		"WITH a AS (SELECT 1 ` 2), d AS (DELETE FROM t RETURNING 1), b AS (SELECT 1 ` 2) SELECT * FROM d",
		"SELECT 1INTO t",
		"SELECT 1.5e3INTO t",
	} {
		if IsReadOnly("postgres", sql) {
			t.Errorf("%q passes as a read", sql)
		}
	}
	for _, sql := range []string{"SELECT 1 ` 2", "SELECT 'a'\n'; DELETE FROM t'", "SELECT $é$; DELETE $é$", "SELECT 1e5, 2 FROM t"} {
		if !IsReadOnly("postgres", sql) || len(Split("postgres", sql)) != 1 {
			t.Errorf("%q is one read", sql)
		}
	}
	if got := Split("mysql", "SELECT `a;b`; SELECT 1"); len(got) != 2 {
		t.Errorf("a backtick quotes a name on MySQL: %v", got)
	}
}

func TestOperatorNames(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT 1 ` 2": "`", "SELECT 1 OPERATOR(q.`@) 2": "`@", "SELECT 1 @` 2": "@`", "SELECT 1 `` 2": "``", "SELECT 1 |`-2": "|`-",
		"SELECT 1 != 2": "<>", "SELECT a LIKE 'x'": "~~", "SELECT a NOT ILIKE 'x'": "!~~*", "SELECT a BETWEEN 1 AND 2": ">=", "SELECT a IN (1)": "=",
		"SELECT 1 +/* */ 2": "+", "SELECT 1 */* */ 2": "*", "SELECT 1 <=- 2": "<=",
	} {
		if got := readCode("postgres", sql, LangQuery).names.Operators; !slices.Contains(got, want) {
			t.Errorf("%q names %q, want %q", sql, got, want)
		}
	}
	for _, sql := range []string{"SELECT '`'", "SELECT 1 -- `", "SELECT /* ` */ 1", "SELECT $a$ ` $a$", "SELECT \"`\""} {
		if got := readCode("postgres", sql, LangQuery).names.Operators; len(got) != 0 {
			t.Errorf("%q names %q", sql, got)
		}
	}
}

// SQL in a string is read as the server reads the string.
func TestSQLInStringsIsDecoded(t *testing.T) {
	s := &defSess{}
	s.add("f", "fn", "CREATE FUNCTION public.fn() AS $function$ BEGIN EXECUTE E'SELECT \\x64blink\\137exec(1)'; END $function$", LangSQL)
	s.add("f", "own", "CREATE FUNCTION public.own() SET standard_conforming_strings TO 'off' AS $function$ BEGIN RETURN 'x\\' -- ' || dblink_exec(1); END $function$", LangSQL)
	for _, sql := range []string{
		"SELECT * FROM crosstab('SELECT dblink_'\n'exec(1)') AS c(a text)",
		`SELECT * FROM crosstab(E'SELECT \x64blink_exec(1)') AS c(a text)`,
		`SELECT * FROM crosstab(E'SELECT \u0064blink_exec(1)') AS c(a text)`,
		`SELECT * FROM crosstab(U&'SELECT \0064blink_exec(1)') AS c(a text)`,
		"SELECT fn()", "SELECT own()",
	} {
		if got, err := EscapesReadOnlyReached(context.Background(), s, sql); got == "" || err != nil {
			t.Errorf("%s: %q %v", sql, got, err)
		}
	}
	if got, err := EscapesReadOnlyReached(context.Background(), s, `SELECT U&'\0061', E'\x61'`); got != "" || err != nil {
		t.Errorf("a harmless string: %q %v", got, err)
	}
}
