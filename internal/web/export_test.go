package web

import (
	"bytes"
	"context"
	"fmt"
	"manydb/internal/config"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportModes(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	post := func(body map[string]any) (int, string) {
		code, out := e.call("POST", "/api/sessions/"+id+"/export", body, "tok")
		if code == 200 {
			return code, ""
		}
		return code, out["error"].(string)
	}
	if code, msg := post(map[string]any{"mode": "table", "ref": map[string]string{"Name": "t"}, "format": "csv", "columns": []string{"id"}}); code != 200 {
		t.Fatalf("table export: %d %s", code, msg)
	}
	if code, _ := post(map[string]any{"mode": "query", "text": "select 1", "format": "json"}); code != 200 {
		t.Fatalf("query export: %d", code)
	}
	if code, _ := post(map[string]any{"mode": "query", "text": "delete from t", "format": "csv"}); code != 400 {
		t.Fatalf("a write must not be re-run by an export: %d", code)
	}
	if code, _ := post(map[string]any{"mode": "page", "ref": map[string]string{"Name": "t"}, "format": "nope"}); code != 400 {
		t.Fatalf("unknown format: %d", code)
	}
}

func TestExportOptionsAndFileName(t *testing.T) {
	e, _ := richEnv(t, func(c *config.Config) { c.Export.Filename = "{connection}-{table}" })
	id := e.open()
	resp := e.post("/api/sessions/"+id+"/export", map[string]any{"mode": "query", "format": "csv", "text": "select 1", "nullAs": "∅"})
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "c1-result.csv") {
		t.Fatalf("pattern name: %q", cd)
	}
	resp = e.post("/api/sessions/"+id+"/export", map[string]any{"mode": "query", "format": "csv", "text": "select 1", "fileName": "a/b.csv"})
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "a_b.csv") {
		t.Fatalf("typed name: %q", cd)
	}
}

func TestExportViaPostKeepsPassphraseOutOfURL(t *testing.T) {
	e := newEnv(t, "")
	resp := e.post("/api/connections/export", map[string]any{"passphrase": "pw", "passwords": true})
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	if !strings.HasPrefix(b.String(), "WTDB1") {
		t.Errorf("not encrypted: %.20q", b.String())
	}
}

func TestSessionCloseRemovesExportFile(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	f, _ := os.CreateTemp("", "manydb-export-*")
	f.Close()
	ss := e.s.sessions[id]
	ss.jobs["j"] = &job{file: f.Name(), done: true}
	e.ok("DELETE", "/api/sessions/"+id, nil)
	if _, err := os.Stat(f.Name()); err == nil {
		os.Remove(f.Name())
		t.Error("export file left behind")
	}
}

// A result that holds only the first rows of its query says so to the page and in the file's name, unless the user typed one.
func TestExportOfACutResultSaysSo(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	id := e.open()
	const q = "with recursive r(i) as (select 1 union all select i+1 from r where i<5) select i from r"
	for _, tc := range []struct {
		loaded    int
		name      string
		cut, want string
	}{
		{2, "", "2", "-first-2-rows.csv"},
		{2, "mine.csv", "2", "mine.csv"},
		{5, "", "", ".csv"},
	} {
		resp := e.post("/api/sessions/"+id+"/export", map[string]any{"mode": "query", "format": "csv", "text": q, "loaded": tc.loaded, "filename": tc.name})
		resp.Body.Close()
		_, p, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
		if got := resp.Header.Get("X-Manydb-Cut"); got != tc.cut || !strings.HasSuffix(p["filename"], tc.want) || tc.cut == "" && strings.Contains(p["filename"], "first") {
			t.Errorf("%+v: cut %q, name %q", tc, got, p["filename"])
		}
	}
}

// A Parquet column that is binary because its values are of several kinds is named, with the file and in the jobs centre.
func TestExportNamesMixedColumns(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	id := e.open()
	const q = "select 1 as id, x'00ff' as \"é\" union all select 2, 'text'"
	if _, err := e.s.sessions[id].o.Sess.Exec(context.Background(), "create table m as "+q, 0); err != nil {
		t.Fatal(err)
	}
	note := func(resp *http.Response) string {
		t.Helper()
		resp.Body.Close()
		n, err := url.PathUnescape(resp.Header.Get("X-Manydb-Note"))
		if err != nil || resp.StatusCode != 200 {
			t.Errorf("%d %v", resp.StatusCode, err)
		}
		return n
	}
	path := "/api/sessions/" + id
	if n := note(e.post(path+"/export", map[string]any{"mode": "query", "format": "parquet", "text": q})); !strings.HasSuffix(n, "not UTF-8: é") {
		t.Errorf("query: %q", n)
	}
	if n := note(e.post(path+"/export", map[string]any{"mode": "query", "format": "json", "text": q})); n != "" {
		t.Errorf("json: %q", n)
	}
	jid := e.ok("POST", path+"/export", map[string]any{"mode": "table", "format": "parquet", "ref": map[string]string{"Name": "m"}, "job": true})["job"].(string)
	if j := e.poll(id, jid); !strings.HasSuffix(fmt.Sprint(j["lines"]), "not UTF-8: é]") {
		t.Errorf("job: %v", j)
	}
	if n := note(e.raw("GET", path+"/jobs/"+jid+"/file", nil, nil)); !strings.HasSuffix(n, "not UTF-8: é") {
		t.Errorf("job's file: %q", n)
	}
}

// Two notes on one file, as of a Parquet file with a mixed column and without the table's INVISIBLE ones: the page says both.
func TestExportNotesAdd(t *testing.T) {
	w, j := httptest.NewRecorder(), &job{}
	for _, n := range []string{"é one", "two 100%"} {
		noteHeader(w, n)
		j.noted(n)
	}
	if n, err := url.PathUnescape(w.Header().Get("X-Manydb-Note")); err != nil || n != "é one. two 100%" || j.note != n {
		t.Errorf("%q %q %v", n, j.note, err)
	}
}
