package db

import "testing"

func TestGrantObjects(t *testing.T) {
	for _, c := range []struct{ dialect, text, schema, table string }{
		{"postgres", "public.orders", "public", "orders"}, {"postgres", "orders", "", "orders"},
		{"postgres", `"my.schema"."a ""b"" c"`, "my.schema", `a "b" c`},
		{"mysql", "shop.*", "shop", "*"}, {"mysql", "`g.x`.`t``y`", "g.x", "t`y"}, {"mysql", `g\_x.*`, `g\_x`, "*"},
	} {
		if s, tb := ParseObject(c.dialect, c.text); s != c.schema || tb != c.table {
			t.Errorf("%s: %q %q", c.text, s, tb)
		}
		if c.schema != "" && ObjectText(c.dialect, c.schema, c.table) != c.text {
			t.Errorf("%q %q: %s", c.schema, c.table, ObjectText(c.dialect, c.schema, c.table))
		}
	}
	if s, tb := ParseObject("postgres", "a.b.c"); s != "a" || tb != "b.c" {
		t.Errorf("without quotes the first dot divides: %q %q", s, tb)
	}
}
