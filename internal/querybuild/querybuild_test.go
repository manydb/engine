package querybuild

import (
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
)

// shop is customers <- orders and staff -> staff, with a composite key from orders to regions.
func shop(ref db.ObjRef) Info {
	col := func(name, typ string, pk bool) db.Column { return db.Column{Name: name, Type: typ, PK: pk} }
	switch ref.Name {
	case "customers":
		return Info{Columns: []db.Column{col("id", "integer", true), col("name", "text", false), col("active", "boolean", false)}}
	case "orders":
		return Info{Columns: []db.Column{col("id", "integer", true), col("customer_id", "integer", false), col("total", "numeric(10,2)", false), col("status", "text", false)},
			FKs: []db.ForeignKey{
				{Columns: []string{"customer_id"}, RefTable: "customers", RefColumns: []string{"id"}},
				{Columns: []string{"country", "area"}, RefTable: "regions"},
			}}
	case "regions":
		return Info{Columns: []db.Column{col("country", "text", true), col("area", "text", true)}}
	case "staff":
		return Info{Columns: []db.Column{col("id", "integer", true), col("boss", "integer", false)},
			FKs: []db.ForeignKey{{Columns: []string{"boss"}, RefTable: "staff", RefColumns: []string{"id"}}}}
	}
	return Info{}
}

func tables(names ...string) Query {
	var q Query
	for _, n := range names {
		q = Add(q, db.ObjRef{Name: n}, shop)
	}
	return q
}

func sqlOf(t *testing.T, dialect string, q Query) string {
	t.Helper()
	s, _, err := SQL(dialect, q, TypesOf(q, shop))
	if err != nil {
		t.Fatalf("%s: %v", dialect, err)
	}
	return s
}

// report uses every part of a query at once.
func report() Query {
	q := tables("customers", "orders")
	q.Tables[0].Schema, q.Tables[1].Schema = "s", "s"
	q.Tables[1].Alias, q.Tables[1].Join = "o", "left"
	q.Columns = []Column{{Table: "customers", Name: "name"}, {Table: "o", Name: "total", Agg: "sum"}, {Table: "o", Name: "*", Agg: "count", As: "orders"}}
	q.Groups = []Group{
		{Filters: []Filter{{Table: "o", Name: "total", Agg: "sum", Op: ">", Value: "10"}}},
		{Or: true, Filters: []Filter{{Table: "o", Name: "status", Op: "=", Value: `it's \ new`}, {Table: "o", Name: "status", Op: "Contains", Value: "10%"}}},
	}
	q.Sort = []Sort{{Table: "o", Name: "total", Agg: "sum", Desc: true}, {Table: "customers", Name: "name"}}
	q.Limit = 20
	return q
}

