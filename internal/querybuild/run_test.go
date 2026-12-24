package querybuild

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
)

func TestRunSQLite(t *testing.T) {
	runOn(t, config.Connection{Name: "b", Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "b.db")})
}

func TestRunServers(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	for env, url := range map[string]string{"MANYDB_TEST_URL_POSTGRES": "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "MANYDB_TEST_URL_MYSQL": "mysql://manydb:manydb@127.0.0.1:53306/manydb", "MANYDB_TEST_URL_MARIADB": "mariadb://manydb:manydb@127.0.0.1:53307/manydb"} {
		t.Run(env, func(t *testing.T) {
			if u := os.Getenv(env); u != "" {
				url = u
			}
			c, err := config.ParseURL(url)
			if err != nil {
				t.Fatal(err)
			}
			runOn(t, c)
		})
	}
}

// runOn builds queries over real tables, with the joins the database's own foreign keys suggest, and compares rows.
func runOn(t *testing.T, c config.Connection) {
	ctx := context.Background()
	drv, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := drv.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	drop := func() {
		for _, n := range []string{"qb_bills", "qb_people", "qb_orgs"} {
			s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0)
		}
	}
	t.Cleanup(func() { drop(); s.Close() })
	sameAsFilterBar(t, s) // after the line above: its tables go before the session does
	drop()
	for _, stmt := range []string{
		"CREATE TABLE qb_orgs (region varchar(10) NOT NULL, nr int NOT NULL, title varchar(40), PRIMARY KEY (region, nr))",
		"CREATE TABLE qb_people (id int PRIMARY KEY, name varchar(40), boss int, region varchar(10), org int, FOREIGN KEY (boss) REFERENCES qb_people (id), FOREIGN KEY (region, org) REFERENCES qb_orgs (region, nr))",
		"CREATE TABLE qb_bills (id int PRIMARY KEY, person int, total decimal(10,2), status varchar(20), FOREIGN KEY (person) REFERENCES qb_people (id))",
		`INSERT INTO qb_orgs VALUES ('eu', 1, 'North'), ('us', 1, 'West')`,
		`INSERT INTO qb_people VALUES (1, 'Ann', NULL, 'eu', 1), (2, 'Bob O''Neil', 1, 'us', 1), (3, '100%', 1, NULL, NULL)`,
		`INSERT INTO qb_bills VALUES (1, 1, 5, 'paid'), (2, 1, 100, 'new'), (3, 2, 9, 'paid')`,
	} {
		if _, err := s.Exec(ctx, stmt, 0); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	dialect := s.Caps().Dialect
	info := func(ref db.ObjRef) Info {
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		fks, err := s.ForeignKeys(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		return Info{cols, fks}
	}
	people, bills, orgs := "qb_people", "qb_bills", "qb_orgs"
	col := func(t, n string) Column { return Column{Table: t, Name: n} }
	for _, tc := range []struct {
		name   string
		tables []string
		f      func(*Query)
		want   string // rows split by |, values by comma
	}{
		{"inner join", []string{people, bills}, func(q *Query) {
			q.Columns, q.Sort = []Column{col(people, "name"), col(bills, "id")}, []Sort{{Table: bills, Name: "id", Desc: true}}
		}, "Bob O'Neil,3|Ann,2|Ann,1"},
		{"left join from the other side", []string{people, bills}, func(q *Query) {
			q.Tables[1].Join = "left"
			q.Columns = []Column{col(people, "name")}
			q.Groups = []Group{{Filters: []Filter{{Table: bills, Name: "id", Op: "IS NULL"}}}}
		}, "100%"},
		{"right join", []string{bills, people}, func(q *Query) {
			q.Tables[1].Join = "right"
			q.Columns = []Column{col(people, "id"), {Table: bills, Name: "id", Agg: "count"}}
			q.Sort = []Sort{{Table: people, Name: "id"}}
		}, "1,2|2,1|3,0"},
		{"composite key", []string{people, orgs}, func(q *Query) {
			q.Columns, q.Sort = []Column{col(people, "id"), col(orgs, "title")}, []Sort{{Table: people, Name: "id"}}
		}, "1,North|2,West"},
		{"self join", []string{people, people}, func(q *Query) {
			q.Columns = []Column{col(people, "name"), col(people+"_2", "name")}
			q.Sort = []Sort{{Table: people + "_2", Name: "id"}}
		}, "Ann,Bob O'Neil|Ann,100%"},
		{"sum compares as a number", []string{people, bills}, func(q *Query) { // 105 > 9 is false as text
			q.Columns = []Column{col(people, "name"), {Table: bills, Name: "*", Agg: "count"}}
			q.Groups = []Group{{Filters: []Filter{{Table: bills, Name: "total", Agg: "sum", Op: ">", Value: "9"}, {Table: bills, Name: "total", Agg: "max", Op: ">", Value: "9"}}}}
		}, "Ann,2"},
		{"OR group and an AND group", []string{bills}, func(q *Query) {
			q.Columns, q.Sort = []Column{col(bills, "id")}, []Sort{{Table: bills, Name: "id"}}
			q.Groups = []Group{{Or: true, Filters: []Filter{{Table: bills, Name: "id", Op: "=", Value: "1"}, {Table: bills, Name: "id", Op: "=", Value: "2"}}}, {Filters: []Filter{{Table: bills, Name: "status", Op: "=", Value: "paid"}}}}
		}, "1"},
		{"values are text, not SQL", []string{people}, func(q *Query) {
			q.Or = true
			q.Columns, q.Sort = []Column{col(people, "id")}, []Sort{{Table: people, Name: "id"}}
			q.Groups = []Group{{Filters: []Filter{{Table: people, Name: "name", Op: "=", Value: "x' OR '1'='1"}}}, {Filters: []Filter{{Table: people, Name: "name", Op: "=", Value: "Bob O'Neil"}}}, {Filters: []Filter{{Table: people, Name: "name", Op: "Has suffix", Value: "0%"}}}}
		}, "2|3"},
		{"distinct with a limit", []string{bills}, func(q *Query) {
			q.Distinct, q.Limit = true, 1
			q.Columns, q.Sort = []Column{col(bills, "status")}, []Sort{{Table: bills, Name: "status", Desc: true}}
		}, "paid"},
		{"cross join", []string{orgs, bills}, func(q *Query) { q.Columns = []Column{{Table: bills, Name: "*", Agg: "count"}} }, "6"},
	} {
		var q Query
		for _, n := range tc.tables {
			q = Add(q, db.ObjRef{Name: n, Kind: db.KindTable}, info)
		}
		tc.f(&q)
		text, _, err := SQL(dialect, q, TypesOf(q, info))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		r, err := s.Exec(ctx, text, 100)
		if err != nil {
			t.Errorf("%s: %v\n%s", tc.name, err, text)
			continue
		}
		var rows []string
		for _, row := range r.Rows {
			var vals []string
			for _, v := range row {
				vals = append(vals, fmt.Sprint(v))
			}
			rows = append(rows, strings.Join(vals, ","))
		}
		if got := strings.Join(rows, "|"); got != tc.want {
			t.Errorf("%s: %s, want %s\n%s", tc.name, got, tc.want, text)
		}
	}
	if dialect != "mysql" { // people without an organisation and organisations without people
		q := Add(Add(Query{}, db.ObjRef{Name: bills}, info), db.ObjRef{Name: people}, info)
		q.Tables[1].Join = "full"
		q.Columns = []Column{{Table: people, Name: "*", Agg: "count"}}
		text, _, _ := SQL(dialect, q, nil)
		if r, err := s.Exec(ctx, text, 10); err != nil || fmt.Sprint(r.Rows[0][0]) != "4" {
			t.Errorf("full join: %v %v", r, err)
		}
	}
}

// sameAsFilterBar: a filter of the builder finds the rows that the filter bar finds, in the columns where text is not
// simply compared (bytes, JSON, a computed column on SQLite).
func sameAsFilterBar(t *testing.T, s db.Session) {
	ctx, dialect := context.Background(), s.Caps().Dialect
	const name = "qb_types"
	s.Exec(ctx, "DROP VIEW IF EXISTS qb_types_v", 0)
	s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0)
	t.Cleanup(func() { s.Exec(ctx, "DROP VIEW IF EXISTS qb_types_v", 0); s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0) })
	bytes := map[string]string{"postgres": "bytea", "mysql": "binary(3)", "sqlite": "blob"}[dialect]
	lit := map[string]string{"postgres": `'\x0102ff'`}[dialect]
	if lit == "" {
		lit = "X'0102ff'"
	}
	for _, stmt := range []string{
		"CREATE TABLE " + name + " (id int PRIMARY KEY, b " + bytes + ", j json)",
		"INSERT INTO " + name + " VALUES (1, " + lit + `, '{"a": 1}'), (2, NULL, '5'), (3, NULL, '"abc"')`,
		"CREATE VIEW qb_types_v AS SELECT id, id * 5 AS n FROM " + name,
	} {
		if _, err := s.Exec(ctx, stmt, 0); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	info := func(ref db.ObjRef) Info { cols, _ := s.Columns(ctx, ref); return Info{Columns: cols} }
	if dialect == "postgres" { // no order for these types: both sort them by their text
		const sorts = "qb_types_s"
		s.Exec(ctx, "DROP TABLE IF EXISTS "+sorts, 0)
		t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+sorts, 0) })
		for _, stmt := range []string{"CREATE TABLE " + sorts + " (id int PRIMARY KEY, j json, p point, x xml, a json[])", "INSERT INTO " + sorts + ` VALUES (1, '"b"', '(3,4)', '<b/>', '{2}'), (2, '"a"', '(5,6)', '<c/>', '{1}'), (3, '"c"', '(1,2)', '<a/>', '{3}')`} {
			if _, err := s.Exec(ctx, stmt, 0); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		for _, col := range []string{"j", "p", "x", "a"} {
			q := Add(Query{}, db.ObjRef{Schema: s.CurrentSchema(), Name: sorts}, info)
			q.Columns, q.Sort = []Column{{Table: sorts, Name: "id"}}, []Sort{{Table: sorts, Name: col, Desc: true}}
			text, _, err := SQL(s.Caps().Lexer(), q, TypesOf(q, info))
			if err != nil {
				t.Fatal(err)
			}
			built, err := s.Exec(ctx, text, 100)
			if err != nil {
				t.Errorf("%s: %v", text, err)
				continue
			}
			table, err := s.Rows(ctx, db.RowQuery{ObjRef: q.Tables[0].Ref(), Columns: []string{"id"}, Sort: []db.Sort{{Column: col, Desc: true}}, Limit: 100})
			if err != nil || fmt.Sprint(built.Rows) != fmt.Sprint(table.Rows) || len(built.Rows) != 3 {
				t.Errorf("%s: %v, the table view %v %v", text, built.Rows, table, err)
			}
		}
	}
	type filter struct{ table, col, op, val, want string }
	var more []filter
	if dialect == "mysql" { // text that is no number counts as 0 there
		const flags = "qb_types_b"
		s.Exec(ctx, "DROP TABLE IF EXISTS "+flags, 0)
		t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+flags, 0) })
		for _, stmt := range []string{"CREATE TABLE " + flags + " (id int PRIMARY KEY, v boolean, b bit(1), n decimal(6,2))", "INSERT INTO " + flags + " VALUES (1, true, b'1', 1.5), (2, false, b'0', 0), (3, NULL, NULL, NULL)"} {
			if _, err := s.Exec(ctx, stmt, 0); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		for _, col := range []string{"v", "b"} {
			more = append(more, filter{flags, col, "=", "true", "[1]"}, filter{flags, col, "=", "false", "[2]"}, filter{flags, col, "=", "1", "[1]"}, filter{flags, col, "=", "0", "[2]"},
				filter{flags, col, "<>", "true", "[2]"}, filter{flags, col, "<>", "false", "[1]"}, filter{flags, col, "<>", "0", "[1]"}, filter{flags, col, "IN", "true, false", "[1 2]"}, filter{flags, col, "NOT IN", "TRUE", "[2]"},
				filter{flags, col, ">", "false", "[1]"}, filter{flags, col, "IS NULL", "", "[3]"}, filter{flags, col, "IS NOT NULL", "", "[1 2]"}, filter{flags, col, "=", "x", "refused"})
		}
		more = append(more, filter{flags, "n", "=", "x", "refused"}, filter{flags, "n", "=", "1.50", "[1]"}, filter{flags, "n", "BETWEEN", "0 AND 1", "[2]"})
	}
	if typ := map[string]string{"mysql": "float", "postgres": "real"}[dialect]; typ != "" { // a 32-bit number is not the 64-bit one it is shown as
		const floats = "qb_types_n"
		s.Exec(ctx, "DROP TABLE IF EXISTS "+floats, 0)
		t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+floats, 0) })
		// 5 and 6 are the numbers next to 1.1, 7 needs all its digits
		for _, stmt := range []string{"CREATE TABLE " + floats + " (id int PRIMARY KEY, f " + typ + ", g double precision)", "INSERT INTO " + floats + " VALUES (1, 1.1, 1.1), (2, 2.5, 2.5), (3, -19.99, -19.99), (4, NULL, NULL), (5, 1.1000001, 1.1000001), (6, 1.0999999, 1.0999999), (7, 16777216, 16777216), (8, 1.7e38, 1)"} {
			if _, err := s.Exec(ctx, stmt, 0); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		for _, f := range [][3]string{{"=", "1.1", "[1]"}, {"=", " 1.10 ", "[1]"}, {"<>", "1.1", "[2 3 5 6 7 8]"}, {"IN", "1.1, -19.99", "[1 3]"}, {"NOT IN", "1.1, 2.5", "[3 5 6 7 8]"}, {"BETWEEN", "1.1 AND 2.5", "[1 2 5]"},
			{"NOT BETWEEN", "1.1 AND 2.5", "[3 6 7 8]"}, {">", "1.1", "[2 5 7 8]"}, {">=", "1.1", "[1 2 5 7 8]"}, {"<", "1.1", "[3 6]"}, {"<=", "1.1", "[1 3 6]"}, {"=", "1.1000001", "[5]"}, {"=", "16777216", "[7]"}, {"=", "1.7e+38", "[8]"}, {"IS NULL", "", "[4]"}} {
			more = append(more, filter{floats, "f", f[0], f[1], f[2]})
		}
		more = append(more, filter{floats, "g", "=", "1.1", "[1]"}, filter{floats, "g", "<>", "2.5", "[1 3 5 6 7 8]"})
		if dialect == "mysql" { // not the nearest one; PostgreSQL reads the value as a real, which is
			more = append(more, filter{floats, "f", "=", "1.09999999999", "[]"}, filter{floats, "f", "=", "16777217", "[]"})
		}
	}
	if dialect == "sqlite" { // no boolean: true is stored as 1, and stays text next to the column
		for _, stmt := range []string{"CREATE TABLE qb_types_f (id int PRIMARY KEY, v BOOLEAN)", "INSERT INTO qb_types_f VALUES (1, true), (2, false), (3, NULL), (4, 'true'), (5, 'false')"} {
			if _, err := s.Exec(ctx, stmt, 0); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		for _, f := range [][3]string{{"=", "true", "[1 4]"}, {"=", "FALSE", "[2]"}, {"=", "false", "[2 5]"}, {"=", "1", "[1]"}, {"=", "0", "[2]"}, {"<>", "true", "[2 5]"}, {"<>", "false", "[1 4]"}, {"<>", "1", "[2 4 5]"},
			{"IN", "true, false", "[1 2 4 5]"}, {"IN", "true, 0", "[1 2 4]"}, {"NOT IN", "true", "[2 5]"}, {">", "false", "[1 4]"}, {"<", "true", "[2 5]"}, {"BETWEEN", "false AND true", "[1 2 4 5]"}, {"BETWEEN", "true AND true", "[1 4]"},
			{"IS NULL", "", "[3]"}, {"IS NOT NULL", "", "[1 2 4 5]"}, {"=", "x", "[]"}, {"<>", "x", "[1 2 4 5]"}} {
			more = append(more, filter{"qb_types_f", "v", f[0], f[1], f[2]})
		}
	}
	for _, c := range append(more, []filter{
		{name, "b", "=", `\x0102ff`, "[1]"}, {name, "b", "IN", `\x0102ff, x`, "[1]"},
		{name, "j", "=", `{"a": 1}`, "[1]"}, {name, "j", "<>", `{"a": 1}`, "[2 3]"}, {name, "j", "IN", `'{"a": 1}', 5`, "[1 2]"}, {name, "j", "=", `"abc"`, "[3]"},
		{"qb_types_v", "n", ">", "5", "[2 3]"}, {"qb_types_v", "n", "=", "15", "[3]"}, {"qb_types_v", "n", "BETWEEN", "9 AND 11", "[2]"},
	}...) {
		q := Add(Query{}, db.ObjRef{Schema: s.CurrentSchema(), Name: c.table}, info)
		q.Columns, q.Sort = []Column{{Table: c.table, Name: "id"}}, []Sort{{Table: c.table, Name: "id"}}
		q.Groups = []Group{{Filters: []Filter{{Table: c.table, Name: c.col, Op: c.op, Value: c.val}}}}
		text, _, err := SQL(s.Caps().Lexer(), q, TypesOf(q, info))
		if c.want == "refused" {
			_, rerr := s.Rows(ctx, db.RowQuery{ObjRef: q.Tables[0].Ref(), Limit: 100, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}})
			if err == nil || rerr == nil || !strings.Contains(err.Error(), "is not a number") || !strings.Contains(rerr.Error(), "is not a number") {
				t.Errorf("%s %s %s: builder %v, filter bar %v", c.col, c.op, c.val, err, rerr)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		built, err := s.Exec(ctx, text, 100)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		bar, err := s.Rows(ctx, db.RowQuery{ObjRef: q.Tables[0].Ref(), Columns: []string{"id"}, Sort: []db.Sort{{Column: "id"}}, Limit: 100, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}})
		if err != nil {
			t.Errorf("filter bar, %s %s %s: %v", c.col, c.op, c.val, err)
			continue
		}
		ids := func(r *db.Result) string {
			out := []any{}
			for _, row := range r.Rows {
				out = append(out, row[0])
			}
			return fmt.Sprint(out)
		}
		if ids(built) != c.want || ids(bar) != c.want {
			t.Errorf("%s %s %s: builder %s, filter bar %s, want %s\n%s", c.col, c.op, c.val, ids(built), ids(bar), c.want, text)
		}
	}
}
