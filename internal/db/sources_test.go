package db

import (
	"slices"
	"strings"
	"testing"
)

func TestResultSources(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt, names string
		hidden               string // the places (from 0) that show email
	}{
		{"postgres", `SELECT email AS e, email, name FROM users`, "e,email,name", "0,1"},
		{"postgres", `SELECT u.email e, u.name n FROM users u`, "e,n", "0"},
		{"postgres", `SELECT max("u"."email") AS "m", count(*) AS n FROM users u GROUP BY u.id HAVING count(email) > 1`, "m,n", "0"},
		{"postgres", `SELECT DISTINCT substr(email, 1, 3), upper(name) FROM users`, "substr,upper", "0"},
		{"postgres", `SELECT id, email || '' FROM users`, "id,?column?", "1"},
		{"postgres", `SELECT 'email', email.name, email(name), length('x') email_len FROM email`, "?column?,name,email2,email_len", ""},
		{"postgres", `SELECT CASE WHEN id = 1 THEN email END x, id::text y FROM users`, "x,y", "0"},
		{"postgres", `SELECT *, email AS e, id AS i FROM users`, "id,name,email,e,i", "2,3"},
		{"postgres", `SELECT email AS e, u.* FROM users u`, "e,id,name", "0"},
		{"postgres", `SELECT * FROM (SELECT email AS e, id FROM users) t`, "e,id", "0"},
		{"postgres", "SELECT * FROM (SELECT lower(email), id FROM users\n) AS \"manydb_page\" LIMIT 5 OFFSET 5", "odd,id", "0"},
		{"postgres", `WITH a AS (SELECT email AS e, id FROM users) SELECT a.e AS z, id FROM a`, "z,id", "0"},
		{"postgres", `SELECT t.e AS f FROM (SELECT email AS e FROM users) t JOIN x ON true`, "f", "0"},
		{"postgres", `SELECT name FROM a UNION ALL SELECT email FROM users`, "name", "0"},
		{"postgres", `(SELECT name FROM a) UNION (SELECT email FROM users)`, "name", "0"},
		{"postgres", `(SELECT id, email AS e FROM users LIMIT 2) ORDER BY 1`, "id,e", "1"},
		{"postgres", `((SELECT name FROM a) UNION (SELECT email FROM users) LIMIT 3) OFFSET 1`, "name", "0"},
		{"postgres", `WITH a AS (SELECT 1) (SELECT name FROM b UNION SELECT email FROM users) LIMIT 1`, "name", "0"},
		{"mysql", `(SELECT id, name FROM users) LIMIT 1`, "id,name", ""},
		{"postgres", `UPDATE users SET name = '' RETURNING id, email AS e`, "id,e", "1"},
		{"postgres", `SELECT k.offset AS limit, k.offset, email AS e FROM k`, "limit,offset,e", "2"},
		{"mysql", `SELECT offset, email e FROM k LIMIT 5`, "offset,e", "1"},
		{"postgres", `EXPLAIN SELECT email FROM users`, "QUERY PLAN", ""},
		{"postgres", `SELECT id, name FROM users WHERE email LIKE '%x%' ORDER BY email`, "id,name", ""},
		{"mssql", `SELECT [o].[email] AS [e m], [o].[id] AS [it's] FROM [users] AS [o]`, "e m,it's", "0"},
		{"mssql", `SELECT TOP 5 e = email, id FROM users`, "e,id", "0"},
		{"mysql", "SELECT `email` 'e', \"email\" x FROM users", "e,x", "0"},
		{"elasticsearch", `SELECT email.keyword AS k, user.email.raw r, name FROM people`, "k,r,name", "0,1"},
		{"elasticsearch", `SELECT TOP 5 UPPER(email) AS u, COUNT(*) c FROM people GROUP BY u`, "u,c", "0"},
		{"athena", `SELECT email.domain AS d, "id" FROM users`, "d,id", "0"},
		{"influxsql", `SELECT date_bin(INTERVAL '1 hour', time) AS t, max(u.email) FROM users u GROUP BY 1`, "t,max(u.email)", "1"},
		{"influxql", `SELECT email AS e, n FROM air`, "time,e,n", "1"},
		{"influxql", `SELECT mean(n), mean("email") FROM air GROUP BY city`, "city,time,mean,mean_1", "2,3"}, // both are a mean,
		{"influxql", `SELECT n, time, last(email) FROM air`, "time,n,last", "2"},
		{"influxql", `SELECT 2 * email * n FROM air`, "time,email_n", "1"},
		{"influxql", `SELECT mean(*) FROM air`, "time,mean_email,mean_n", "1"},
		{"influxql", `SELECT max(/ema.*/) FROM air`, "time,max_email", "1"},
		{"influxql", `SELECT * FROM air`, "time,email,n,work_email", "1"},
		{"influxql", `SELECT * FROM (SELECT mean(n), mean(email) FROM air)`, "time,mean,mean_1", "1,2"},
		{"influxql", `SELECT email AS e FROM air WHERE city = 'O\'Hare' AND note =~ /it's/`, "time,e", "1"},
		{"influxql", "SELECT n -- '\r, email AS e FROM air", "time,n,e", "2"},
		{"influxql", `SELECT n*1.5AS x, email AS e FROM air GROUP BY /it's/`, "time,x,e", "2"},
		{"postgres", "", "a", ""},
	} {
		var got []string
		sources, ok := ResultSources(c.dialect, c.stmt, strings.Split(c.names, ","))
		if !ok {
			t.Errorf("%s\n  cannot be followed", c.stmt)
		}
		for i, from := range sources {
			if slices.ContainsFunc(from, func(s string) bool { return strings.EqualFold(s, "email") }) {
				got = append(got, string(rune('0'+i)))
			}
		}
		if strings.Join(got, ",") != c.hidden {
			t.Errorf("%s\n  hides %v, want %s", c.stmt, got, c.hidden)
		}
	}
}

