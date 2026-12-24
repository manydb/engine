package db_test

import (
	"context"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
)

// What an engine writes with a colon or a question mark itself is no parameter, and the server takes the statement as it was typed.
func TestIntegrationColonsOfTheEngines(t *testing.T) {
	pg := []string{`SELECT '1'::int`, `SELECT (ARRAY[1,2,3])[1:2]`, `SELECT (ARRAY[1,2,3])[:2]`, `SELECT (ARRAY[1,2,3])[2:]`, `SELECT (ARRAY[1,2,3])[(1):i] FROM (SELECT 2 AS i) q`, `SELECT '{"a:b": 1}'::jsonb -> 'a:b'`, `SELECT '12:30:45'::time`,
		`SELECT jsonb_path_query('{"a:b": 1}', '$."a:b"')`}
	doc := []string{`SELECT '{"a": 1}'::jsonb ? 'a'`, `SELECT '{"a": 1}'::jsonb ?| ARRAY['a', 'b']`, `SELECT '{"a": 1}'::jsonb ?& ARRAY['a']`}
	for _, e := range []struct {
		driver, url     string
		colon, question []string
	}{
		{config.Postgres, "postgresql://manydb:manydb@127.0.0.1:55432/manydb", pg, append(doc, `SELECT '{"a": 1}'::jsonb @? '$.a'`)},
		{config.Cockroach, "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable", []string{`SELECT 0:::INT8`, `SELECT '1':::string`, `SELECT 1 ::: int + 2:::INT8`, `SELECT ARRAY[1:::INT8, 2:::INT8]:::INT8[]`, `SELECT mod(9, 4:::INT8)::int`, `SELECT '1'::int`, `SELECT '{"a:b": 1}'::jsonb -> 'a:b'`}, doc},
		{config.MySQL, "mysql://manydb:manydb@127.0.0.1:53306/manydb", []string{`SELECT @a:=1`, `SELECT @a := 1`, `SELECT JSON_EXTRACT('{"a:b": 1}', '$."a:b"')`, `SELECT '12:30:45'`}, nil},
		{config.DuckDB, "", []string{`SELECT '1'::int`, `SELECT [1,2,3][1:2]`, `SELECT [1,2,3][:2]`, `SELECT [1,2,3,4][1:4:2]`, `SELECT [1,2,3][:-1:2]`, `SELECT {'a':b} FROM (SELECT 1 AS b) q`, `SELECT x: 1`}, nil},
		{config.SQLite, "", []string{`SELECT '12:30'`, `SELECT json_extract('{"a:b": 1}', '$."a:b"')`}, nil},
	} {
		t.Run(e.driver, func(t *testing.T) {
			s := openFor(t, e.driver, e.url)
			for f, list := range map[db.ParamFormat][]string{"colon": e.colon, "question": e.question} {
				for _, q := range list {
					if got := db.Params(q, f, s.Caps().Lexer()); len(got) > 0 {
						t.Errorf("%s: asks for %q", q, got)
					}
					if _, err := s.Exec(context.Background(), q, 0); err != nil {
						t.Errorf("%s: %v", q, err)
					}
				}
			}
		})
	}
}