func TestSQLPerDialect(t *testing.T) {
	ansi := func(as, like, value, tail string) string {
		return `SELECT "customers"."name",
  SUM("o"."total") AS "sum_total",
  COUNT(*) AS "orders"
FROM "s"."customers"
LEFT JOIN "s"."orders"` + as + ` "o" ON "o"."customer_id" = "customers"."id"
WHERE ("o"."status" = '` + value + `' OR ` + like + `)
GROUP BY "customers"."name"
HAVING SUM("o"."total") > 10
ORDER BY SUM("o"."total") DESC, "customers"."name"
` + tail
	}
	tick := strings.NewReplacer(`"`, "`")
	for dialect, want := range map[string]string{
		"postgres":   ansi(" AS", `CAST("o"."status" AS TEXT) ILIKE '%10\%%'`, `it''s \ new`, "LIMIT 20"),
		"sqlite":     ansi(" AS", `"o"."status" LIKE '%10\%%' ESCAPE '\'`, `it''s \ new`, "LIMIT 20"),
		"duckdb":     ansi(" AS", `CAST("o"."status" AS VARCHAR) ILIKE '%10\%%' ESCAPE '\'`, `it''s \ new`, "LIMIT 20"),
		"mysql":      tick.Replace(ansi(" AS", `"o"."status" LIKE '%10\\%%'`, `it''s \\ new`, "LIMIT 20")),
		"clickhouse": tick.Replace(ansi(" AS", `toString("o"."status") LIKE '%10\\%%'`, `it''s \\ new`, "LIMIT 20")),
		"bigquery":   tick.Replace(ansi(" AS", `CAST("o"."status" AS STRING) LIKE '%10\\%%'`, `it\'s \\ new`, "LIMIT 20")),
		"snowflake":  ansi(" AS", `TO_VARCHAR("o"."status") ILIKE '%10\\%%' ESCAPE '\\'`, `it''s \\ new`, "LIMIT 20"),
		"athena":     ansi(" AS", `CAST("o"."status" AS VARCHAR) LIKE '%10\%%' ESCAPE '\'`, `it''s \ new`, "LIMIT 20"),
		"oracle":     ansi("", `TO_CHAR("o"."status") LIKE '%10\%%' ESCAPE '\'`, `it''s \ new`, "OFFSET 0 ROWS FETCH NEXT 20 ROWS ONLY"),
		"mssql":      brackets(ansi(" AS", `CAST("o"."status" AS NVARCHAR(MAX)) LIKE '%10\%%' ESCAPE '\'`, `it''s \ new`, "OFFSET 0 ROWS FETCH NEXT 20 ROWS ONLY")),
	} {
		if got := sqlOf(t, dialect, report()); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", dialect, got, want)
		}
		if !db.IsReadOnly(dialect, sqlOf(t, dialect, report())) {
			t.Errorf("%s: the read-only guard would refuse the statement", dialect)
		}
	}
	for _, dialect := range []string{"cql", "partiql", "redis", "mongo", "elasticsearch", "influxql", "influxsql", ""} {
		if _, _, err := SQL(dialect, tables("customers"), nil); err == nil || Supported(dialect) {
			t.Errorf("%q has no SELECT with joins", dialect)
		}
	}
}

