package web

import (
	"io"
	"os"
	"strings"
	"testing"
)

// A statement that ran but is missing in the history must not look like any other.
func TestRunSaysThatTheHistoryIsNotWritten(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	if r := e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1"}); r["trouble"] != nil {
		t.Fatalf("a history that works: %v", r)
	}
	dir := e.s.o.Hist.Dir
	os.RemoveAll(dir)
	os.WriteFile(dir, nil, 0o600)
	b, _ := io.ReadAll(e.post("/api/sessions/"+id+"/exec/stream", map[string]any{"text": "select 1"}).Body)
	if !strings.Contains(string(b), `"trouble":"not written to the history`) {
		t.Fatalf("the stream says nothing: %s", b)
	}
	if r := e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select 1"}); r["trouble"] != nil {
		t.Fatalf("told again: %v", r)
	}
}