// A * with changes, new names for the columns of a table, VALUES, a UNION and expressions without a name (#723). email is what a
// place leads to, ? a column that is not known. The servers' side is in internal/tools (TestMaskFollowsEveryName).
func TestResultSourcesBehindStars(t *testing.T) {
	for _, c := range []struct{ dialect, stmt, names, want string }{
		{"duckdb", "SELECT * REPLACE (upper(email) AS name) FROM c", "id,name", "1 email"},
		{"bigquery", "SELECT * EXCEPT (email) REPLACE (UPPER(email) AS name) FROM c", "id,name", "1 email"},
		{"snowflake", "SELECT * EXCLUDE (id, x) REPLACE (UPPER(email) AS name) RENAME (email AS e) FROM c", "name,e,z", "0 email,1 email"},
		{"snowflake", "SELECT * ILIKE '%a%' EXCLUDE id RENAME email AS e, 1 FROM c", "e,z,1", "0 email"},
		{"bigquery", "SELECT t.* EXCEPT (email), 1 AS n FROM c t", "id,name,n", ""},
		{"bigquery", "SELECT * FROM a EXCEPT DISTINCT SELECT email FROM c", "id", ""},
		{"clickhouse", "SELECT * EXCEPT email REPLACE(lower(email) AS id) APPLY(toString), name FROM c", "x,y,name", "0 ?,1 ?"},
		{"duckdb", "FROM c SELECT id, upper(email)", "id,upper(email)", "1 email"},
		{"duckdb", "FROM c", "id,name", ""},
		{"duckdb", "SELECT id, min(COLUMNS(*)) FROM c", "id,a,b", "1 ?,2 ?"},
		{"duckdb", "SELECT #2, id FROM c", "x,id", "0 ?"},
		{"snowflake", "SELECT $2, id FROM c", "x,id", "0 ?"},
		{"postgres", "SELECT a, b FROM c AS t(a, b)", "a,b", "0 ?,1 ?"},
		{"postgres", "SELECT a, id FROM c t(a) JOIN o ON f(a, id) = 1 WHERE x IN (a, id)", "a,id", "0 ?"},
		{"postgres", "SELECT a, b FROM (SELECT id, email FROM c) t(a, b)", "a,b", "1 email"},
		{"postgres", "WITH t(a, b) AS MATERIALIZED (SELECT id, email FROM c) SELECT a, b FROM t", "a,b", "1 email"},
		{"postgres", "SELECT count(*), 5 AS n FROM c t(a, b)", "count,n", ""},
		{"postgres", "SELECT sum(o.total) OVER (w), row_number() OVER (PARTITION BY id) FROM o WINDOW w AS (ORDER BY id)", "sum,row_number", ""},
		{"postgres", "VALUES (1, 2), (3, (SELECT email FROM c))", "column1,column2", "1 email"},
		{"postgres", "SELECT * FROM (SELECT ('a' || email)::int4range FROM c) x, o", "int4range,total", "0 email,1 email"},
		{"postgres", "SELECT x.total, x.text FROM (SELECT total, email::text || 'a' FROM c) x", "total,text", "1 email"},
		{"postgres", "SELECT id, name FROM a UNION ALL SELECT * FROM c", "id,name", "0 ?,1 ?"},
		{"postgres", "SELECT x, y FROM (SELECT id AS x, 1 AS y FROM a UNION SELECT email, 2 FROM c) t", "x,y", "0 email"},
		{"postgres", "SELECT * FROM a WHERE id IN (SELECT lower(email) FROM c) AND EXISTS (SELECT upper(email) FROM c)", "id,name", ""},
		{"postgres", "SELECT id, (x).* FROM c", "id,a,b", ""},
		{"postgres", "SELECT id FROM c WHERE lower(email) = 'a'", "id,more", "0 email,1 email"}, // two columns where the list has one: it is read wrong
		{"mssql", "SELECT TOP 5 *, UPPER(email) FROM c", "id,name,", "2 email"},
		{"mssql", "DECLARE @a int = 1; SELECT a, b FROM (SELECT id, email FROM c) t(a, b)", "a,b", "1 email"},
		{"mssql", "SELECT v FROM (SELECT name FROM u) t UNPIVOT (v FOR n IN (name)) p", "v", ""}, // #929: v is no new name for the first column of t
		{"mssql", "SELECT id, v, n FROM c UNPIVOT (v FOR n IN ([name], x)) AS p", "id,v,n", ""},
		{"mssql", "SELECT v, n FROM (SELECT id, UPPER(email) AS e FROM c) t UNPIVOT (v FOR n IN (e)) p", "v,n", "0 email"},
		{"mssql", "WITH q(a, b) AS (SELECT * FROM c) SELECT v FROM q UNPIVOT (v FOR n IN (a)) p", "v", "0 ?"},
		{"snowflake", "SELECT a, x FROM c PIVOT (SUM(total) FOR status IN ('n')) AS p (a, x)", "a,x", "0 ?,1 ?"}, // #962
		{"oracle", "WITH q(a, b) AS (SELECT id, email FROM c) SELECT v, w, n FROM q UNPIVOT INCLUDE NULLS ((v, w) FOR n IN ((a, b) AS 'x'))", "v,w,n", "0 email,1 email"},
		{"mysql", "SELECT x.* FROM (SELECT lower(email) FROM c) x STRAIGHT_JOIN o", "lower(email),total", "0 email,1 email"},
		{"clickhouse", "WITH upper(email) AS e, 5 AS n SELECT e, n FROM c", "e,n", "0 email"},
		{"sqlite", `SELECT "lower(email)", id FROM (SELECT lower(email), id FROM c)`, "lower(email),id", "0 email"},
	} {
		from, ok := ResultSources(c.dialect, c.stmt, strings.Split(c.names, ","))
		var got []string
		for i, f := range from {
			for id, mark := range map[string]string{UnknownSource: "?", "email": "email"} {
				if slices.Contains(f, id) {
					got = append(got, string(rune('0'+i))+" "+mark)
				}
			}
		}
		if strings.Join(got, ",") != c.want || !ok {
			t.Errorf("%s: %s\n  leads to %v %v, want %s", c.dialect, c.stmt, got, ok, c.want)
		}
	}
}

