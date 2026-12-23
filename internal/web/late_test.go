package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A page that cancels closes its request; it still learns that its write is saved, or may be.
func TestLateAnswerOfACancelledRun(t *testing.T) {
	e, rf := richEnv(t, nil)
	p := "/api/sessions/" + e.open()
	started := make(chan struct{})
	var answer error
	rf.late = func(ctx context.Context, _ string) (*db.Result, error) {
		close(started)
		<-ctx.Done()
		return &db.Result{Affected: 1}, answer
	}
	for _, c := range []struct {
		path, stmt string
		err        error
		want       string
	}{
		{"/exec", "UPDATE late SET a = 1", nil, "what it changed is saved"},
		{"/exec/stream", "UPDATE late SET a = 1", nil, "what it changed is saved"},
		{"/exec", "UPDATE late SET a = 1", db.Unconfirmed(context.Canceled), "may have been saved"},
		{"/exec", "UPDATE late SET a = 1", errors.New("canceled by the server"), ""},
		{"/exec", "SELECT 1 FROM late", nil, ""},
	} {
		started, answer = make(chan struct{}), c.err
		ctx, cancel := context.WithCancel(context.Background())
		body, _ := json.Marshal(map[string]any{"text": c.stmt, "tab": "q1", "confirmed": true})
		req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+p+c.path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		over := make(chan struct{})
		go func() {
			defer close(over)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		<-started
		cancel()
		<-over
		if got := e.ok("GET", p+"/exec/late?tab=q1", nil)["note"].(string); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s %s (%v): %q", c.path, c.stmt, c.err, got)
		}
	}
	if got := e.ok("GET", p+"/exec/late?tab=q1", nil)["note"]; got != "" {
		t.Errorf("asked twice: %q", got)
	}
}
