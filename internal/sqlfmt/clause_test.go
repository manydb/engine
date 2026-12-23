package sqlfmt

import (
	"fmt"
	"strings"
	"testing"
)

// oldClauseLen is clauseLen as it was, splitting every phrase for every word.
func oldClauseLen(t []tok, i int) int {
	up := func(j int) string {
		if j < len(t) && t[j].k == 'w' {
			return strings.ToUpper(t[j].s)
		}
		return ""
	}
	if joinMods[up(i)] {
		for j := i; joinMods[up(j)]; j++ {
			if up(j) == "JOIN" {
				return j - i + 1
			}
		}
		return 0
	}
	for _, p := range phrases {
		f := strings.Fields(p)
		ok := true
		for j, w := range f {
			ok = ok && up(i+j) == w
		}
		if ok {
			return len(f)
		}
	}
	return 0
}

func manyStatements(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "select id, name, case when x > %d then 'a' else 'b' end as k from customers c left outer join orders o on o.customer_id = c.id where c.id = %d and name like 'a;b%%' group by 1 order by 1;\n", i, i)
	}
	return b.String()
}

// clauseLen answers what it answered before the phrases were split once, at every token of statements that use
// every clause, in any case and with words that only start like a clause.
func TestClauseLenUnchanged(t *testing.T) {
	texts := []string{manyStatements(3),
		"INSERT INTO t (a) VALUES (1) ON CONFLICT (a) DO UPDATE SET a = 2 RETURNING a", "insert into t select 1 on conflict do nothing",
		"select 1 union all select 2 union select 3 intersect select 4 except select 5 limit 1 offset 2",
		"select * from t for update", "select * from t for no key update", "select * from t for share", "select * from t for key share", "select * from t for no key", "select for",
		"delete from t where a having b", "update t set a = 1 from u where t.id = u.id", "select a from b natural left outer join c cross join d full join e inner join f right join g",
		"left right full", "natural", "do update", "do", "on", "order", "group", "union", "ſelect from", "select from where", "", "( ) , ; 1 'x'"}
	for _, text := range texts {
		for _, d := range []string{"postgres", "mysql"} {
			toks := lex(text, d)
			for i := 0; i <= len(toks); i++ {
				if got, want := clauseLen(toks, i), oldClauseLen(toks, i); got != want {
					t.Errorf("%s: clauseLen at token %d of %q = %d, want %d", d, i, text, got, want)
				}
			}
		}
	}
}

// Formatting a statement made 1,782 allocations for this one line; a word no longer costs a split of every phrase.
func TestBeautifyAllocationsPerStatement(t *testing.T) {
	const n = 200
	text := manyStatements(n)
	// 145 here, with and without the race detector; it was 1,782
	if per := testing.AllocsPerRun(3, func() { Beautify(text, Options{Dialect: "postgres"}) }) / n; per > 400 {
		t.Errorf("%.0f allocations per statement, want at most 400", per)
	}
}

// One iteration formats a script of 2,000 one-line statements (370 KB).
func BenchmarkBeautifyScript(b *testing.B) {
	text := manyStatements(2000)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for b.Loop() {
		if len(Beautify(text, Options{Dialect: "postgres"})) < len(text) {
			b.Fatal("short output")
		}
	}
}
