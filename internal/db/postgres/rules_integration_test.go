package postgres

import (
	"context"
	"testing"

	"manydb/internal/db"
)

// A value bound to a parameter means itself whether or not a backslash escapes in the server's strings.
func TestIntegrationBoundValuesUnderEveryStringRule(t *testing.T) {
	ctx := context.Background()
	check := func(name string, s db.Session, lexer string) {
		t.Helper()
		if got := s.Caps().Lexer(); got != lexer {
			t.Errorf("%s: %s", name, got)
		}
		for _, v := range []string{`plain`, `it's`, `a\b`, `end\`, `a\'b`, `''`, `a\\'b`, "new\nline", "über\\'b", "中\\'b", `😀\`} {
			q, err := db.Bind("SELECT :v::text", "colon", map[string]string{"v": v}, s.Caps().Lexer())
			if err != nil {
				t.Fatal(err)
			}
			if res, err := s.Exec(ctx, q, 0); err != nil || res.Rows[0][0] != v {
				t.Errorf("%s: %s: %+v %v", name, q, res, err)
			}
		}
	}
	check("on", openTest(t), "postgres")
	check("off", openTest(t, "SET standard_conforming_strings = off"), "postgres+escapes")
	p, err := openTest(t).(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, c := range [][2]string{{"SET standard_conforming_strings = off", "postgres+escapes"}, {"SET standard_conforming_strings = on", "postgres"}} {
		if _, err := p.Exec(ctx, c[0], 0); err != nil {
			t.Fatal(err)
		}
		check(c[0], p, c[1])
	}
}
