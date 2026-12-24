package db

import (
	"strings"
	"testing"
)

func TestUseTarget(t *testing.T) {
	for in, want := range map[string]string{
		"USE foo": "foo", "use `my db`;": "my db", "  Use\nbar ;": "bar", "-- go\nUSE beta": "beta", "/* a */ use /* b */ beta -- c": "beta",
		"# x\nuse beta;": "beta", "USE [my db]": "my db", "use [a]]b];": "a]b", `USE "my db"`: "my db", "use `a``b`": "a`b",
	} {
		if got, ok := UseTarget(in); !ok || got != want {
			t.Errorf("UseTarget(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"USER()", "SELECT 1", "use", "USE beta SELECT 1", "/* a */ DROP TABLE t /* b */ use beta", "-- use beta", "USE beta; DROP TABLE t"} {
		if got, ok := UseTarget(in); ok {
			t.Errorf("UseTarget(%q) = %q, want none", in, got)
		}
	}
}

func TestSwitchesDatabase(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"mysql", "-- x\nUSE beta", true}, {"mssql", "use [beta]", true}, {"clickhouse", "USE beta", true}, {"cql", "USE ks", true}, {"mongo", "use beta", true},
		{"redis", "SELECT 2", true}, {"mysql", "SELECT 2", false}, {"snowflake", "USE beta", false}, {"postgres", "SET search_path TO app", false},
	} {
		if got := SwitchesDatabase(c.dialect, c.stmt); got != c.want {
			t.Errorf("SwitchesDatabase(%s, %q) = %v", c.dialect, c.stmt, got)
		}
	}
}

func TestLostSetting(t *testing.T) {
	for _, c := range []struct{ dialect, text, want string }{
		{"postgres", "SET search_path TO app", "looks for its tables where it did before"},
		{"postgres", "SELECT 1; SET ROLE app;", "looks for its tables where it did before"},
		{"postgres", "SET statement_timeout = 0", "Pin the tab"},
		{"mysql", "SET @a = 1", "Pin the tab"},
		{"mysql", "SET GLOBAL max_connections = 10", ""},
		{"mysql", "SET PASSWORD = 'x'", ""},
		{"mysql", "SET autocommit = 0", ""},
		{"postgres", "SET search_path TO app; SELECT 1", ""},
		{"postgres", "BEGIN", ""},
		{"sqlite", "SET x = 1", ""},
	} {
		got := LostSetting(c.dialect, Split(c.dialect, c.text))
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("LostSetting(%s, %q) = %q", c.dialect, c.text, got)
		}
	}
}

func TestChangesObjects(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"postgres", "create table t(id int)", true}, {"postgres", "/* a */ DROP VIEW v", true}, {"postgres", "ALTER TABLE t RENAME TO u", true},
		{"mysql", "RENAME TABLE a TO b", true}, {"postgres", "SELECT * INTO u FROM t", true}, {"mysql", "CALL p()", true}, {"postgres", "COMMIT", true},
		{"postgres", "SELECT 1", false}, {"postgres", "INSERT INTO t VALUES (1)", false}, {"mysql", "UPDATE t SET a = 1", false}, {"postgres", "BEGIN", false},
		{"mongo", "db.a.drop()", true}, {"mongo", "db.a.find()", false},
	} {
		if got := ChangesObjects(c.dialect, c.stmt); got != c.want {
			t.Errorf("ChangesObjects(%s, %q) = %v", c.dialect, c.stmt, got)
		}
	}
}

func TestHaltsRun(t *testing.T) {
	for stmt, want := range map[string]bool{
		"-- schema diff: 5 statements\nCREATE TABLE \"manydb_new_e\"(a)": true, `INSERT INTO "manydb_new_e" ("a") SELECT "a" FROM "e"`: true,
		`DROP TABLE "e"`: false, `ALTER TABLE "manydb_new_e" RENAME TO "e"`: false, `INSERT INTO e VALUES (1)`: false,
	} {
		if got := HaltsRun("sqlite", stmt); got != want {
			t.Errorf("%s: %v", stmt, got)
		}
	}
	for stmt, want := range map[string]bool{
		`INSERT INTO "main"."e" ("a") SELECT "a" FROM "main"."manydb_old_e"`: true, `ALTER TABLE "main"."e" RENAME TO "manydb_old_e"`: false, `DROP TABLE "main"."manydb_old_e"`: false, `INSERT INTO e VALUES (1)`: false,
	} {
		if got := HaltsRun("duckdb", stmt); got != want {
			t.Errorf("%s: %v", stmt, got)
		}
	}
	if got := NotRun("sqlite", `INSERT INTO "manydb_new_e" SELECT 1`, 2); got != "The 2 statements after it were not run: the table would have been dropped without a copy of its rows." {
		t.Error(got)
	}
}