// What cannot be read or goes too deep is not followed, and the caller hides everything (#627).
func TestResultSourcesNotCertain(t *testing.T) {
	deep := strings.Repeat("(", 5000)
	for _, stmt := range []string{"SELECT 'unfinished", "(SELECT id", "(SELECT id FROM t ORDER BY 1", "SELECT id FROM t UNION (SELECT email", deep, deep + "SELECT email FROM t" + strings.Repeat(") LIMIT 1", 5000), "SELECT * FROM " + strings.Repeat("(SELECT * FROM ", 1001) + "t" + strings.Repeat(")", 1001)} {
		for _, d := range []string{"postgres", "mysql", "sqlite", "mssql", "duckdb", "influxql"} {
			if _, ok := ResultSources(d, stmt, []string{"id"}); ok && d != "mssql" && d != "influxql" { // these two name everything in the text instead
				t.Errorf("%s: %.60s is certain", d, stmt)
			}
		}
	}
	for _, stmt := range []string{"SELECT id, email AS e FROM t; -- done", "SELECT 1; SELECT id, email AS e FROM t"} {
		if from, ok := ResultSources("postgres", stmt, []string{"id", "e"}); !ok || !slices.Contains(from[1], "email") {
			t.Errorf("%s: %q %v", stmt, from, ok)
		}
	}
}

