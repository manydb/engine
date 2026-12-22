package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// planSess answers what SuggestIndexes asks: plans of its own small statements, columns and indexes. rows maps a part
// of a statement to the rows the planner expects; "" is the whole table.
type planSess struct {
	db.Session
	mysql bool
	rows  map[string]float64
	idx   []db.Index
	execs []string
	fail  error
}

func (p *planSess) CurrentDatabase() string { return "shop" }
func (p *planSess) Exec(_ context.Context, q string, _ int) (*db.Result, error) {
	p.execs = append(p.execs, q)
	if p.fail != nil {
		return nil, p.fail
	}
	n, where := p.rows[""], ""
	if _, w, ok := strings.Cut(q, " WHERE "); ok {
		where = w
	}
	for part, r := range p.rows {
		if part != "" && strings.Contains(where, part) {
			n *= r / p.rows[""] // independent, as the planners assume
		}
	}
	if p.mysql {
		return plan(fmt.Sprintf(`{"query_block":{"table":{"rows_examined_per_scan":%f,"filtered":"%f"}}}`, p.rows[""], n*100/p.rows[""])), nil
	}
	return plan(fmt.Sprintf(`[{"Plan":{"Node Type":"Seq Scan","Plan Rows":%f}}]`, n)), nil
}
func (p *planSess) Columns(context.Context, db.ObjRef) (out []db.Column, _ error) {
	for _, c := range []string{"id integer", "a integer", "b integer", "at timestamp", "name varchar(80)", "doc jsonb", "body text", `Odd "x" integer`} {
		i := strings.LastIndex(c, " ")
		out = append(out, db.Column{Name: c[:i], Type: c[i+1:]})
	}
	return out, nil
}
func (p *planSess) Indexes(context.Context, db.ObjRef) ([]db.Index, error) { return p.idx, nil }

func plan(s string) *db.Result { return &db.Result{Rows: [][]any{{s}}} }

func pgSeq(filter string) string {
	return fmt.Sprintf(`{"Node Type":"Seq Scan","Schema":"public","Relation Name":"t","Alias":"x","Plan Rows":10,"Filter":%q}`, filter)
}

func suggested(t *testing.T, s *planSess, stmt, p string) string {
	t.Helper()
	driver := config.Postgres
	if s.mysql {
		driver = config.MySQL
	}
	got, err := SuggestIndexes(context.Background(), s, driver, stmt, plan(p))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range s.execs {
		if !strings.HasPrefix(q, "EXPLAIN (FORMAT JSON, VERBOSE, ANALYZE false) SELECT 1 FROM ") && !strings.HasPrefix(q, "EXPLAIN FORMAT=JSON SELECT 1 FROM ") {
			t.Errorf("ran %s", q)
		}
	}
	var out []string
	for _, g := range got {
		_, on, _ := strings.Cut(g.SQL, " ON ")
		out = append(out, on)
	}
	return strings.Join(out, " ")
}