// brackets turns "x" into [x].
func brackets(s string) string {
	var b strings.Builder
	open := false
	for _, r := range s {
		if r == '"' {
			open = !open
			r = map[bool]rune{true: '[', false: ']'}[open]
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestSmallStatements(t *testing.T) {
	one := func(f func(*Query)) Query {
		q := tables("customers")
		f(&q)
		return q
	}
	for name, c := range map[string]struct {
		dialect string
		q       Query
		want    string
	}{
		"every column": {"postgres", tables("customers"), "SELECT *\nFROM \"customers\""},
		"alias":        {"postgres", one(func(q *Query) { *q, _ = Rename(*q, 0, "c"); q.Columns = []Column{{Table: "c", Name: "id"}} }), "SELECT \"c\".\"id\"\nFROM \"customers\" AS \"c\""},
		"quoted names": {"mssql", one(func(q *Query) { q.Columns = []Column{{Table: "customers", Name: "a]b", As: "x]y"}} }), "SELECT [a]]b] AS [x]]y]\nFROM [customers]"},
		"mssql limit":  {"mssql", one(func(q *Query) { q.Limit = 5 }), "SELECT *\nFROM [customers]\nORDER BY (SELECT NULL) OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY"},
		"mssql distinct": {"mssql", one(func(q *Query) { q.Limit, q.Distinct, q.Columns = 5, true, []Column{{Table: "customers", Name: "name"}} }),
			"SELECT DISTINCT [name]\nFROM [customers]\nORDER BY 1\nOFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY"},
		"typed values": {"postgres", one(func(q *Query) {
			q.Groups = []Group{{Filters: []Filter{{Table: "customers", Name: "id", Op: "IN", Value: "1, 2"}, {Table: "customers", Name: "id", Op: "=", Value: "1 OR 1=1"},
				{Table: "customers", Name: "active", Op: "=", Value: "true"}, {Table: "customers", Name: "name", Op: "=", Value: "7"}, {Table: "customers", Name: "id", Op: "BETWEEN", Value: "1 and 5"},
				{Table: "customers", Name: "id", Op: "LIKE", Value: "1"}, {Table: "customers", Op: "="}}}}
		}), "SELECT *\nFROM \"customers\"\nWHERE \"id\" IN (1, 2)\n  AND \"id\" = '1 OR 1=1'\n  AND \"active\" = TRUE\n  AND \"name\" = '7'\n  AND \"id\" BETWEEN 1 AND 5\n  AND CAST(\"id\" AS TEXT) LIKE '1'"},
		"groups by OR": {"sqlite", one(func(q *Query) {
			q.Or = true
			q.Groups = []Group{{Filters: []Filter{{Table: "customers", Name: "id", Op: ">", Value: "1"}, {Table: "customers", Name: "name", Op: "IS NOT NULL"}}}, {}, {Filters: []Filter{{Table: "customers", Name: "id", Op: "=", Value: "9"}}}}
		}), "SELECT *\nFROM \"customers\"\nWHERE (\"id\" > 1 AND \"name\" IS NOT NULL) OR \"id\" = 9"},
		"grouped, OR over an aggregate": {"sqlite", one(func(q *Query) {
			q.Columns = []Column{{Table: "customers", Name: "name"}, {Table: "customers", Name: "id", Agg: "count distinct"}}
			q.Groups = []Group{{Or: true, Filters: []Filter{{Table: "customers", Name: "name", Op: "=", Value: "a"}, {Table: "customers", Name: "id", Agg: "max", Op: ">", Value: "3"}}}}
		}), "SELECT \"name\",\n  COUNT(DISTINCT \"id\") AS \"count_distinct_id\"\nFROM \"customers\"\nGROUP BY \"name\"\nHAVING (\"name\" = 'a' OR MAX(\"id\") > 3)"},
		"only an aggregate": {"sqlite", one(func(q *Query) { q.Columns = []Column{{Table: "customers", Name: "*", Agg: "count"}} }), "SELECT COUNT(*) AS \"count\"\nFROM \"customers\""},
	} {
		if got := sqlOf(t, c.dialect, c.q); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, c.want)
		}
	}
}

func TestResultNamesAreUnique(t *testing.T) {
	q := tables("customers", "orders")
	q.Columns = []Column{{Table: "customers", Name: "id"}, {Table: "orders", Name: "ID"}, {Table: "orders", Name: "total", As: "customers_id"}, {Table: "orders", Name: "status"}}
	if got := strings.SplitN(sqlOf(t, "postgres", q), "\nFROM", 2)[0]; got != `SELECT "customers"."id" AS "customers_id_2",
  "orders"."ID" AS "orders_ID",
  "orders"."total" AS "customers_id",
  "orders"."status"` {
		t.Error(got)
	}
}

func TestJoins(t *testing.T) {
	last := func(q Query) []On { return q.Tables[len(q.Tables)-1].On }
	toCustomer := []On{{"customer_id", "customers", "id"}}
	if got := last(tables("customers", "orders")); !reflect.DeepEqual(got, toCustomer) {
		t.Errorf("the key of the new table: %v", got)
	}
	if got := last(tables("orders", "customers")); !reflect.DeepEqual(got, []On{{"id", "orders", "customer_id"}}) {
		t.Errorf("the key of the table above: %v", got)
	}
	if got := last(tables("orders", "regions")); !reflect.DeepEqual(got, []On{{"country", "orders", "country"}, {"area", "orders", "area"}}) {
		t.Errorf("a composite key without column names means the primary key: %v", got)
	}
	self := tables("staff", "staff")
	if got := Suggest(self, 1, shop); self.Tables[1].Alias != "staff_2" || !reflect.DeepEqual(got, [][]On{{{"boss", "staff", "id"}}, {{"id", "staff", "boss"}}}) {
		t.Errorf("a table joined to itself goes both ways: %v", got)
	}
	if got := sqlOf(t, "postgres", self); got != "SELECT *\nFROM \"staff\"\nINNER JOIN \"staff\" AS \"staff_2\" ON \"staff_2\".\"boss\" = \"staff\".\"id\"" {
		t.Error(got)
	}
	other := tables("customers")
	other.Tables[0].Schema = "a"
	fk := func(ref db.ObjRef) Info {
		i := shop(ref)
		if ref.Name == "orders" {
			i.FKs[0].RefSchema = "b"
		}
		return i
	}
	if got := Add(other, db.ObjRef{Name: "orders"}, fk); len(last(got)) != 0 {
		t.Errorf("a key to a table of the same name in another schema: %v", last(got))
	}
	cross := tables("customers", "staff")
	s, warn, err := SQL("postgres", cross, nil)
	if err != nil || !strings.Contains(s, "\nCROSS JOIN \"staff\"") || len(warn) != 1 || !strings.Contains(warn[0], "staff is not joined") {
		t.Errorf("%s %v %v", s, warn, err)
	}
	full := tables("customers", "orders")
	full.Tables[1].Join = "full"
	if !strings.Contains(sqlOf(t, "postgres", full), "\nFULL JOIN ") {
		t.Error("PostgreSQL has a full join")
	}
	if _, _, err := SQL("mysql", full, nil); err == nil {
		t.Error("MySQL has no full join")
	}
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		f    func(*Query)
		want string
	}{
		"no table":            {func(q *Query) { q.Tables = nil }, "add a table"},
		"same alias":          {func(q *Query) { q.Tables[1].Alias = "Customers" }, "two tables are called"},
		"join to a later one": {func(q *Query) { q.Tables[1].On[0].Ref = "orders" }, "above it"},
		"unknown table":       {func(q *Query) { q.Columns = []Column{{Table: "x", Name: "id"}} }, "no table called x"},
		"unknown aggregate":   {func(q *Query) { q.Columns = []Column{{Table: "orders", Name: "id", Agg: "1);--"}} }, "unknown aggregate"},
		"unknown operator":    {func(q *Query) { q.Groups = []Group{{Filters: []Filter{{Table: "orders", Name: "id", Op: "; DROP"}}}} }, "unknown filter operator"},
		"unknown join":        {func(q *Query) { q.Tables[1].Join = "natural" }, "no natural join"},
		"sum of *":            {func(q *Query) { q.Columns = []Column{{Table: "orders", Name: "*", Agg: "sum"}} }, "only be counted"},
		"between": {func(q *Query) {
			q.Groups = []Group{{Filters: []Filter{{Table: "orders", Name: "id", Op: "BETWEEN", Value: "1"}}}}
		}, "low AND high"},
		"aggregate alone": {func(q *Query) { q.Sort = []Sort{{Table: "orders", Name: "id", Agg: "max"}} }, "needs columns"},
		"sort outside group": {func(q *Query) {
			q.Columns, q.Sort = []Column{{Table: "orders", Name: "id", Agg: "max"}}, []Sort{{Table: "orders", Name: "status"}}
		}, "not in the columns"},
		"sort outside distinct": {func(q *Query) {
			q.Distinct, q.Columns, q.Sort = true, []Column{{Table: "orders", Name: "id"}}, []Sort{{Table: "orders", Name: "status"}}
		}, "with Distinct"},
		"OR over an ungrouped column": {func(q *Query) {
			q.Columns = []Column{{Table: "orders", Name: "id", Agg: "max"}}
			q.Groups = []Group{{Or: true, Filters: []Filter{{Table: "orders", Name: "status", Op: "=", Value: "a"}, {Table: "orders", Name: "id", Agg: "max", Op: ">", Value: "3"}}}}
		}, "compared together with an aggregate"},
	} {
		q := tables("customers", "orders")
		c.f(&q)
		if s, _, err := SQL("postgres", q, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q %v", name, s, err)
		}
	}
}

