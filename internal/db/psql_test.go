package db

import (
	"strings"
	"testing"
)

func TestWithoutPsql(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`SELECT 1`, `SELECT 1`},
		{"--\n-- dump\n--\n\n\\restrict aB3\n\nSET x = 0", "--\n-- dump\n--\n\n\nSET x = 0"},
		{"\\unrestrict aB3\r\n\\restrict cD4 \nSELECT 1", "SELECT 1"},
		{"--\n-- done\n--\n\n\\unrestrict aB3", ""},
		{"/* a /* b */ \n\\restrict x\n */ SELECT 1", "/* a /* b */ \n\\restrict x\n */ SELECT 1"},
		{"SELECT '\n\\restrict x\n'", "SELECT '\n\\restrict x\n'"},
		{"SELECT E'it\\'s\n\\restrict x\n'", "SELECT E'it\\'s\n\\restrict x\n'"},
		{"SELECT $a$\n\\restrict x\n\\connect y\n$a$", "SELECT $a$\n\\restrict x\n\\connect y\n$a$"},
		{"-- \\connect y\nSELECT 1", "-- \\connect y\nSELECT 1"},
	} {
		if got, err := WithoutPsql(c.in); err != nil || got != c.want {
			t.Errorf("%q: %q %v, want %q", c.in, got, err, c.want)
		}
	}
	for in, cmd := range map[string]string{
		"\\connect other\nSELECT 1":            `\connect `,
		"\\restrict a\n\\! ls\n\\unrestrict a": `\! `,
		"\\restrict\nSELECT 1":                 `\restrict `,
		"\\restrict a b\nSELECT 1":             `\restrict `,
		"\\restrictx a\nSELECT 1":              `\restrictx `,
		"/* c */ \\restrict a\nSELECT 1":       `\restrict `,
		"SELECT 1 \\gexec":                     `\gexec `,
		"1\t\\N\n\\.\nSELECT 1":                `\N `,
	} {
		if got, err := WithoutPsql(in); err == nil || !strings.HasPrefix(err.Error(), cmd+"is a command of the psql program") {
			t.Errorf("%q: %q %v, want an error that names %s", in, got, err, cmd)
		}
	}
}
