package mcp

import (
	"bufio"
	"context"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// slowSess is a server whose statement runs until it is cancelled.
type slowSess struct {
	db.Session
	started           chan struct{}
	cancelled, closed atomic.Bool
}

func (s *slowSess) Caps() db.Capabilities   { return db.Capabilities{Dialect: "postgres"} }
func (s *slowSess) ServerInfo() string      { return "slow" }
func (s *slowSess) CurrentDatabase() string { return "" }
func (s *slowSess) Close() error            { s.closed.Store(true); return nil }
func (s *slowSess) Exec(ctx context.Context, _ string, _ int) (*db.Result, error) {
	close(s.started)
	<-ctx.Done()
	s.cancelled.Store(true)
	return nil, ctx.Err()
}

// Told to stop (SIGTERM), the stdio server cancels the statement that is running and closes its connections.
func TestServeStdioStops(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()

	sess := &slowSess{started: make(chan struct{})}
	s := New(config.Config{}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) { return sess, func() {}, nil }
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- s.ServeStdio(ctx) }()
	out := bufio.NewReader(outR)
	for _, l := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"open_connection","arguments":{"connection":"c"}}}`,
	} {
		io.WriteString(inW, l+"\n")
		if l[21] == '1' {
			io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
		}
		if _, err := out.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	io.WriteString(inW, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"execute_query","arguments":{"connection":"c","sql":"SELECT 1"}}}`+"\n")
	<-sess.started
	stop()
	select {
	case err := <-ended:
		if err != nil || !sess.cancelled.Load() || !sess.closed.Load() {
			t.Errorf("err %v, statement cancelled %v, connection closed %v", err, sess.cancelled.Load(), sess.closed.Load())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not stop")
	}
	inW.Close()
}
