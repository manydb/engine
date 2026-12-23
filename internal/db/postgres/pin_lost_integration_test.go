package postgres

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// cutProxy stands between a session and the server; cut drops every connection that is open through it.
func cutProxy(t *testing.T, c config.Connection) (through config.Connection, cut func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var open []net.Conn
	cut = func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range open {
			c.Close()
		}
		open = nil
	}
	t.Cleanup(func() { ln.Close(); cut() })
	to := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			mu.Lock()
			open = append(open, in, out)
			mu.Unlock()
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	c.Host, c.Port = "127.0.0.1", ln.Addr().(*net.TCPAddr).Port
	return c, cut
}

// A pinned connection that breaks takes its transaction with it: the first error says so, InTx is false from then on,
// and nothing after it runs, a COMMIT that was never sent included.
func TestIntegrationPinnedConnectionLost(t *testing.T) {
	openTest(t)
	c, err := config.ParseURL(testURL())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, cut := cutProxy(t, c)
	c.Driver = config.Postgres // MANYDB_TEST_URL_POSTGRES=cockroachdb://... runs it against CockroachDB
	d, err := db.Lookup("postgres")
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, first := range []string{"SELECT 41", "COMMIT"} {
		pin, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer pin.Close()
		inTx := pin.(db.TxReporter).InTx
		if _, err := pin.Exec(ctx, "BEGIN", 0); err != nil || !inTx() {
			t.Fatal(err, inTx())
		}
		cut()
		if _, err = pin.Exec(ctx, first, 0); err == nil || inTx() {
			t.Fatalf("%s: %v, in a transaction: %v", first, err, inTx())
		}
		if first == "COMMIT" { // sent, and not answered
			if !db.OutcomeUnknown(err) || strings.Contains(err.Error(), "rolled back") {
				t.Errorf("COMMIT: %v", err)
			}
		} else if !strings.Contains(err.Error(), "the open transaction with it: it is rolled back") {
			t.Errorf("first error: %v", err)
		}
		for _, st := range []string{"SELECT 42", "ROLLBACK", "COMMIT"} {
			if _, err := pin.Exec(ctx, st, 0); !errors.Is(err, db.ErrPinGone) || db.OutcomeUnknown(err) || inTx() {
				t.Errorf("%s after the loss: %v", st, err)
			}
		}
		if err := pin.Apply(ctx, []db.Statement{{Text: "SELECT 1"}}); !errors.Is(err, db.ErrPinGone) {
			t.Errorf("Apply after the loss: %v", err)
		}
	}
	pin, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if _, err := pin.Exec(ctx, "BEGIN", 0); err != nil {
		t.Fatal(err)
	}
	cut()
	if err := pin.Apply(ctx, []db.Statement{{Text: "SELECT 1"}}); err == nil || !strings.Contains(err.Error(), "rolled back") || pin.(db.TxReporter).InTx() {
		t.Errorf("Apply on a broken connection: %v", err)
	}
	if _, err := s.Exec(ctx, "SELECT 1", 0); err != nil {
		t.Errorf("the pool: %v", err)
	}
}

// The server's own word that it ended the transaction is no unknown outcome.
func TestIntegrationIdleTransactionTimeout(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	pin, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	for _, st := range []string{"BEGIN", "SET idle_in_transaction_session_timeout = '200ms'", "SELECT 1"} {
		if _, err := pin.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Second)
	_, err = pin.Exec(ctx, "COMMIT", 0)
	if err == nil || db.OutcomeUnknown(err) || !strings.Contains(err.Error(), "idle-in-transaction timeout") || !strings.Contains(err.Error(), "it is rolled back") || pin.(db.TxReporter).InTx() {
		t.Errorf("%v", err)
	}
}
