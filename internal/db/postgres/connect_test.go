package postgres

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"

	"manydb/internal/config"
	"manydb/internal/db"
)

// ssl_mode prefer tries with TLS and then without. That the server has no TLS was the first line of every refused login.
func TestRefusedLoginLeavesOutTheAttemptWithTLS(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			b := pgproto3.NewBackend(c, c)
			if m, err := b.ReceiveStartupMessage(); err == nil {
				if _, ok := m.(*pgproto3.SSLRequest); ok {
					io.WriteString(c, "N")
				} else {
					b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "3D000", Message: `database "nodb" does not exist`})
					b.Flush()
				}
			}
			c.Close()
		}
	}()
	c := config.Connection{Driver: config.Postgres, Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: "u", Password: "p", Database: "nodb"}
	drv, err := db.Lookup(config.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	open := func() string {
		_, err := drv.Open(context.Background(), c, nil)
		if err == nil {
			t.Fatal("opened")
		}
		return err.Error()
	}
	if s := open(); strings.Contains(s, "TLS") || strings.Contains(s, "\n") || !strings.Contains(s, `database "nodb" does not exist`) {
		t.Errorf("a server without TLS: %q", s)
	}
	c.SSLMode = "require" // then it is the reason
	if s := open(); !strings.Contains(s, "server refused TLS connection") {
		t.Errorf("ssl_mode require: %q", s)
	}
	c.SSLMode = ""
	l.Close()
	if s := open(); strings.Count(s, "connection refused") != 1 {
		t.Errorf("nobody there, twice: %q", s)
	}
}
