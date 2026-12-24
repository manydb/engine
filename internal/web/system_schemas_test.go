package web

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// engine#913: the server's own schemas have a list of their own, which only the sidebar reads, and only with the setting.
func TestSystemSchemasOfTheSidebar(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := newEnvCfg(t, "", func(c *config.Config) { c.Sidebar.LoadSystemSchemas = on })
		p := "/api/sessions/" + e.open()
		got, _ := e.ok("GET", p+"/schemas", nil)["system"].([]any)
		if on != (len(got) == 1) {
			t.Errorf("setting %v: %v", on, got)
		}
		rows := func(schema string) any {
			return e.ok("POST", p+"/rows", map[string]any{"ref": db.ObjRef{Schema: schema, Name: "t1", Kind: db.KindTable}})["editable"]
		}
		if rows("pg_catalog") != false || rows("public") != true {
			t.Error("a table of the server is read-only, one of the user is not")
		}
	}
}

func TestParitySystemTables(t *testing.T) {
	src := os.Getenv("MANYDB_WEB_SRC")
	if src == "" {
		src = filepath.Join("..", "..", "..", "web")
	}
	b, err := os.ReadFile(filepath.Join(src, "src", "utils", "system.ts"))
	if err != nil {
		t.Skip("this version of the web app has no utils/system.ts")
	}
	but := regexp.MustCompile(`!/(.+?)/\.test\(schema`).FindSubmatch(b)
	if but == nil {
		t.Fatal("utils/system.ts does not say which schemas are left out")
	}
	temp, rules := regexp.MustCompile(string(but[1])), map[string]*regexp.Regexp{}
	for _, m := range regexp.MustCompile(`(?m)^  (\w+): /(.+)/,$`).FindAllStringSubmatch(string(b), -1) {
		rules[m[1]] = regexp.MustCompile(m[2])
	}
	for _, dialect := range []string{"postgres", "duckdb", "mssql", "snowflake", "oracle", "mysql", "clickhouse"} {
		for _, s := range []string{"pg_catalog", "pg_extension", "pg_temp_3", "pg", "information_schema", "INFORMATION_SCHEMA", "crdb_internal", "public", "my_pg_x", "sys", "SYS", "system"} {
			if web := rules[dialect] != nil && rules[dialect].MatchString(s) && !temp.MatchString(s); web != db.SystemTables(dialect, s) {
				t.Errorf("%s, %s: the browser says %v", dialect, s, web)
			}
		}
	}
	if !strings.Contains(string(b), strings.TrimPrefix(db.SystemNote("x"), "x")) {
		t.Error("the two UIs say it in other words")
	}
}
