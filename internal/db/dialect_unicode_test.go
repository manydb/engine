package db

import (
	"strings"
	"testing"
)

// #926: the same cases as in web/tests/copy.test.mjs. ASCII is the same with and without the N.
var unicodeText = []struct{ v, mssql, other string }{
	{"Ünï 日本語 🙂", "N'Ünï 日本語 🙂'", "'Ünï 日本語 🙂'"},
	{"日本 €", "N'日本 €'", "'日本 €'"},
	{"it's é", "N'it''s é'", "'it''s é'"},
	{"it's", "'it''s'", "'it''s'"},
	{"", "''", "''"},
}

func TestLiteralKeepsUnicode(t *testing.T) {
	ms := dialect(t, "mssql")
	for _, c := range unicodeText {
		if got := ms.Literal(c.v); got != c.mssql {
			t.Errorf("mssql %q: %s, want %s", c.v, got, c.mssql)
		}
		for _, d := range []Dialect{PG, MySQL, dialect(t, "oracle"), dialect(t, "sqlite")} {
			if got := d.Literal(c.v); got != c.other {
				t.Errorf("%s %q: %s, want %s", d.Name, c.v, got, c.other)
			}
		}
	}
	const v = "日本 €"
	st, err := PlanSQL(ms, []Change{{ObjRef: ObjRef{Name: "c"}, Kind: Update, Key: []KeyVal{{Col: "name", Val: v}}, Set: []KeyVal{{Col: "name", Val: v}}}})
	if err != nil || len(st) != 1 || strings.Count(st[0].Display, "N'日本 €'") != 2 {
		t.Errorf("%v %+v", err, st)
	}
	w, err := WhereText(ms, FilterSet{Filters: []Filter{{Column: "name", Op: "Contains", Value: "é", Enabled: true}}}, []string{"name"})
	if err != nil || !strings.Contains(w, "N'%é%'") {
		t.Errorf("%v %s", err, w)
	}
}
