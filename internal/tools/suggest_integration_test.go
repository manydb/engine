package tools

import (
	"context"
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
)

const suggestPG = `DROP SCHEMA IF EXISTS "Sug ix" CASCADE; CREATE SCHEMA "Sug ix"; SET search_path = "Sug ix";
CREATE TABLE customers (id int PRIMARY KEY, email varchar(80) NOT NULL, city text, "Tier" int);
INSERT INTO customers SELECT g, 'u'||g||'@x.io', 'c'||(g%50), g%3 FROM generate_series(1,20000) g;
CREATE TABLE orders (id int PRIMARY KEY, customer_id int NOT NULL, status text NOT NULL, "Region" int, total numeric, created_at timestamp NOT NULL, note jsonb);
INSERT INTO orders SELECT g, 1+(g::bigint*7919)%20000, CASE WHEN g%100=0 THEN 'open' ELSE 'paid' END, g%400, (g::bigint*31)%1000, timestamp '2020-01-01' + (g::bigint*37%300000)*interval '10 minutes', '{}' FROM generate_series(1,300000) g;
CREATE TABLE tiny (id int PRIMARY KEY, a int); INSERT INTO tiny SELECT g, g FROM generate_series(1,200) g;
ANALYZE;`

const suggestMy = "DROP DATABASE IF EXISTS `Sug ix`; CREATE DATABASE `Sug ix`; SET cte_max_recursion_depth=1000000;" +
	"CREATE TABLE `Sug ix`.customers (id int PRIMARY KEY, email varchar(80) NOT NULL, city varchar(20), `Tier` int);" +
	"INSERT INTO `Sug ix`.customers WITH RECURSIVE s(g) AS (SELECT 1 UNION ALL SELECT g+1 FROM s WHERE g<20000) SELECT g, concat('u',g,'@x.io'), concat('c',g%50), g%3 FROM s;" +
	"CREATE TABLE `Sug ix`.orders (id int PRIMARY KEY, customer_id int NOT NULL, status varchar(10) NOT NULL, `Region` int, total decimal(10,2), created_at datetime NOT NULL, note json);" +
	"INSERT INTO `Sug ix`.orders WITH RECURSIVE s(g) AS (SELECT 1 UNION ALL SELECT g+1 FROM s WHERE g<300000) SELECT g, 1+(g*7919)%20000, if(g%100=0,'open','paid'), g%400, (g*31)%1000, '2020-01-01' + INTERVAL ((g*37%300000)*10) MINUTE, '{}' FROM s;" +
	"CREATE TABLE `Sug ix`.tiny (id int PRIMARY KEY, a int); INSERT INTO `Sug ix`.tiny WITH RECURSIVE s(g) AS (SELECT 1 UNION ALL SELECT g+1 FROM s WHERE g<200) SELECT g,g FROM s;" +
	"ANALYZE TABLE `Sug ix`.customers, `Sug ix`.orders, `Sug ix`.tiny;"

type suggestCase struct {
	sql  string
	want []string // table(columns) in order; none = nothing to suggest
}

// Every suggestion is created, and the same statement is planned again: the planner must use it.
func testSuggest(t *testing.T, driver, env, url, setup, use string, cases []suggestCase) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	if u := os.Getenv(env); u != "" {
		url = u
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	drv, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := drv.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dialect := s.Caps().Dialect
	run := func(sql string) *db.Result {
		t.Helper()
		var res *db.Result
		for _, st := range db.Split(dialect, sql) {
			if res, err = s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%.200s: %v", st.Text, err)
			}
		}
		return res
	}
	var stmts []db.Statement // in one go: a pool may hand SET to another connection than the statement after it
	for _, st := range db.Split(dialect, setup) {
		stmts = append(stmts, db.Statement{Text: st.Text})
	}
	if err := s.Apply(ctx, stmts); err != nil {
		t.Fatal(err)
	}
	if driver == config.Postgres {
		defer run(`DROP SCHEMA "Sug ix" CASCADE`)
	} else {
		defer run("DROP DATABASE `Sug ix`")
		if err := s.UseDatabase(ctx, use); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			sql := tc.sql
			explain := db.ExplainStatement(s.Caps().ExplainMode(), sql)
			res := run(explain)
			got, err := SuggestIndexes(ctx, s, driver, sql, res)
			if err != nil {
				t.Fatal(err)
			}
			var have []string
			for _, g := range got {
				have = append(have, g.Table+"("+strings.Join(g.Columns, ",")+")")
				t.Log(g.SQL, "--", g.Reason)
			}
			if strings.Join(have, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("got %v, want %v", have, tc.want)
			}
			for _, g := range got {
				run(g.SQL)
				name := strings.SplitN(strings.NewReplacer(`"`, "`").Replace(g.SQL), "`", 3)[1]
				if driver == config.MySQL {
					run("ANALYZE TABLE " + strings.TrimSuffix(strings.SplitN(strings.SplitN(g.SQL, " ON ", 2)[1], " (", 2)[0], ";"))
				}
				plan := planText(run(explain))
				if !strings.Contains(plan, name) {
					t.Errorf("the planner does not use %s:\n%s", name, plan)
				}
				if again, err := SuggestIndexes(ctx, s, driver, sql, run(explain)); err != nil || len(again) > 0 && again[0].SQL == g.SQL {
					t.Errorf("suggested again: %v %v", again, err)
				}
			}
			for _, g := range got {
				name := strings.SplitN(strings.NewReplacer(`"`, "`").Replace(g.SQL), "`", 3)[1]
				if driver == config.MySQL {
					run("DROP INDEX `" + name + "` ON " + g.Table)
				} else {
					run(`DROP INDEX "Sug ix"."` + name + `"`)
				}
			}
		})
	}
}

