package db

import "testing"

// Every statement's place is its text, whatever blank or letter stands around it: the editors mark lines by it.
func TestSplitPlaces(t *testing.T) {
	around := []string{" ", "\t", "\v", "\f", "\r\n", "\u0085", "\u00a0", "\u1680", "\u2003", "\u2028", "\u2029", "\u202f", "\u205f", "\u3000", "\u200b", BOM, "é", "日本", "🙂", "e\u0301"}
	for _, d := range append([]string{"mariadb", "cql", "libsql", "cockroach", "partiql"}, fuzzDialects...) {
		for _, b := range around {
			for _, text := range []string{b + "SELECT 1", "SELECT 1;" + b + "SELECT 2" + b + ";" + b + "SELECT 3", "SELECT 1;\n" + b + b + "SELECT '" + b + "'\n" + b, "GET /a\n{\"q\":\"" + b + "\"}\n" + b + "SELECT 2"} {
				got := Split(d, text)
				if len(got) == 0 {
					t.Errorf("%s: no statement in %q", d, text)
				}
				for _, s := range got {
					if s.Start < 0 || s.End > len(text) || s.End < s.Start || text[s.Start:s.End] != s.Text {
						t.Errorf("%s: %q is not at %d to %d in %q", d, s.Text, s.Start, s.End, text)
					}
				}
			}
		}
	}
}
