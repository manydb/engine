package web

import (
	"io"
	"manydb/internal/board"
	"manydb/internal/config"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoardExportJobAndDropdownOptions(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newEnv(t, "")
	id := e.open()
	panels := []map[string]any{
		{"Title": "n", "Kind": "number", "Query": "select 1 as x"},
		{"Title": "dl", "Kind": "exporter", "Query": "select 1 as x", "Format": "csv"},
		{"Title": "pick", "Kind": "dropdown", "var": "v", "options": []string{"a", "b"}, "default": "a"},
		{"Title": "who", "Kind": "input", "var": "w"},
	}
	e.ok("PUT", "/api/boards/new", map[string]any{"Name": "b1", "Panels": panels})
	if code, _ := e.call("PUT", "/api/boards/b1", map[string]any{"Name": "b1", "Panels": []map[string]any{{"Title": "x", "Kind": "exporter", "Query": "select 1", "Format": "pdf"}}}, "tok"); code != 400 {
		t.Fatalf("bad exporter format: %d", code)
	}
	bs := e.ok("GET", "/api/boards", nil)
	_ = bs
	opts := e.ok("GET", "/api/sessions/"+id+"/boards/b1/options?panel=pick", nil)["options"].([]any)
	if len(opts) != 2 || opts[1] != "b" {
		t.Fatalf("options = %v", opts)
	}
	if code, _ := e.call("GET", "/api/sessions/"+id+"/boards/b1/options?panel=n", nil, "tok"); code != 400 {
		t.Fatalf("options of a number panel: %d", code)
	}
	// the run skips the panels the UIs handle
	if r := e.ok("POST", "/api/sessions/"+id+"/boards/run", map[string]any{"Name": "b1"}); len(r["panels"].([]any)) != 1 {
		t.Fatalf("run = %v", r)
	}
	jid := e.ok("POST", "/api/sessions/"+id+"/boards/b1/export", map[string]any{"panel": "dl", "format": "csv"})["job"].(string)
	waitJob(t, e, id, jid)
	row := e.ok("GET", "/api/sessions/"+id+"/jobs", nil)["jobs"].([]any)[0].(map[string]any)
	if row["kind"] != "export" || !strings.HasSuffix(row["file"].(string), ".csv") || row["err"] != "" {
		t.Fatalf("row = %v", row)
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/sessions/"+id+"/jobs/"+jid+"/file", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	if got := strings.ReplaceAll(string(buf[:n]), "\r\n", "\n"); got != "x\n1\n" {
		t.Fatalf("file = %q", got)
	}
}

// #928: an exporter panel is not bound by the row limit of the grid, and a file that is cut all the same says so.
func TestBoardExportHasEveryRowOrSaysSo(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	id := e.open()
	e.ok("PUT", "/api/boards/new", map[string]any{"Name": "b", "Panels": []map[string]any{{"Title": "dl", "Kind": "exporter", "Format": "csv",
		"Query": "with recursive r(i) as (select 1 union all select i+1 from r where i<1000) select i from r"}}})
	file := func() (job map[string]any, lines int) {
		t.Helper()
		jid := e.ok("POST", "/api/sessions/"+id+"/boards/b/export", map[string]any{"panel": "dl"})["job"].(string)
		job = waitJob(t, e, id, jid)
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/sessions/"+id+"/jobs/"+jid+"/file", nil)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return job, strings.Count(string(b), "\n")
	}
	if job, n := file(); n != 1001 || job["cut"].(float64) != 0 || strings.Contains(job["file"].(string), "first") {
		t.Fatalf("%d lines, %v", n, job)
	}
	old := board.ExportLimit
	t.Cleanup(func() { board.ExportLimit = old })
	board.ExportLimit = 1000 // exactly as many as there are: not cut
	if job, n := file(); n != 1001 || job["cut"].(float64) != 0 {
		t.Fatalf("%d lines, %v", n, job)
	}
	board.ExportLimit = 400
	job, n := file()
	if n != 401 || job["cut"].(float64) != 400 || !strings.HasSuffix(job["file"].(string), "-first-400-rows.csv") {
		t.Fatalf("%d lines, %v", n, job)
	}
	if l := job["lines"].([]any); len(l) != 1 || l[0] != "Only the first 400 rows are exported: the query returns more." {
		t.Fatalf("lines = %v", l)
	}
}
