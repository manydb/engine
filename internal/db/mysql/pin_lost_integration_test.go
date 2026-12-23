package mysql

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

// See TestIntegrationPinnedConnectionLost of the postgres package.
func TestIntegrationPinnedConnectionLost(t *testing.T) {
	c, cut := cutProxy(t, testConn(t))
	ctx := context.Background()
	var d db.Driver = drv{}
	if c.Driver == config.MariaDB {
		d = New(config.MariaDB, func(c *db.Capabilities) { c.Sequences = true })
	}
	s, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pinned := func(stmts ...string) db.Session {
		pin, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pin.Close() })
		for _, st := range stmts {
			if _, err := pin.Exec(ctx, st, 0); err != nil {
				t.Fatal(err)
			}
		}
		return pin
	}
	for _, first := range []string{"SELECT 41", "INSERT INTO nowhere VALUES (1)", "COMMIT"} {
		pin := pinned("SET autocommit = 0", "BEGIN")
		inTx := pin.(db.TxReporter).InTx
		if !inTx() {
			t.Fatal("no transaction")
		}
		cut()
		time.Sleep(50 * time.Millisecond) // the client looks at the connection before it sends
		if _, err := pin.Exec(ctx, first, 0); err == nil || inTx() || db.OutcomeUnknown(err) || !strings.Contains(err.Error(), "rolled back") {
			t.Errorf("%s: %v, in a transaction: %v", first, err, inTx())
		}
		for _, st := range []string{"SELECT 42", "ROLLBACK", "COMMIT"} {
			if _, err := pin.Exec(ctx, st, 0); !errors.Is(err, db.ErrPinGone) || db.OutcomeUnknown(err) || inTx() {
				t.Errorf("%s after the loss: %v", st, err)
			}
		}
		if err := pin.Apply(ctx, []db.Statement{{Text: "UPDATE nowhere SET a = 1"}}); !errors.Is(err, db.ErrPinGone) {
			t.Errorf("Apply after the loss: %v", err)
		}
	}
	pin := pinned("BEGIN")
	time.AfterFunc(300*time.Millisecond, cut)
	if _, err := pin.Exec(ctx, "SELECT SLEEP(5)", 0); err == nil || !strings.Contains(err.Error(), "it is rolled back") || pin.(db.TxReporter).InTx() {
		t.Errorf("cut while it runs: %v", err)
	}
	pin = pinned("SET @a = 1")
	cut()
	time.Sleep(50 * time.Millisecond)
	if _, err := pin.Exec(ctx, "SELECT 1", 0); err == nil || !errors.Is(err, db.ErrPinGone) && !strings.Contains(err.Error(), "settings and temporary tables") {
		t.Errorf("without a transaction: %v", err)
	}
}
