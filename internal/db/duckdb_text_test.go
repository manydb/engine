package db

import "testing"

func TestDuckDBScript(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT 'a\nb', 'a\rb'\r\n-- it's\r\n":  "SELECT 'a\nb', 'a\rb'\r\n-- it's\r\n", // nothing to lose
		"SELECT 'it''s\r\n\\n'":                 `SELECT e'it''s\r` + "\n" + `\\n'`,
		"SELECT E'\\\\\r\n\\'\\\r\nx', 'b'":     `SELECT e'\\\r` + "\n" + `\'\r` + "\nx', 'b'",
		"SELECT 'a\r\n'\r\n  'b\\'":             `SELECT e'a\r` + "\n" + `b\\'`,
		"SELECT $x$it's \r\n$$ \\ $x$, 1":       `SELECT e'it''s \r` + "\n" + `$$ \\ ', 1`,
		"SELECT'a\r\nb'":                        `SELECT e'a\r` + "\nb'",
		"DELETE FROM t WHERE k = 'a\x00b'":      `DELETE FROM t WHERE k = (e'a' || chr(0) || e'b')`,
		"SELECT /* 'a\r\nb' */ \"c\", 'a\r\nb'": "SELECT /* 'a\r\nb' */ \"c\", e'a" + `\r` + "\nb'",
	} {
		if got, err := DuckDBScript(in); err != nil || got != want {
			t.Errorf("%q\n got %q %v\nwant %q", in, got, err, want)
		}
	}
	for _, in := range []string{"SELECT \"a\r\nb\"", "SELECT \"a\x00b\"", "SELECT 1\x00", "SELECT 1 -- a\x00b", "SELECT 'a\r\nb", "SELECT $$a\r\nb", "SELECT x'0\x00'"} {
		if got, err := DuckDBScript(in); err == nil {
			t.Errorf("%q was taken: %q", in, got)
		}
	}
	d, _ := DialectFor("duckdb")
	if got := d.Literal("it's\r\n\\"); got != `e'it''s\r`+"\n"+`\\'` {
		t.Errorf("literal %q", got)
	}
}