func TestRemoveAndRename(t *testing.T) {
	q := tables("customers", "orders", "regions")
	q.Columns = []Column{{Table: "customers", Name: "id"}, {Table: "orders", Name: "id"}}
	q.Sort = []Sort{{Table: "orders", Name: "id"}}
	q.Groups = []Group{{Filters: []Filter{{Table: "orders", Name: "id", Op: "=", Value: "1"}}}}
	r, err := Rename(q, 1, " o ")
	if err != nil || r.Tables[2].On[0].Ref != "o" || r.Columns[1].Table != "o" || r.Sort[0].Table != "o" || r.Groups[0].Filters[0].Table != "o" {
		t.Errorf("%+v %v", r, err)
	}
	if q.Tables[2].On[0].Ref != "orders" || q.Groups[0].Filters[0].Table != "orders" {
		t.Error("the query it started from changed")
	}
	if _, err := Rename(q, 1, "CUSTOMERS"); err == nil {
		t.Error("two tables with one alias")
	}
	if _, err := Rename(q, 1, " "); err == nil {
		t.Error("an empty alias")
	}
	g := Remove(q, 1)
	if len(g.Tables) != 2 || len(g.Tables[1].On) != 0 || len(g.Columns) != 1 || len(g.Sort) != 0 || len(g.Groups) != 0 {
		t.Errorf("%+v", g)
	}
	if len(q.Tables) != 3 || len(q.Tables[2].On) != 2 {
		t.Error("the query it started from changed")
	}
	if first := Remove(tables("customers", "orders"), 0); sqlOf(t, "postgres", first) != "SELECT *\nFROM \"orders\"" {
		t.Errorf("%+v", first)
	}
}