func TestSuggestFilter(t *testing.T) {
	big := map[string]float64{"": 100000, "x.a =": 500, "x.b =": 1000, "x.b >": 60000, "x.at": 400, "x.name": 5, "= x.a": 500}
	for filter, want := range map[string]string{
		`(x.a = 5)`:                            `"public"."t" ("a");`,
		`(5 = x.a)`:                            `"public"."t" ("a");`,
		`((x.b > 3) AND (x.a = 5))`:            `"public"."t" ("a");`, // most rows are > 3
		`((x.name)::text = 'O''; DROP'::text)`: `"public"."t" ("name");`,
		`((x.a)::text = '5'::text)`:            ``, // the cast hides the column
		`((x.a = 5) OR (x.b = 1))`:             ``,
		`(x.a = x.b)`:                          ``,
		`(x.a <> 5)`:                           ``,
		`(x.a = (random())::integer)`:          ``,
		`(x.a = my_function(1))`:               ``,
		`(x.a = $0)`:                           ``,
		`(x.a = (InitPlan 1).col1)`:            ``,
		`(x.doc = '{}'::jsonb)`:                ``,
		`(lower(x.body) = 'x'::text)`:          ``,
		`(x.gone = 5)`:                         ``, // not a column of the table
		`(x.a = 'unclosed)`:                    ``,
		``:                                     ``,
	} {
		if got := suggested(t, &planSess{rows: big}, "", `[{"Plan":`+pgSeq(filter)+`}]`); got != want {
			t.Errorf("%s: %q, want %q", filter, got, want)
		}
	}
	// "=" goes before the range, whatever the order in the query and however selective the range is
	s := &planSess{rows: map[string]float64{"": 100000, "x.a =": 4000, "x.at": 400}}
	both := `[{"Plan":` + pgSeq(`((x.at >= '2026-01-01'::timestamp) AND (x.at < now()) AND (x.a = 5))`) + `}]`
	if got := suggested(t, s, "", both); got != `"public"."t" ("a", "at");` {
		t.Errorf("order: %q", got)
	}
	for _, c := range []struct {
		ix   db.Index
		have bool
	}{
		{db.Index{Name: "i", Columns: []string{"a", "at", "b"}, Algorithm: "btree"}, true},
		{db.Index{Name: "i", Columns: []string{"a"}, Algorithm: "btree"}, false},
		{db.Index{Name: "i", Columns: []string{"at", "a"}, Algorithm: "btree"}, false},
		{db.Index{Name: "i", Columns: []string{"a", "at"}, Algorithm: "btree", Condition: "b > 1"}, false},
		{db.Index{Name: "i", Columns: []string{"a", "at"}, Algorithm: "gin"}, false},
	} {
		s.idx = []db.Index{c.ix}
		if got := suggested(t, s, "", both); (got == "") != c.have {
			t.Errorf("with %+v: %q", c.ix, got)
		}
	}
	if got := suggested(t, &planSess{rows: map[string]float64{"": 9000, "x.a =": 1}}, "", `[{"Plan":`+pgSeq(`(x.a = 5)`)+`}]`); got != "" {
		t.Errorf("small table: %q", got)
	}
	// one partition of many: its index belongs on the parent
	part := strings.Replace(pgSeq(`(x.a = 5)`), `{"Node`, `{"Parent Relationship":"Member","Node`, 1)
	if got := suggested(t, &planSess{rows: big}, "", `[{"Plan":{"Node Type":"Append","Plans":[`+part+`]}}]`); got != "" {
		t.Errorf("partition: %q", got)
	}
}

func TestSuggestSortAndJoin(t *testing.T) {
	big := map[string]float64{"": 100000, "x.a =": 90000}
	limit := func(rows int, key, scan string) string {
		return fmt.Sprintf(`[{"Plan":{"Node Type":"Limit","Plan Rows":%d,"Plans":[{"Node Type":"Gather Merge","Workers Planned":2,"Plans":[{"Node Type":"Sort","Sort Key":[%s],"Plans":[%s]}]}]}}]`, rows, key, scan)
	}
	for _, c := range []struct{ plan, want string }{
		{limit(10, `"x.at DESC"`, pgSeq("")), `"public"."t" ("at");`}, // read backwards
		{limit(10, `"x.at DESC","x.id"`, pgSeq("(x.a = 5)")), `"public"."t" ("a", "at" DESC, "id");`},
		{limit(10, `"x.at DESC NULLS LAST"`, pgSeq("")), `"public"."t" ("at" DESC NULLS LAST);`},
		{limit(10, `"x.\"Odd \"\"x\"\"\""`, pgSeq("")), `"public"."t" ("Odd ""x""");`},
		{limit(10, `"x.at"`, pgSeq("(x.b > 5)")), ``}, // could read far before it finds ten
		{limit(10, `"(lower(x.name))"`, pgSeq("")), ``},
		{limit(5000, `"x.at"`, pgSeq("")), ``}, // much of the table
	} {
		if got := suggested(t, &planSess{rows: big}, "", c.plan); got != c.want {
			t.Errorf("%s: %q, want %q", c.plan, got, c.want)
		}
	}
	join := func(outer, found int) string {
		return fmt.Sprintf(`[{"Plan":{"Node Type":"Hash Join","Hash Cond":"(c.id = x.a)","Plan Rows":%d,"Plans":[{"Node Type":"Index Scan","Relation Name":"c","Alias":"c","Schema":"public","Plan Rows":%d},{"Node Type":"Hash","Plan Rows":100000,"Plans":[%s]}]}}]`, found, outer, pgSeq(""))
	}
	if got := suggested(t, &planSess{rows: big}, "", join(3, 40)); got != `"public"."t" ("a");` {
		t.Errorf("join: %q", got)
	}
	if got := suggested(t, &planSess{rows: big}, "", join(50000, 100000)) + suggested(t, &planSess{rows: big}, "", join(3, 90000)); got != "" {
		t.Errorf("a join that needs most of the table: %q", got)
	}
}

