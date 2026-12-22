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
		{"postgres", `UPDATE users SET name = '' RETURNING id, email AS e`, "id,e", "1"},
		{"postgres", `SELECT k.offset AS limit, k.offset, email AS e FROM k`, "limit,offset,e", "2"},
		{"mysql", `SELECT offset, email e FROM k LIMIT 5`, "offset,e", "1"},
		{"postgres", `EXPLAIN SELECT email FROM users`, "QUERY PLAN", ""},
		{"postgres", `SELECT id, name FROM users WHERE email LIKE '%x%' ORDER BY email`, "id,name", ""},
		{"mssql", `SELECT [o].[email] AS [e m], [o].[id] AS [it's] FROM [users] AS [o]`, "e m,it's", "0"},
		{"mssql", `SELECT TOP 5 e = email, id FROM users`, "e,id", "0"},
		{"mysql", "SELECT `email` 'e', \"email\" x FROM users", "e,x", "0"},
		{"mysql", "SELECT 'unfinished", "a", ""},
		{"postgres", "", "a", ""},
		{"postgres", "SELECT (((", "a", ""},
	} {
		var got []string
		for i, from := range ResultSources(c.dialect, c.stmt, strings.Split(c.names, ",")) {
			if slices.ContainsFunc(from, func(s string) bool { return strings.EqualFold(s, "email") }) {
				got = append(got, string(rune('0'+i)))
			}
		}
		if strings.Join(got, ",") != c.hidden {
			t.Errorf("%s\n  hides %v, want %s", c.stmt, got, c.hidden)
		}
	}
}
