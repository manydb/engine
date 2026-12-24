package postgres

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"

	"manydb/internal/config"
)

// fakeServer speaks enough of the protocol for Apply. It runs nothing: it notes the statements, and when cut says so it
// closes the connection after it got one, without an answer.
type fakeServer struct {
	mu  sync.Mutex
	ran []string
	cut func(stmt string) bool
	no  func(stmt string) string // the SQLSTATE a statement is refused with
	ln  net.Listener
}

func newFakeServer(t *testing.T) (*fakeServer, *session) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	n, _ := strconv.Atoi(port)
	s := &session{c: config.Connection{Driver: config.Postgres, Host: host, Port: n, User: "u", SSLMode: "disable"}, caps: caps}
	p, err := s.connect(context.Background(), "d")
	if err != nil {
		t.Fatal(err)
	}
	s.pool = p
	t.Cleanup(func() { s.Close(); ln.Close() })
	return f, s
}

func (f *fakeServer) statements() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.ran, "|")
}

func (f *fakeServer) breakOn(cut func(string) bool) {
	f.mu.Lock()
	f.ran, f.cut = nil, cut
	f.mu.Unlock()
}

// note reports whether the connection breaks on stmt.
func (f *fakeServer) note(stmt string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, stmt)
	return f.cut != nil && f.cut(stmt)
}

func (f *fakeServer) refuse(stmt string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.no == nil {
		return ""
	}
	return f.no(stmt)
}

func (f *fakeServer) serve(c net.Conn) {
	defer c.Close()
	be := pgproto3.NewBackend(c, c)
	if _, err := be.ReceiveStartupMessage(); err != nil {
		return
	}
	status := byte('I')
	ready := func() { be.Send(&pgproto3.ReadyForQuery{TxStatus: status}); be.Flush() }
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "16.0"})
	be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	ready()
	stmt := ""
	done := func() {
		tag, _, _ := strings.Cut(strings.ToUpper(stmt), " ")
		switch tag {
		case "BEGIN":
			status = 'T'
		case "COMMIT", "ROLLBACK":
			status = 'I'
		case "UPDATE":
			tag = "UPDATE 1"
		}
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
	}
	for {
		m, err := be.Receive()
		if err != nil {
			return
		}
		switch m := m.(type) {
		case *pgproto3.Query:
			if stmt = m.String; f.note(stmt) {
				return
			}
			done()
			ready()
		case *pgproto3.Parse:
			stmt = m.Query
			be.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			be.Send(&pgproto3.BindComplete{})
		case *pgproto3.Describe:
			if strings.HasPrefix(stmt, "SELECT current_database()") {
				col := func(n string) pgproto3.FieldDescription {
					return pgproto3.FieldDescription{Name: []byte(n), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}
				}
				be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{col("a"), col("b")}})
			} else {
				be.Send(&pgproto3.NoData{})
			}
		case *pgproto3.Execute:
			if f.note(stmt) {
				return
			}
			if code := f.refuse(stmt); code != "" {
				be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: code, Message: "restart transaction"})
				continue
			}
			if strings.HasPrefix(stmt, "SELECT current_database()") {
				be.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("d"), []byte("public")}})
			}
			done()
		case *pgproto3.Sync:
			ready()
		case *pgproto3.Terminate:
			return
		}
	}
}
