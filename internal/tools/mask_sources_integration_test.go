package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/duckdb"
	"manydb/internal/guard"
)

// maskedStatements are run on the engines named in on (s SQLite, d DuckDB, p PostgreSQL, m MySQL, c ClickHouse) with email masked. C is
// customers (id, email, name), O is orders (id, customer, total). None may show an address, and those with a name show it.
var maskedStatements = []struct {
	on, stmt string
	name     bool
}{
	{"d", "SELECT * REPLACE (upper(email) AS name) FROM C", false}, {"c", "SELECT * REPLACE (upper(email) AS name) FROM C", false}, {"c", "SELECT * REPLACE upper(email) AS name FROM C", false}, {"dc", "SELECT * REPLACE (upper(name) AS id) FROM C", true},
	{"d", "SELECT * RENAME (email AS e) FROM C", true}, {"d", "SELECT * RENAME email AS e FROM C", true}, {"d", "SELECT e, name FROM (SELECT * RENAME (email AS e) FROM C)", true}, {"d", "SELECT * EXCLUDE (id) RENAME (email AS e) FROM C", true},
	{"d", "SELECT * EXCLUDE (email) FROM C", true}, {"d", "SELECT * EXCLUDE email FROM C", true}, {"c", "SELECT * EXCEPT (email) FROM C", true}, {"c", "SELECT * EXCEPT email FROM C", true}, {"c", "SELECT * EXCEPT (id), upper(email) FROM C", true},
	{"d", "SELECT * EXCLUDE (id), upper(email) FROM C", true}, {"c", "SELECT * APPLY(toString) FROM C", false}, {"c", "SELECT * EXCEPT (id) APPLY(upper) FROM C", false}, {"d", "SELECT * LIKE 'n%' FROM C", true},
	{"dc", "FROM C SELECT upper(email)", false}, {"dc", "FROM C SELECT name, upper(email)", true}, {"d", "FROM C", true}, {"d", "FROM (SELECT upper(email), name FROM C)", true}, {"d", "FROM (SELECT upper(email), name FROM C) SELECT *", true}, {"dc", "WITH a AS (SELECT upper(email) AS e, name FROM C) FROM a SELECT e, name", true},
	{"d", "SELECT COLUMNS('ema.*') || '' AS x FROM C", false}, {"d", "SELECT COLUMNS('ema.*') FROM C", false}, {"d", "SELECT upper(COLUMNS(* EXCLUDE (id))) FROM C", false}, {"d", "SELECT COLUMNS('(.*)') AS 'x_\\1' FROM C", false}, {"dc", "SELECT COLUMNS('nam.*') FROM C", true},
	{"d", "SELECT x_email FROM (SELECT COLUMNS('(.*)') AS 'x_\\1' FROM C)", false}, {"d", "SELECT COLUMNS(lambda c: c LIKE 'n%') FROM C", true}, {"c", "SELECT COLUMNS('ema') APPLY(upper) FROM C", false}, {"d", "SELECT coalesce(*COLUMNS(* EXCLUDE (id))) FROM C", false},
	{"dp", "SELECT e FROM C t(i, e, n)", false}, {"dp", "SELECT * FROM C AS t(i, e, n)", false}, {"dpm", "SELECT * FROM (SELECT email, name FROM C) t(a, b)", true}, {"dpm", "SELECT a, b FROM (SELECT email, name FROM C) AS t(a, b)", true}, {"dp", "SELECT count(*), 'Ann' FROM C t(i, e, n)", true},
	{"dpms", "WITH t(a, b) AS (SELECT email, name FROM C) SELECT a, b FROM t", true}, {"dpms", "WITH t(a, b) AS (SELECT name, email FROM C) SELECT b, a FROM t", true}, {"dpms", "WITH t(a, b, c) AS (SELECT * FROM C) SELECT b FROM t", false}, {"dpms", "WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t WHERE n < 3) SELECT n, 'Ann' FROM t", true},
	{"p", "SELECT x FROM C, LATERAL (VALUES (email), (name)) v(x)", false}, {"p", "SELECT g, 'Ann' FROM generate_series(1, 2) AS g(g)", true}, {"p", "SELECT a, o, 'Ann' FROM unnest(ARRAY[1, 2]) WITH ORDINALITY AS u(a, o)", true}, {"p", "SELECT u.a FROM C, unnest(ARRAY[email]) WITH ORDINALITY AS u(a, o)", false},
	{"sdp", "VALUES ((SELECT email FROM C LIMIT 1))", false}, {"sdp", "VALUES (1, 'x'), (2, (SELECT max(email) FROM C))", false}, {"m", "VALUES ROW((SELECT max(email) FROM C))", false}, {"sdp", "VALUES ('Ann')", true},
	{"sdp", "SELECT * FROM (VALUES ((SELECT max(email) FROM C))) v, (SELECT 'Ann' n) w", true}, {"sp", "SELECT column1 FROM (VALUES ((SELECT max(email) FROM C))) v", false}, {"d", "SELECT col0 FROM (VALUES ((SELECT max(email) FROM C))) v", false},
	{"sdpm", "SELECT * FROM (SELECT upper(email) FROM C) x, (SELECT 1) y", false}, {"sdpm", "SELECT x.* FROM (SELECT lower(email), name FROM C) x JOIN C c ON 1 = 1", true}, {"sdpmc", "SELECT * FROM (SELECT lower(email) FROM C) x CROSS JOIN O", false}, {"sdp", "SELECT x.*, 1 FROM (SELECT CAST('a' || email AS text), name FROM C) x", true},
	{"p", "SELECT x.*, 1 FROM (SELECT ('a' || email)::int8range::text FROM C WHERE false) x", false}, {"p", "SELECT x.*, 1 FROM (SELECT ('a' || email)::bpchar FROM C) x", false}, {"p", "SELECT bpchar FROM (SELECT ('a' || email)::char(99) FROM C) x", false}, {"p", "SELECT text FROM (SELECT ('a' || email)::text FROM C) x", false},
	{"sd", `SELECT "upper(email)" FROM (SELECT upper(email) FROM C)`, false}, {"m", "SELECT `upper(email)` FROM (SELECT upper(email) FROM C) x", false}, {"sdpmc", "SELECT c.*, upper(email), c.* FROM C c", false}, {"sdpmc", "SELECT c.*, upper(name), c.* FROM C c", true},
	{"sdpmc", "SELECT id, name, name AS x FROM C UNION ALL SELECT * FROM C", false}, {"sdpmc", "SELECT x FROM (SELECT name AS x FROM C UNION ALL SELECT email FROM C) t", false}, {"sdpmc", "SELECT name, x FROM (SELECT name, 'a' AS x FROM C UNION ALL SELECT name, email FROM C) t", true}, {"sdpmc", "SELECT * FROM C UNION ALL SELECT id, name, email FROM C", false},
	{"d", "SELECT name FROM C UNION ALL BY NAME SELECT upper(email) AS name FROM C", false}, {"d", "SELECT * FROM C UNION BY NAME SELECT * FROM C", true}, {"sdpmc", "SELECT * FROM C EXCEPT SELECT 9, 'x', 'y'", true},
	{"d", "SELECT #2 FROM C", false}, {"c", "WITH upper(email) AS e SELECT e, name FROM C", true}, {"c", "WITH (SELECT max(email) FROM C) AS e SELECT e", false}, {"c", "SELECT length(upper(email) AS e), e, name FROM C", true}, {"c", "SELECT untuple((email, name)) FROM C", false},
	{"p", "WITH x AS (UPDATE C SET name = name RETURNING email AS e, name) SELECT e, name FROM x", true}, {"ps", "UPDATE C SET name = name RETURNING *, upper(email)", true}, {"d", "SELECT x: upper(email), name FROM C", true}, {"d", "SELECT x, name FROM (SELECT x: upper(email), name FROM C)", true},
	// nothing here comes near the masked column
	{"sdpmc", "SELECT c.name, o.total FROM C c JOIN O o ON o.customer = c.id", true}, {"sdpmc", "SELECT * FROM C WHERE id IN (SELECT min(customer) FROM O)", true}, {"sdpm", "SELECT * FROM C WHERE email = (SELECT min(lower(email)) FROM C)", true}, {"sdpmc", "SELECT * FROM (SELECT * FROM C) t", true},
	{"sdpmc", "SELECT name, count(*) FROM C GROUP BY name ORDER BY 2", true}, {"sdpmc", "SELECT * FROM (SELECT count(*) FROM O) a, C", true}, {"sdpmc", "WITH a AS (SELECT id, name FROM C) SELECT * FROM a UNION ALL SELECT 5, 'x'", true}, {"sdpm", "SELECT * FROM C c JOIN O o ON o.customer = c.id", true},
}

