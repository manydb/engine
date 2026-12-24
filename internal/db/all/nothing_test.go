package all

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"

	_ "manydb/internal/db/cassandra"
	_ "manydb/internal/db/dynamodb"
	_ "manydb/internal/db/elastic"
	_ "manydb/internal/db/libsql"
	_ "manydb/internal/db/mongo"
	_ "manydb/internal/db/redis"
)

// #932: a statement that holds nothing answers so, on every driver and also on a connection of its own.
func execsNothing(t *testing.T, url string) {
	ctx := context.Background()
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	on := map[string]db.Session{"shared": s}
	if p, ok := s.(db.Pinner); ok {
		if on["pinned"], err = p.Pin(ctx); err != nil {
			t.Fatal(err)
		}
		defer on["pinned"].Close()
	}
	texts := []string{"", " \n", "\u00a0", "\u200b\u3000"}
	switch l := s.Caps().Lexer(); l {
	case "redis":
		texts = append(texts, "# a comment")
	case "mongo":
		texts = append(texts, "// a comment", "/* a */ ;")
	default:
		texts = append(texts, "-- a comment", "/* a */", ";", "\u00a0/* a */\u00a0;")
	}
	for name, s := range on {
		for _, text := range texts {
			res, err := s.Exec(ctx, text, 10)
			if err != nil || res == nil || res.HasRows || res.Message != "Nothing to run" {
				t.Errorf("%s: %q: %+v, %v", name, text, res, err)
			}
			if res, _, err = db.ExecCursor(ctx, s, text, 10); err != nil || res == nil || res.HasRows {
				t.Errorf("%s: %q with a cursor: %+v, %v", name, text, res, err)
			}
		}
	}
}

func TestNothingToRun(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { execsNothing(t, "sqlite://"+t.TempDir()+"/t.db") })
	t.Run("duckdb", func(t *testing.T) {
		if _, err := exec.LookPath("duckdb"); err != nil {
			t.Skip("no duckdb tool")
		}
		execsNothing(t, "duckdb://"+t.TempDir()+"/t.duckdb")
	})
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		return
	}
	for env, url := range map[string]string{
		"POSTGRES": "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "COCKROACH": "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable",
		"MYSQL": "mysql://manydb:manydb@127.0.0.1:53306/manydb", "MARIADB": "mariadb://manydb:manydb@127.0.0.1:53307/manydb",
		"CLICKHOUSE": "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", "REDIS": "redis://:manydb@127.0.0.1:56379/0",
		"MONGODB": "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin", "DYNAMODB": "dynamodb://manydb:manydb@127.0.0.1:58000/?region=us-east-1",
		"LIBSQL": "libsql://127.0.0.1:58080", "MSSQL": "", "ORACLE": "", "CASSANDRA": "", "ELASTICSEARCH": "",
	} {
		if v := os.Getenv("MANYDB_TEST_URL_" + env); v != "" {
			url = v
		}
		if url != "" {
			t.Run(env, func(t *testing.T) { execsNothing(t, url) })
		}
	}
}

var execRe = regexp.MustCompile(`(?ms)^func \(s \*?\w+\) Exec\(ctx context\.Context, stmt string, limit int\) \(\*db\.Result, error\) \{\n(.*?)^\}`)

// The drivers whose servers are not here: each Exec asks first, or hands the statement to one that does.
func TestEveryExecAsksForNothing(t *testing.T) {
	files, err := filepath.Glob("../*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range execRe.FindAllStringSubmatch(string(b), -1) {
			found++
			if !strings.Contains(m[1], "db.NothingToRun(") && !strings.Contains(m[1], "s.session.Exec(ctx, stmt, limit)") {
				t.Errorf("%s: Exec does not ask db.NothingToRun", f)
			}
		}
	}
	if found < 11 {
		t.Errorf("found %d Exec methods, want at least 11", found)
	}
}
