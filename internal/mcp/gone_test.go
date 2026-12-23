package mcp

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// httpClient is a client that can go away at any moment.
type httpClient struct {
	t        *testing.T
	url, tok string
	sid      string
	version  string // the MCP-Protocol-Version header
}

func (c *httpClient) send(ctx context.Context, method, body string) (*http.Response, error) {
	req, _ := http.NewRequestWithContext(ctx, method, c.url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.sid != "" {
		req.Header.Set("Mcp-Session-Id", c.sid)
	}
	if c.version != "" {
		req.Header.Set("MCP-Protocol-Version", c.version)
	}
	return http.DefaultClient.Do(req)
}

func (c *httpClient) start() (status int, body string) {
	c.t.Helper()
	r, err := c.send(context.Background(), "POST", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if err != nil {
		c.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	c.sid = r.Header.Get("Mcp-Session-Id")
	return r.StatusCode, string(b)
}

func (c *httpClient) call(ctx context.Context, tool, args string) (string, error) {
	r, err := c.send(ctx, "POST", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	for in := bufio.NewReader(r.Body); ; {
		l, err := in.ReadString('\n')
		if d, ok := strings.CutPrefix(l, "data: "); ok || err != nil {
			return d, err
		}
	}
}

// A call ends with its client: the approval that waits, the statement that runs. The logs say why.
func TestCallEndsWithItsClient(t *testing.T) {
	for _, running := range []bool{false, true} {
		for _, deletes := range []bool{false, true} {
			name, why := "waiting for approval", errClientGone
			if running {
				name = "running"
			}
			if deletes {
				name, why = name+", session ended", errSessionEnded
			}
			t.Run(name, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "audit.log")
				sess := &slowSess{started: make(chan struct{})}
				s := New(config.Config{Security: config.Security{Audit: true, AuditFile: file}, MCP: config.MCP{ApprovalForUnsafe: true, Tokens: []config.MCPToken{{Name: "a", Value: "ta", Scope: "full"}}}},
					[]config.Connection{{Name: "c", Driver: "fake"}})
				s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return sess, func() {}, nil }
				asked, left := make(chan struct{}), make(chan struct{})
				s.Approver = func(ctx context.Context, _ Approval) (bool, error) {
					if running {
						return true, nil
					}
					close(asked)
					<-ctx.Done()
					close(left)
					return true, nil // the answer that came too late
				}
				srv := httptest.NewServer(s.Handler())
				defer srv.Close()
				c := &httpClient{t: t, url: srv.URL, tok: "ta"}
				c.start()
				if out, err := c.call(context.Background(), "open_connection", `{"connection":"c"}`); err != nil || !strings.Contains(out, "opened") {
					t.Fatal(out, err)
				}
				ctx, leave := context.WithCancel(context.Background())
				defer leave()
				go c.call(ctx, "execute_query", `{"connection":"c","sql":"UPDATE t SET a = 1"}`)
				if running {
					<-sess.started
				} else {
					<-asked
				}
				if deletes {
					at := time.Now()
					r, err := c.send(context.Background(), "DELETE", "")
					if err != nil || r.StatusCode != http.StatusNoContent || time.Since(at) > 2*time.Second {
						t.Errorf("DELETE: %v %v after %v", r, err, time.Since(at))
					}
				} else {
					leave()
				}
				var e Entry
				for end := time.Now().Add(5 * time.Second); e.Tool != "execute_query"; time.Sleep(10 * time.Millisecond) {
					if log := s.Log(); len(log) > 0 {
						e = log[len(log)-1]
					}
					if time.Now().After(end) {
						t.Fatal("the call goes on")
					}
				}
				if !strings.Contains(e.Err, why.Error()) {
					t.Errorf("activity log: %q", e.Err)
				}
				es, err := guard.Read(file, "UPDATE", 0)
				if err != nil {
					t.Fatal(err)
				}
				if !running {
					select {
					case <-sess.started:
						t.Error("the statement ran")
					case <-left:
					}
					if len(es) != 0 {
						t.Errorf("audit log: %+v", es)
					}
				} else if !sess.cancelled.Load() || len(es) != 1 || es[0].OK || !strings.Contains(es[0].Error, why.Error()) {
					t.Errorf("cancelled %v, audit log: %+v", sess.cancelled.Load(), es)
				}
			})
		}
	}
}

// Another token's DELETE does not end the calls of a session, and one that the SDK refuses does not leave half a session.
func TestDeleteEndsOnlyOnesOwnSession(t *testing.T) {
	s := New(config.Config{MCP: config.MCP{Tokens: []config.MCPToken{{Name: "a", Value: "ta", Scope: "full"}, {Name: "b", Value: "tb", Scope: "full"}}}},
		[]config.Connection{{Name: "c", Driver: "fake"}})
	fs := &fakeSess{}
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return fs, func() {}, nil }
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	c := &httpClient{t: t, url: srv.URL, tok: "ta"}
	c.start()
	other := &httpClient{t: t, url: srv.URL, tok: "tb", sid: c.sid}
	if r, err := other.send(context.Background(), "DELETE", ""); err != nil || r.StatusCode != http.StatusForbidden {
		t.Fatal(r, err)
	}
	if out, err := c.call(context.Background(), "open_connection", `{"connection":"c"}`); err != nil || !strings.Contains(out, "opened") {
		t.Fatal(out, err)
	}
	if out, err := c.call(context.Background(), "execute_read_query", `{"connection":"c","sql":"SELECT 1"}`); err != nil || strings.Contains(out, "isError") {
		t.Fatal(out, err)
	}
	c.version = "1999-01-01"
	if r, err := c.send(context.Background(), "DELETE", ""); err != nil || r.StatusCode != http.StatusBadRequest {
		t.Fatal(r, err)
	}
	c.version = ""
	if r, err := c.send(context.Background(), "DELETE", ""); err != nil || r.StatusCode != http.StatusNotFound {
		t.Error("the session is still there", r, err)
	}
}