func TestMaskFollowsEveryName(t *testing.T) {
	ctx := context.Background()
	for _, e := range []struct{ key, name, env, url string }{
		{"s", config.SQLite, "", ""}, {"d", config.DuckDB, "", ""}, {"p", config.Postgres, "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"},
		{"m", config.MySQL, "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb"}, {"c", config.ClickHouse, "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb"},
	} {
		t.Run(e.name, func(t *testing.T) {
			var raw db.Session
			if e.url != "" {
				raw = openURL(t, e.env, e.url)
			} else {
				if _, err := osexec.LookPath("duckdb"); err != nil && e.key == "d" {
					t.Skip("the duckdb command-line tool is not installed")
				}
				d, err := db.Lookup(e.name)
				if err == nil {
					raw, err = d.Open(ctx, config.Connection{Driver: e.name, Database: filepath.Join(t.TempDir(), "t.db")}, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
			}
			s, err := guard.Wrap(raw, config.Connection{Name: "c", Mask: []string{"email"}}, guard.Options{})
			if err != nil {
				t.Fatal(err)
			}
			c := fmt.Sprintf("mask_%d", rand.IntN(1e9))
			on := func(q string) string {
				return regexp.MustCompile(`\b[CO]\b`).ReplaceAllStringFunc(q, func(t string) string { return c + "_" + strings.ToLower(t) })
			}
			defer raw.Exec(ctx, on("DROP TABLE C"), 0)
			defer raw.Exec(ctx, on("DROP TABLE O"), 0)
			engine := map[bool]string{true: " ENGINE = Memory"}[e.key == "c"]
			for _, q := range []string{"CREATE TABLE C (id int, email varchar(20), name varchar(20))" + engine, "CREATE TABLE O (id int, customer int, total int)" + engine, "INSERT INTO C VALUES (1, 'ann@x.io', 'Ann'), (2, 'bob@x.io', 'Bob')", "INSERT INTO O VALUES (1, 1, 5), (2, 2, 6)"} {
				if _, err := raw.Exec(ctx, on(q), 0); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			for _, m := range maskedStatements {
				if !strings.Contains(m.on, e.key) {
					continue
				}
				r, err := s.Exec(ctx, on(m.stmt), 0)
				if err != nil {
					t.Errorf("%s: %v", m.stmt, err)
					continue
				}
				text := fmt.Sprint(r.Columns, r.Rows, r.Message)
				if strings.Contains(strings.ToLower(text), "@x.io") {
					t.Errorf("%s shows an address: %s", m.stmt, text)
				}
				if got := strings.Contains(strings.ToLower(text), "ann"); got != m.name {
					t.Errorf("%s: a name is shown %v, want %v: %s", m.stmt, got, m.name, text)
				}
			}
		})
	}
}
