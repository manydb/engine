package web

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
)

// #1060: what the browser does with a page it found by a key acts on the rows of that page, whatever came and went before it.
func TestPagesByKeyOverTheAPI(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	q := &queryTab{e: e, id: e.open()}
	path := "/api/sessions/" + q.id
	q.run("CREATE TABLE webtx (id INTEGER PRIMARY KEY, v TEXT, secret TEXT)")
	q.run("INSERT INTO webtx WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 5000) SELECT i * 10, 'v' || i, 's' || i FROM c")
	read := func(offset int, at any) map[string]any {
		t.Helper()
		return e.ok("POST", path+"/rows", map[string]any{"ref": map[string]any{"name": "webtx", "kind": "table"}, "columns": []string{"id", "v"}, "limit": 100, "offset": offset, "at": at})
	}
	first := func(r map[string]any) string { return r["cells"].([]any)[0].([]any)[0].(string) }
	r := read(0, nil) // as a browser that knows nothing of this: it gets its page by the offset
	if r["walked"] != nil || first(r) != "10" {
		t.Fatalf("%v from %s", r["walked"], first(r))
	}
	at, offset := any(nil), 0
	for range 36 {
		at, offset = r["next"], offset+100
		r = read(offset, at)
	}
	if fmt.Sprint(r["walked"]) != "map[more:true offset:3600]" || first(r) != "36010" {
		t.Fatalf("page 37: %v from %s", r["walked"], first(r))
	}
	q.run("INSERT INTO webtx VALUES (1, 'new', ''), (2, 'new', ''), (3, 'new', '')")
	q.run("DELETE FROM webtx WHERE id BETWEEN 1000 AND 1090")
	if again := read(offset, at); first(again) != "36010" {
		t.Errorf("read again it begins with %s", first(again))
	}
	if old := read(offset, nil); first(old) != "36080" {
		t.Errorf("by its offset it begins with %s", first(old))
	}

	b, _ := io.ReadAll(e.post(path+"/export", map[string]any{"mode": "page", "format": "csv", "ref": map[string]any{"name": "webtx", "kind": "table"}, "limit": 100, "offset": offset, "at": at}).Body)
	if l := strings.Split(strings.TrimSpace(string(b)), "\n"); len(l) != 101 || !strings.HasPrefix(l[1], "36010,") || !strings.HasPrefix(l[100], "37000,") {
		t.Errorf("the file has %d lines, from %.20s to %.20s", len(l), l[1], l[len(l)-1])
	}

	q.save(r, 4, "edited")
	if q.v("36050") != "edited" {
		t.Error("the edit went to another row")
	}
	// a copy with a value of the hidden column: the page is read again for it
	r = read(offset, at)
	p := e.ok("POST", path+"/plan", map[string]any{"resultId": r["resultId"], "from": []int{2}, "inserts": []any{map[string]any{"v": "v3603", "secret": "s3603"}}})
	e.ok("POST", path+"/apply", map[string]any{"planId": p["planId"], "confirmed": true})
	if got := q.run("SELECT v, secret FROM webtx WHERE id > 50000")["cells"]; fmt.Sprint(got) != "[[v3603 s3603]]" {
		t.Errorf("the copy is %v", got)
	}

	for offset > 0 {
		r = read(max(0, offset-100), r["prev"])
		if offset = int(r["walked"].(map[string]any)["offset"].(float64)); offset > 3600 {
			t.Fatal("not on the way back")
		}
	}
	if first(r) != "1" {
		t.Errorf("the first page begins with %s", first(r))
	}
}
