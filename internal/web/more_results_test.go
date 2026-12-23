package web

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #393: a procedure that answers with several results gives one result tab for each, not the first one only.
func TestEveryResultOfAStatement(t *testing.T) {
	e, rf := richEnv(t, nil)
	set := func(name, v string) *db.Result {
		return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: name}}, Rows: [][]any{{v}}}
	}
	rf.late = func(context.Context, string) (*db.Result, error) {
		r := set("a", "one")
		r.More = []*db.Result{set("b", "two"), set("c", "three")}
		return r, nil
	}
	p := "/api/sessions/" + e.open()
	script := "-- name: calls\nCALL late(); SELECT 1"
	out := e.ok("POST", p+"/exec", map[string]any{"text": script})["results"].([]any)
	var got []string
	for _, x := range out {
		it := x.(map[string]any)
		label, _ := it["label"].(string)
		got = append(got, it["columns"].([]any)[0].(map[string]any)["name"].(string)+":"+label)
	}
	if len(out) != 4 || strings.Join(got[:3], " ") != "a:calls b:calls (2) c:calls (3)" {
		t.Errorf("%q", got)
	}
	req, _ := http.NewRequest("POST", e.srv.URL+p+"/exec/stream", strings.NewReader(`{"text":"CALL late(); SELECT 1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var at []string
	for _, m := range regexp.MustCompile(`event: done\ndata: .*?"i":(\d)`).FindAllStringSubmatch(string(b), -1) {
		at = append(at, m[1])
	}
	if strings.Join(at, "") != "0123" {
		t.Errorf("stream: %q in %s", at, b)
	}
}