// Athena compares a column only with a literal of its type.
func TestAthenaLiterals(t *testing.T) {
	q := tables("customers")
	q.Groups = []Group{{Filters: []Filter{{Table: "customers", Name: "born", Op: ">", Value: "2024-01-01"}, {Table: "customers", Name: "id", Op: "IN", Value: "1,2"}, {Table: "customers", Name: "name", Op: "=", Value: "5"}}}}
	got, _, err := SQL("athena", q, func(_, c string) (db.Column, bool) {
		return db.Column{Type: map[string]string{"born": "date", "id": "bigint", "name": "varchar(9)"}[c]}, true
	})
	if err != nil || !strings.Contains(got, `"born" > DATE '2024-01-01'`) || !strings.Contains(got, `"id" IN (1, 2)`) || !strings.Contains(got, `"name" = '5'`) {
		t.Errorf("%s %v", got, err)
	}
}

// An Oracle CHAR ends in blanks: the suffix is looked for before them, and = needs no help with a literal.
func TestOracleCharSuffix(t *testing.T) {
	q := tables("customers")
	q.Groups = []Group{{Filters: []Filter{{Table: "customers", Name: "c", Op: "Has suffix", Value: "b"}, {Table: "customers", Name: "v", Op: "Has suffix", Value: "b"}, {Table: "customers", Name: "c", Op: "=", Value: "ab"}}}}
	got, _, err := SQL("oracle", q, func(_, c string) (db.Column, bool) {
		return db.Column{Type: map[string]string{"c": "CHAR(5)", "v": "VARCHAR2(5)"}[c]}, true
	})
	if err != nil || !strings.Contains(got, `RTRIM(TO_CHAR("c")) LIKE '%b'`) || !strings.Contains(got, `  AND TO_CHAR("v") LIKE '%b'`) || !strings.Contains(got, `"c" = 'ab'`) {
		t.Errorf("%s %v", got, err)
	}
}

// PostgreSQL has no order for json and the like: the builder sorts them by their text, as the table view does.
func TestSortByText(t *testing.T) {
	sql := func(dialect, typ string, distinct bool) (string, error) {
		q := Query{Tables: []Table{{Name: "t", Alias: "t"}}, Sort: []Sort{{Table: "t", Name: "j", Desc: true}}, Distinct: distinct}
		got, _, err := SQL(dialect, q, func(string, string) (db.Column, bool) { return db.Column{Name: "j", Type: typ}, true })
		return got[strings.LastIndex(got, "\n")+1:], err
	}
	for _, c := range [][3]string{{"postgres", "json", `ORDER BY CAST("j" AS TEXT) DESC`}, {"postgres", "point[]", `ORDER BY CAST("j" AS TEXT) DESC`}, {"postgres", "jsonb", `ORDER BY "j" DESC`}, {"mysql", "json", "ORDER BY `j` DESC"}} {
		if got, err := sql(c[0], c[1], false); err != nil || got != c[2] {
			t.Errorf("%v: %s %v", c, got, err)
		}
	}
	if _, err := sql("postgres", "json", true); err == nil || !strings.Contains(err.Error(), "cannot be sorted with Distinct") {
		t.Errorf("distinct: %v", err)
	}
	if got, err := sql("postgres", "jsonb", true); err != nil || got != `ORDER BY "j" DESC` {
		t.Errorf("distinct jsonb: %s %v", got, err)
	}
}

