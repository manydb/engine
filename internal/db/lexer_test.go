package db

import (
	"slices"
	"testing"
)

func TestMySQLStrings(t *testing.T) {
	for _, c := range [][3]string{{"STRICT_TRANS_TABLES", "utf8mb4", ""}, {"ONLY_FULL_GROUP_BY,NO_BACKSLASH_ESCAPES", "utf8mb4", "plain"}, {"ANSI_QUOTES", "latin1", "ansi"}, {"", "gbk", "multibyte"}, {"REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,NO_BACKSLASH_ESCAPES", "sjis", "ansi+plain+multibyte"}} {
		if got := MySQLStrings(c[0], c[1]); got != c[2] {
			t.Errorf("%s %s: %q", c[0], c[1], got)
		}
	}
}

// Bound values and their placeholders follow the string rules of the session.
func TestBindFollowsTheSession(t *testing.T) {
	for _, c := range [][3]string{
		{"mysql", `a\b`, `'a\\b'`}, {"mysql+plain", `a\b`, `_utf8mb4 X'615C62'`}, {"mysql+plain", `it's`, `'it''s'`}, {"mysql+multibyte", `中\`, `_utf8mb4 X'E4B8AD5C'`}, {"mysql+multibyte", `a\b`, `'a\\b'`}, {"mysql+unsure", `a\`, `_utf8mb4 X'615C'`},
		{"postgres", `a\b`, `'a\b'`}, {"postgres+escapes", `a\b's`, `E'a\\b''s'`}, {"postgres+escapes", `é\ é`, `E'\u00E9\\ é'`}, {"postgres+unsure", `😀\`, `E'\U0001F600\\'`}, {"postgres+redshift", `a\b's`, `'a\\b''s'`},
		{"postgres+escapes", "7", "7"}, {"mssql", `a\b`, `'a\b'`},
	} {
		if got := mustBind("SELECT :v", "colon", map[string]string{"v": c[1]}, c[0]); got != "SELECT "+c[2] {
			t.Errorf("%s %s: %s", c[0], c[1], got)
		}
	}
	for d, want := range map[string]int{"mysql": 0, "mysql+plain": 1, "postgres": 1, "postgres+escapes": 0} {
		if got := Params(`SELECT 'a\' , :v -- '`, "colon", d); len(got) != want {
			t.Errorf("%s: %q", d, got)
		}
	}
	c := Capabilities{Dialect: "postgres"}
	if got := c.BindLexer([]Stmt{{Text: "SELECT 1"}}); got != "postgres" {
		t.Error(got)
	}
	if got := c.BindLexer([]Stmt{{Text: "SET a = b"}, {Text: "SELECT 1"}}); got != "postgres+unsure" {
		t.Error(got)
	}
}

// Where a string ends is the session's to say, and what follows it is code.
func TestReadOnlyFollowsTheSession(t *testing.T) {
	for _, c := range []struct {
		lexer, stmt string
		want        bool
	}{
		{"mysql+plain", `SELECT 'a\', 'b'`, true}, {"mysql", `SELECT 'a\', INTO x -- '`, true}, {"mysql+plain", `SELECT 'a\' INTO x -- '`, false}, {"mysql+plain", `SELECT "a\" INTO x -- "`, false},
		{"mysql+ansi", `SELECT 1 "a\" INTO x -- "`, false}, {"mysql+ansi", `SELECT 'a\' INTO x -- '`, true}, {"mysql+ansi", `SELECT "a", 'it\'s'`, true},
		{"mysql+multibyte", `SELECT 'a\'b'`, true}, {"mysql+multibyte", `SELECT '中\' INTO x -- '`, false}, {"mysql+multibyte", "SELECT `中` INTO x -- `", false}, {"mysql+multibyte", "SELECT '中'", true},
		{"postgres", `SELECT 'a\' INTO x -- '`, false}, {"postgres+escapes", `SELECT 'a\'; DROP TABLE x -- '`, true}, {"postgres+escapes", `SELECT 'a\\'; DROP TABLE x -- '`, false},
	} {
		if got := IsReadOnly(c.lexer, c.stmt); got != c.want {
			t.Errorf("%s: %s: %v", c.lexer, c.stmt, got)
		}
	}
	if CursorStatement("mysql+plain", "SELECT * FROM mysql.user") || !CursorStatement("mysql+plain", "SELECT 1") || CursorStatement("mysql+plain", "SELECT GET_LOCK('a', 1)") {
		t.Error("CursorStatement")
	}
	texts := func(ss []Stmt) (out []string) {
		for _, s := range ss {
			out = append(out, s.Text)
		}
		return
	}
	if got := texts(Split("mysql+plain", `SELECT 'C:\'; SELECT 2`)); !slices.Equal(got, []string{`SELECT 'C:\'`, "SELECT 2"}) {
		t.Errorf("%q", got)
	}
}

// A function that a read_only connection refuses by name is found behind every string and comment the server ends.
func TestSideEffectReadsStringsLikeTheServer(t *testing.T) {
	for _, c := range [][2]string{
		{"mysql", `SELECT 1--1, sys_exec('x')`}, {"mysql", `SELECT 1 /* /* */, sys_exec('x') /* */`}, {"mysql", `SELECT "\"'", sys_exec('x'), "'"`}, {"mysql", `SELECT 1 /*M!100 , sys_exec('x') */`},
		{"mysql+plain", `SELECT 'a\', sys_exec('x'), ''`}, {"mysql+ansi", `SELECT 1 "a\", sys_exec('x'), ''`}, {"mysql", `SELECT 'a\'', sys_exec('x'), ''`},
		{"postgres", "SELECT 1 -- '\r, dblink('x'), ''"}, {"postgres", "SELECT 1 /* /* */ ' */, dblink('x'), ''"}, {"postgres", "SELECT E'\\'', dblink('x'), ''"}, {"postgres+escapes", `SELECT 'a\'', dblink('x'), ''`},
		{"clickhouse", `SELECT '\'', * FROM file('x'), ''`}, {"oracle", "SELECT q'[']', utl_http.request('x'), '' FROM dual"}, {"mssql", "SELECT 1 AS [a'], * FROM openrowset('x'), ''"}, {"mssql", "SELECT 1 /* /* */ ' */, * FROM openrowset('x'), ''"},
	} {
		if SideEffect(c[0], c[1]) == "" {
			t.Errorf("%s: %s: not found", c[0], c[1])
		}
		if dialect, _ := cutLexer(c[0]); escapesRe[dialect] != nil && EscapesReadOnly(c[0], c[1]) == "" {
			t.Errorf("%s: %s: not refused", c[0], c[1])
		}
	}
	for _, c := range [][2]string{{"mysql", `SELECT 'it\'s sys_exec(1)'`}, {"mysql", "SELECT 1 # sys_exec(1)"}, {"mysql", "SELECT 1 -- sys_exec(1)"}, {"oracle", "SELECT q'[utl_http's]' FROM dual"}, {"postgres", "SELECT 1 /* /* */ dblink('x') */"}, {"mssql", "SELECT 'openrowset(1)'"}} {
		if got := SideEffect(c[0], c[1]); got != "" {
			t.Errorf("%s: %s: %s", c[0], c[1], got)
		}
	}
}