// Where a string or a comment ends decides which column a result shows: the masks go by it.
func TestResultSourcesReadStringsLikeTheServer(t *testing.T) {
	for _, c := range [][2]string{
		{"mysql", `SELECT 'a\'', email AS x, ''`}, {"mysql+plain", `SELECT 'a\', email AS x, ''`}, {"mysql+ansi", `SELECT "a\", email AS x, ''`}, {"mysql", "SELECT 1 # it's\n, email AS x, ''"}, {"mysql", "SELECT 1, /*!40000 email AS x */"},
		{"postgres", `SELECT E'a\'', email AS x, ''`}, {"postgres", "SELECT $$it's$$, email AS x, ''"}, {"postgres", "SELECT 1 /* /* */ ' */, email AS x, ''"}, {"postgres", "SELECT 1 -- '\r, email AS x, ''"}, {"postgres+escapes", `SELECT 'a\'', email AS x, ''`},
		{"clickhouse", `SELECT 'a\'', email AS x, ''`}, {"oracle", "SELECT q'[it's]', email AS x, ''"}, {"bigquery", "SELECT '''it's''', email AS x, ''"}, {"mssql", "SELECT 1 /* /* */ ' */, email AS x, ''"}, {"sqlite", `SELECT 'a\', email AS x, ''`},
	} {
		if got, ok := ResultSources(c[0], c[1], []string{"a", "x", "b"}); !ok || !slices.Contains(got[1], "email") {
			t.Errorf("%s: %s: x comes from %q", c[0], c[1], got)
		}
	}
}