func planText(r *db.Result) string {
	var sb strings.Builder
	for _, row := range r.Rows {
		if b, ok := row[0].([]byte); ok {
			sb.Write(b)
		} else if s, ok := row[0].(string); ok {
			sb.WriteString(s)
		}
	}
	return sb.String()
}

func TestSuggestIndexesPostgres(t *testing.T) {
	testSuggest(t, config.Postgres, "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", suggestPG, "", []suggestCase{
		{`select * from "Sug ix".orders where customer_id = 5 and total > 10`, []string{"orders(customer_id)"}},
		{`select * from "Sug ix".orders where "Region" = 100 and total between 1 and 9`, []string{"orders(Region,total)"}},
		{`select * from "Sug ix".orders o where o.created_at > '2025-09-01' and lower(o.status) = 'open'`, []string{"orders(created_at)"}},
		{`select * from "Sug ix".orders o where status = 'paid' order by created_at desc limit 5`, []string{"orders(status,created_at)"}},
		{`select id from "Sug ix".orders order by total desc, created_at limit 5`, []string{"orders(total,created_at)"}},
		{`select * from "Sug ix".customers c join "Sug ix".orders o on o.customer_id = c.id where c.email = 'u5@x.io'`, []string{"orders(customer_id)", "customers(email)"}},
		{`select * from "Sug ix".customers c left join "Sug ix".orders o on o.customer_id = c.id where c.id = 7`, []string{"orders(customer_id)"}},
		{`update "Sug ix".orders set total = 1 where customer_id = 5`, []string{"orders(customer_id)"}},
		{`select * from "Sug ix".orders where status = 'paid'`, nil},              // most of the table
		{`select * from "Sug ix".orders where total * 2 = 10`, nil},               // an expression
		{`select * from "Sug ix".orders where status = 'open' or total = 1`, nil}, // OR
		{`select * from "Sug ix".orders where note = '{"a":1}'`, nil},             // jsonb
		{`select * from "Sug ix".orders where id = 5`, nil},                       // the primary key
		{`select * from "Sug ix".tiny where a = 5`, nil},                          // tiny
		{`select * from "Sug ix".orders order by created_at`, nil},                // all rows
		{`select count(*) from "Sug ix".orders o join "Sug ix".customers c on c.id = o.customer_id`, nil},
	})
}

func TestSuggestIndexesMySQL(t *testing.T) {
	testSuggest(t, config.MySQL, "MANYDB_TEST_ROOT_URL_MYSQL", "mysql://root:root@127.0.0.1:53306/", suggestMy, "Sug ix", []suggestCase{
		{"select * from orders where customer_id = 5 and total > 10", []string{"orders(customer_id,total)"}},
		{"select * from `Sug ix`.orders AS o where o.status = 'it''s' and o.`Region` in (1, 2)", []string{"orders(status,Region)"}},
		{"select * from orders o where status = 'paid' order by created_at desc limit 5", []string{"orders(status,created_at)"}},
		{"select id from orders order by total desc, created_at limit 5", []string{"orders(total,created_at)"}},
		{"select * from customers c join orders o on o.customer_id = c.id where c.email = 'u5@x.io'", []string{"orders(customer_id)"}},
		{"select * from customers c left join orders o on o.customer_id = c.id where c.email = 'u5@x.io'", []string{"orders(customer_id)", "customers(email)"}},
		{"update orders set total = 1 where customer_id = 5", []string{"orders(customer_id)"}},
		{"select * from orders where total * 2 = 10", nil},
		{"select * from orders where status = 5", nil}, // text compared as numbers
		{"select * from orders where status = 'open' or total = 1", nil},
		{"select * from orders where id = 5", nil},
		{"select * from tiny where a = 5", nil},
		{"select * from orders order by created_at", nil},
		{"select * from orders where status like '%a'", nil},
		{"select count(*) from orders o join customers c on c.id = o.customer_id", nil},
	})
}
