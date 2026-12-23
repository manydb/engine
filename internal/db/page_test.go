package db

import "testing"

func TestPageStatement(t *testing.T) {
	for _, c := range []struct {
		dialect, in, want string
	}{
		{"postgres", "select * from t where a > 1;", "SELECT * FROM (select * from t where a > 1\n) AS \"manydb_page\" LIMIT 10 OFFSET 20"},
		{"postgres", "select a, row_number() over (order by a) from t", "SELECT * FROM (select a, row_number() over (order by a) from t\n) AS \"manydb_page\" LIMIT 10 OFFSET 20"},
		{"postgres", "select * from t order by a;", ""},
		{"mysql", "select a from x union select a from y order by 1", ""},
		{"mysql", "with x as (select 1) select * from x -- c", "SELECT * FROM (with x as (select 1) select * from x -- c\n) AS `manydb_page` LIMIT 10 OFFSET 20"},
		{"postgres", "select * from t limit 5", ""},
		{"postgres", "select * from (select * from t limit 5) x", "SELECT * FROM (select * from (select * from t limit 5) x\n) AS \"manydb_page\" LIMIT 10 OFFSET 20"},
		{"postgres", "select * from t for update", ""},
		{"postgres", "select 1; select 2", ""},
		{"postgres", "select * from t as of system time '-1s'", ""},
		{"clickhouse", "select a from t format JSON", ""},
		{"postgres", "delete from t", ""},
		{"postgres", "select * into x from t", ""},
		{"redis", "GET a", ""},
	} {
		got, ok := PageStatement(c.dialect, c.in, 10, 20)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s %q: %q %v", c.dialect, c.in, got, ok)
		}
	}
}

func TestBuildSelectSettlesTiesByRowAddress(t *testing.T) {
	q := RowQuery{ObjRef: ObjRef{Name: "t"}, Limit: 10, Tie: []string{"tableoid", "ctid"}}
	for _, c := range []struct {
		sort []Sort
		key  []string
		want string
	}{
		{nil, nil, `SELECT * FROM "t" ORDER BY tableoid, ctid LIMIT 10`},
		{[]Sort{{Column: "a"}}, nil, `SELECT * FROM "t" ORDER BY "a", tableoid, ctid LIMIT 10`},
		{[]Sort{{Column: "a"}, {Column: "b", Desc: true}}, nil, `SELECT * FROM "t" ORDER BY "a", "b" DESC, tableoid DESC, ctid DESC LIMIT 10`},
		{nil, []string{"id"}, `SELECT * FROM "t" ORDER BY "id" LIMIT 10`},
	} {
		q.Sort, q.Key = c.sort, c.key
		if got, _, err := BuildSelect(PG, q, nil); got != c.want || err != nil {
			t.Errorf("got  %s\nwant %s (%v)", got, c.want, err)
		}
	}
	ms, _ := DialectFor("mssql")
	q = RowQuery{ObjRef: ObjRef{Name: "t"}, Limit: 10, Tie: []string{"%%physloc%%"}}
	if got, _, _ := BuildSelect(ms, q, nil); got != "SELECT * FROM [t] ORDER BY %%physloc%% OFFSET 0 ROWS FETCH NEXT 10 ROWS ONLY" {
		t.Error(got)
	}
}

func TestLoose(t *testing.T) {
	res := &Result{Columns: []ResultColumn{{Name: "id"}, {Name: "g"}}, Rows: [][]any{{int64(1), "a"}, {int64(2), "A"}, {int64(3), "b"}}}
	by := func(c ...string) (s []Sort) {
		for _, n := range c {
			s = append(s, Sort{Column: n})
		}
		return s
	}
	for _, c := range []struct {
		q    RowQuery
		want bool
	}{
		{RowQuery{}, false}, {RowQuery{Limit: 4}, false}, {RowQuery{Limit: 3}, true}, {RowQuery{Limit: 4, Offset: 3}, true},
		{RowQuery{Limit: 3, Sort: by("id")}, false}, {RowQuery{Limit: 3, Sort: by("g")}, true}, {RowQuery{Limit: 3, Sort: by("g", "id")}, false},
		{RowQuery{Limit: 3, Sort: by("hidden")}, true},
	} {
		if got := Loose(c.q, res); got != c.want {
			t.Errorf("%+v: %v", c.q, got)
		}
	}
}
