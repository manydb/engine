package clickhouse

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestWire(t *testing.T) {
	a, b := net.Pipe()
	w := newWire(a)
	if _, ok := w.(syscall.Conn); ok {
		t.Error("a pipe has no socket")
	}
	w.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	go func() {
		for range 4 { // longer than the deadline in all, but never silent for that long
			time.Sleep(50 * time.Millisecond)
			b.Write([]byte{1})
		}
	}()
	buf := make([]byte, 1)
	for i := range 4 {
		if _, err := w.Read(buf); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}
	if _, err := w.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("silence: %v", err)
	}
	w.SetDeadline(time.Now().Add(-time.Second)) // a context's deadline is for the whole answer
	if _, err := w.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("deadline: %v", err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	w = newWire(c)
	if _, ok := w.(syscall.Conn); !ok {
		t.Error("the client cannot see whether the server closed the connection")
	}
	c.Close()
	if err := w.Close(); err != nil {
		t.Error(err)
	}
}