func TestSuggestMySQL(t *testing.T) {
	big := map[string]float64{"": 100000, "`a` =": 10000, "`b` >": 33000, "`name` =": 10000}
	scan := func(alias, cond string) string {
		return fmt.Sprintf(`"table":{"table_name":%q,"access_type":"ALL","rows_examined_per_scan":100000,"rows_produced_per_join":100,"filtered":"10.00","attached_condition":%q}`, alias, cond)
	}
	block := func(s string) string { return `{"query_block":{` + s + `}}` }
	sorted := func(s string) string { return block(`"ordering_operation":{"using_filesort":true,` + s + `}`) }
	for _, c := range []struct{ stmt, plan, want string }{
		{"select * from t x where a=5 and b>3", block(scan("x", "((`shop`.`x`.`a` = 5) and (`shop`.`x`.`b` > 3))")), "`shop`.`t` (`a`, `b`);"},
		{"select * from other.t AS x where a=5 -- from u x", block(scan("x", "(`other`.`x`.`a` = 5)")), "`other`.`t` (`a`);"},
		{"select 1 from t x where a=5 union select 1 from u x", block(scan("x", "(`shop`.`x`.`a` = 5)")), ""}, // x is two tables
		{"select * from view_of_t", block(scan("x", "(`shop`.`x`.`a` = 5)")), ""},                             // x is not in the statement
		{"select * from t x where a between 1 and 2 and name = 5", block(scan("x", "(`shop`.`x`.`name` = 5)")), ""},
		{"select * from t x where body='x'", block(scan("x", "(`shop`.`x`.`body` = 'x')")), ""}, // text needs a prefix length
		{"select * from t x order by at desc limit 5, 10", sorted(scan("x", "")), "`shop`.`t` (`at`);"},
		{"select * from t x order by x.at desc, id limit 5;", sorted(scan("x", "")), "`shop`.`t` (`at` DESC, `id`);"},
		{"select id, -b as at from t x order by at limit 5", sorted(scan("x", "")), ""}, // at is not the column
		{"select * from t x order by at limit ?", sorted(scan("x", "")), ""},
		{"select * from t x order by at", sorted(scan("x", "")), ""},
		{"select a, count(*) from t x group by a order by a limit 5", sorted(scan("x", "")), ""},
		{"select * from c left join t x on x.a = c.id", block(`"nested_loop":[{"table":{"table_name":"c","access_type":"const","rows_produced_per_join":1}},{` + scan("x", "<if>(is_not_null_compl(x), (`shop`.`x`.`a` = `shop`.`c`.`id`), true)") + `}]`), "`shop`.`t` (`a`);"},
	} {
		if got := suggested(t, &planSess{mysql: true, rows: big}, c.stmt, c.plan); got != c.want {
			t.Errorf("%s: %q, want %q", c.stmt, got, c.want)
		}
	}
}

func TestSuggestErrorsAndNames(t *testing.T) {
	p := plan(`[{"Plan":` + pgSeq(`(x.a = 5)`) + `}]`)
	if _, err := SuggestIndexes(context.Background(), &planSess{fail: errors.New("no")}, config.Postgres, "", p); err == nil {
		t.Error("the error is reported")
	}
	s := &planSess{}
	if got, err := SuggestIndexes(context.Background(), s, config.SQLite, "", p); got != nil || err != nil || len(s.execs) > 0 {
		t.Error("other engines are left alone")
	}
	for _, bad := range []string{"", "Seq Scan on t", "[]", `{"query_block":3}`, `[{"Plan":{"Plans":[1]}}]`} {
		for _, d := range []string{config.Postgres, config.MySQL} {
			if got, err := SuggestIndexes(context.Background(), &planSess{}, d, "select 1", plan(bad)); len(got) > 0 || err != nil {
				t.Errorf("%s %q: %v %v", d, bad, got, err)
			}
		}
	}
	if n := indexName("t", []string{"a"}, []db.Index{{Name: "T_a_idx"}}); n != "t_a_idx2" {
		t.Error(n)
	}
	if n := indexName(strings.Repeat("é", 40), []string{"a"}, nil); len(n) > 63 || !strings.HasSuffix(n, "é_idx") {
		t.Error(n)
	}
	if got := SuggestionScript([]IndexSuggestion{{Reason: "one\ntwo; DROP TABLE t", SQL: "CREATE INDEX;"}}); got != "-- one two; DROP TABLE t\nCREATE INDEX;\n" {
		t.Errorf("%q", got)
	}
}