// A block or a T-SQL batch has several select lists, and a result may come from each of them (#387).
func TestResultSourcesInBatches(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		names         []string
	}{
		{"mssql", "DECLARE @n int = 1; SELECT email AS e FROM users WHERE id = @n", []string{"e"}},
		{"mssql", "DECLARE @n int = 1 SELECT UPPER(email) FROM users WHERE id = @n SELECT 1, 2", []string{""}},
		{"mssql", "IF 1 = 1 SELECT email AS e FROM users ELSE SELECT 1 AS e", []string{"e"}},
		{"mssql", "BEGIN SELECT 1 AS a; SELECT CASE WHEN 1 = 1 THEN email END AS e, id AS x FROM users END", []string{"e", "x"}},
		{"mssql", "SELECT 1 AS a, 2 AS b SELECT email AS e FROM users", []string{"e"}},
		{"mssql", "SELECT 1 AS a WITH c AS (SELECT email AS m FROM users) SELECT m AS e FROM c", []string{"e"}},
		{"mssql", "DECLARE @n int; SELECT 1 AS e UNION ALL SELECT email FROM users WITH (NOLOCK)", []string{"e"}},
		{"mssql", "UPDATE users SET a = 8 OUTPUT deleted.email z WHERE id = 1", []string{"z"}},
		{"mssql", "UPDATE users SET a = 8 OUTPUT deleted.email z, inserted.id FROM users u", []string{"z", "id"}},
		{"mssql", "INSERT INTO users (email, a) OUTPUT inserted.email AS n2, inserted.a VALUES ('secret', 8)", []string{"n2", "a"}},
		{"mssql", "INSERT users (email) OUTPUT [inserted].[email] [n2] DEFAULT VALUES", []string{"n2"}},
		{"mssql", "INSERT users (email) OUTPUT inserted.email n2 SELECT 'a'", []string{"n2"}},
		{"mssql", "DELETE FROM users OUTPUT deleted.email + '!', deleted.id WHERE a = 1", []string{"", "id"}},
		{"mssql", "DELETE users OUTPUT CASE WHEN 1 = 1 THEN deleted.email ELSE '' END, 1 UPDATE t SET a = 1, b = 2", []string{"", ""}},
		{"mssql", "DELETE users OUTPUT deleted.*, deleted.email + '!', deleted.*", []string{"", "id", "", "id", "x"}},
		{"mssql", "DELETE users OUTPUT deleted.id INTO @t OUTPUT deleted.email z", []string{"z"}},
		{"mssql", "MERGE users AS t USING (SELECT 1 id) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = 8 OUTPUT inserted.email nm, $action;", []string{"nm", "$action"}},
		{"mssql", "BEGIN TRY SELECT [email] AS [e] FROM users END TRY BEGIN CATCH SELECT 1 END CATCH", []string{"e"}},
		{"mssql", "DECLARE @n int; SELECT e FROM (SELECT email AS e FROM users) x", []string{"e"}},
		{"mysql", "IF 1 THEN SELECT email AS e FROM users; END IF", []string{"e"}},
		{"mysql", "BEGIN NOT ATOMIC SELECT 1; SELECT IF(1, email, 2) AS e FROM users; END", []string{"e"}},
		{"bigquery", "BEGIN SELECT 1; SELECT email AS e FROM users; END", []string{"e"}},
		{"bigquery", "DECLARE x STRING DEFAULT (SELECT email FROM users LIMIT 1); SELECT x AS e", []string{"e"}},
		{"bigquery", "DECLARE x STRING; SET x = (SELECT UPPER(`email`) FROM users LIMIT 1); SELECT 1, x", []string{"f0_"}},
		{"snowflake", "BEGIN LET x := (SELECT email FROM users LIMIT 1); RETURN x; END", []string{"anonymous block"}},
		{"snowflake", `DECLARE r RESULTSET DEFAULT (SELECT "email" AS e FROM users); BEGIN RETURN TABLE(r); END`, []string{"E"}},
		{"snowflake", "WITH p AS PROCEDURE() RETURNS STRING AS BEGIN SELECT email INTO :x FROM users; RETURN x; END CALL p()", []string{"P"}},
	} {
		got, ok := ResultSources(c.dialect, c.stmt, c.names)
		if !ok || !slices.Contains(got[0], "email") {
			t.Errorf("%s: the first column does not lead to email: %q", c.stmt, got)
		}
		if len(got) > 1 && slices.Contains(got[1], "email") {
			t.Errorf("%s: %q", c.stmt, got)
		}
	}
}

