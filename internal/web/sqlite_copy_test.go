package web

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
)

// A schema diff's statements run in the editor: when the copy cannot be filled it goes again, so they can be run once more.
func TestFailedCopyIsDropped(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	path := "/api/sessions/" + e.open()
	run := func(sql string) string {
		return fmt.Sprint(e.ok("POST", path+"/exec", map[string]any{"text": sql, "confirmed": true})["results"])
	}
	plan := `CREATE TABLE "manydb_new_a" (v text NOT NULL); INSERT INTO "manydb_new_a" ("v") SELECT "v" FROM "a"; DROP TABLE "a"; ALTER TABLE "manydb_new_a" RENAME TO "a"`
	run("CREATE TABLE a (v text); INSERT INTO a VALUES ('x'), (NULL)")
	const said = `The copy "manydb_new_a" was dropped again.`
	if got := run(plan); !strings.Contains(got, said) {
		t.Fatal(got)
	}
	if resp, _ := io.ReadAll(e.post(path+"/exec/stream", map[string]any{"text": plan, "confirmed": true}).Body); !strings.Contains(string(resp), "was dropped again.") {
		t.Fatal(string(resp))
	}
	if got := run(plan + strings.Repeat("; SELECT 1", summarizeOver)); !strings.Contains(got, said) { // as a summary
		t.Fatal(got)
	}
	run("UPDATE a SET v = 'y' WHERE v IS NULL")
	if got := run(plan + "; SELECT group_concat(v) FROM a"); !strings.Contains(got, "x,y") {
		t.Fatal(got)
	}
}