// A 32-bit column is compared with the value as text, which is read as its type, or with the exact value it holds.
func TestSinglePrecision(t *testing.T) {
	for _, c := range [][4]string{{"postgres", "real", "1.1", "'1.1'"}, {"postgres", "double precision", "1.1", "1.1"}, {"clickhouse", "Nullable(Float32)", "1.1", "'1.1'"}, {"clickhouse", "Float64", "1.1", "1.1"},
		{"mysql", "float", "1.1", "1.100000023841858"}, {"mysql", "float(7,4) unsigned", "19.99", "19.989999771118164"}, {"mysql", "float", "2.5", "2.5"}, {"mysql", "float", "1.09999999999", "1.09999999999"}, {"mysql", "double", "1.1", "1.1"}, {"sqlite", "REAL", "1.1", "1.1"}} {
		q := Query{Tables: []Table{{Name: "t", Alias: "t"}}, Groups: []Group{{Filters: []Filter{{Table: "t", Name: "f", Op: "=", Value: c[2]}}}}}
		got, _, err := SQL(c[0], q, func(string, string) (db.Column, bool) { return db.Column{Name: "f", Type: c[1]}, true })
		if err != nil || !strings.HasSuffix(got, " = "+c[3]) {
			t.Errorf("%v: %s %v", c, got, err)
		}
	}
}

// A filter compares with a column as the filter bar does, for the types that text is not simply compared with.
func TestFiltersKnowTheColumn(t *testing.T) {
	cols := map[string]db.Column{"b": {Type: "binary(16)"}, "r": {Type: "RAW(16)"}, "none": {}, "j": {Type: "json"}, "m": {Type: "json", JSONText: true}, "s": {Type: "varchar(9)"}, "v": {Type: "tinyint(1)"}}
	types := func(_, c string) (db.Column, bool) { col, ok := cols[c]; return col, ok }
	for _, c := range []struct{ dialect, col, agg, op, val, want string }{
		{"mysql", "b", "", "=", `\x0aff`, "`b` = X'0aff'"},
		{"mssql", "b", "", "IN", `\x0aff, x`, "[b] IN (0x0aff, 'x')"},
		{"mssql", "s", "", "=", "日本 €", "[s] = N'日本 €'"},
		{"mssql", "s", "", "Contains", "é", `CAST([s] AS NVARCHAR(MAX)) LIKE N'%é%' ESCAPE '\'`},
		{"oracle", "r", "", "=", `\x0aff`, `"r" = HEXTORAW('0aff')`},
		{"sqlite", "none", "", ">", "1", `CASE WHEN typeof("none") IN ('integer', 'real') THEN "none" > 1 ELSE "none" > '1' END`},
		{"sqlite", "none", "", "=", "1", `"none" IN ('1', 1)`},
		{"sqlite", "none", "max", "=", "1", `MAX("none") IN ('1', 1)`},
		{"sqlite", "none", "count", "=", "1", `COUNT("none") = 1`},
		{"sqlite", "unknown", "", ">", "1", `"unknown" > '1'`},
		{"sqlite", "s", "", "=", "1", `"s" = '1'`},
		{"mysql", "j", "", "=", "5", "`j` = CAST('5' AS JSON)"},
		{"mysql", "m", "", "=", "5", "`m` = '5'"},
		{"mysql", "v", "", "=", "true", "`v` = 1"},
		{"mysql", "v", "max", "<>", "false", "MAX(`v`) <> 0"},
		{"mysql", "v", "sum", ">", "1", "SUM(`v`) > 1"},
		{"postgres", "j", "", "<>", "a", `CAST("j" AS jsonb) <> '"a"'`},
	} {
		q := Query{Tables: []Table{{Name: "t", Alias: "t"}}, Columns: []Column{{Table: "t", Name: "s"}}, Groups: []Group{{Filters: []Filter{{Table: "t", Name: c.col, Agg: c.agg, Op: c.op, Value: c.val}}}}}
		got, _, err := SQL(c.dialect, q, types)
		if err != nil || !strings.HasSuffix(got, " "+c.want) {
			t.Errorf("%s %s %s %s: %s, %v, want %s", c.dialect, c.col, c.op, c.val, got, err, c.want)
		}
	}
}