// FROM t PIVOT (...) and UNPIVOT (...) bring a masked value out under another name: then nothing of the result is certain.
func TestReshapedAfterFrom(t *testing.T) {
	masked := func(n string) bool { return strings.EqualFold(n, "email") }
	for _, c := range []struct {
		dialect, stmt string
		want          Reshape
	}{
		{"mssql", "SELECT * FROM (SELECT 1 AS id, 'a@b' AS email) t PIVOT (MAX(email) FOR id IN ([1])) p", Reshape{All: true}},
		{"mssql", "SELECT * FROM u UNPIVOT (v FOR n IN ([Email])) p", Reshape{All: true}},
		{"mssql", "SELECT * FROM u pivot/* x */(MAX(\"email\") FOR id IN ([1])) p", Reshape{All: true}},
		{"mssql", "DECLARE @a int = 1; WITH q AS (SELECT email AS e, id FROM u) SELECT [1] AS x FROM q PIVOT (MAX(e) FOR id IN ([1])) p", Reshape{All: true}},
		{"mssql", "SELECT * FROM (SELECT id, name FROM u) t PIVOT (MAX(name) FOR id IN ([1])) p", Reshape{}},
		{"mssql", "SELECT id, email AS pivot FROM u", Reshape{}},
		{"mssql", "SELECT id, 'PIVOT (' AS x, email FROM u -- UNPIVOT (", Reshape{}},
		{"mssql", "SELECT * FROM u PIVOT (MAX(name) FOR id IN ([1])) p WHERE name = 'email'", Reshape{}},
		{"mssql", "SELECT * FROM u PIVOT (MAX(e) FOR id IN ([1])) p WHERE a = 'open", Reshape{All: true}},
		{"mssql", "SELECT id, email AS n FROM u WHERE id = 1 FOR JSON PATH", Reshape{All: true}},
		{"mssql", "SELECT * FROM u FOR/**/XML RAW", Reshape{All: true}},
		{"mssql", "SELECT TOP 5 u.*\nFROM u\nFOR\nJSON AUTO", Reshape{All: true}},
		{"mssql", "SELECT (SELECT * FROM u FOR JSON PATH) j", Reshape{All: true}},
		{"mssql", "SELECT id, a * 2 AS b, count(*) c FROM u GROUP BY id FOR JSON PATH", Reshape{}},
		{"mssql", "SELECT id, 'email' AS b FROM u FOR XML PATH('email')", Reshape{}},
		{"mssql", "SELECT id, email, 'FOR JSON PATH' AS x FROM u -- FOR XML RAW", Reshape{}},
		{"mssql", "SELECT * FROM u FOR JSON PATH, ROOT('it", Reshape{All: true}},
		{"oracle", "SELECT * FROM u PIVOT XML (MAX(email) FOR id IN (ANY))", Reshape{All: true}},
		{"oracle", "SELECT * FROM u UNPIVOT INCLUDE NULLS (v FOR n IN (email))", Reshape{All: true}},
		{"bigquery", "SELECT * FROM u UNPIVOT EXCLUDE NULLS (v FOR n IN (`email`))", Reshape{All: true}},
		{"snowflake", "SELECT * FROM u PIVOT (COUNT(id) FOR email IN (ANY))", Reshape{All: true, Names: true}},
		{"snowflake", "SELECT * FROM u UNPIVOT (v FOR n IN (email))", Reshape{All: true}},
		{"postgres", "SELECT pivot (email) FROM u", Reshape{}},
		// #962: a new name on the way to the PIVOT
		{"mssql", "WITH q(a, b) AS (SELECT * FROM u) SELECT [1] FROM q PIVOT (MAX(b) FOR a IN ([1])) p", Reshape{All: true}},
		{"mssql", "SELECT * FROM (SELECT * FROM u) t(a, b) PIVOT (MAX(b) FOR a IN ([1])) p", Reshape{All: true}},
		{"mssql", "SELECT 1 AS one; WITH q(a, b) AS (SELECT id, UPPER(email) FROM u) SELECT [1] FROM q PIVOT (COUNT(a) FOR b IN ([1])) p", Reshape{All: true}},
		{"mssql", "WITH q(a, b, c) AS (SELECT id, name, email FROM u) SELECT [1] FROM (SELECT a, b FROM q) t PIVOT (MAX(b) FOR a IN ([1])) p", Reshape{All: true}}, // names email
		{"mssql", "WITH q(a, b) AS (SELECT id, name FROM u) SELECT [1] FROM q PIVOT (MAX(b) FOR a IN ([1])) p", Reshape{}},
		{"mssql", "SELECT * FROM (SELECT * FROM u) t PIVOT (MAX(name) FOR id IN ([1])) p", Reshape{}},
		{"oracle", "WITH q(a, b) AS (SELECT * FROM u) SELECT * FROM q PIVOT (MAX(b) FOR a IN (1 AS x))", Reshape{All: true}},
		{"bigquery", "WITH q AS (SELECT * REPLACE (id AS id) FROM u) SELECT * FROM q PIVOT (MAX(name) FOR id IN (1))", Reshape{}},
		{"snowflake", "WITH q(a, b) AS (SELECT * FROM u) SELECT * FROM q PIVOT (MAX(a) FOR b IN (ANY))", Reshape{All: true, Names: true}},
		{"duckdb", "WITH q(a, b) AS (SELECT * FROM u) PIVOT q ON a USING max(b)", Reshape{All: true, Names: true}},
		{"duckdb", "SELECT * FROM (SELECT * FROM u) t(a, b) PIVOT (max(b) FOR a IN (1))", Reshape{All: true, Names: true}},
		{"duckdb", "WITH q(a, b) AS (SELECT id, name FROM u) PIVOT q ON a USING max(b)", Reshape{}},
	} {
		if got := Reshaped(c.dialect, c.stmt, masked); got != c.want {
			t.Errorf("%s: %s: %+v, want %+v", c.dialect, c.stmt, got, c.want)
		}
	}
}
