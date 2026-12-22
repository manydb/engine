package redis

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// fakeServer answers every command with reply until reply returns "", then drops the connection.
func fakeServer(t *testing.T, reply func(cmd string) string) config.Connection {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					var n, size int
					if _, err := fmt.Fscanf(r, "*%d\r\n", &n); err != nil {
						return
					}
					cmd := ""
					for i := range n {
						if _, err := fmt.Fscanf(r, "$%d\r\n", &size); err != nil {
							return
						}
						b := make([]byte, size+2)
						if _, err := io.ReadFull(r, b); err != nil {
							return
						}
						if i == 0 {
							cmd = strings.ToUpper(string(b[:size]))
						}
					}
					out := reply(cmd)
					if out == "" {
						return
					}
					io.WriteString(c, out)
				}
			}()
		}
	}()
	a := l.Addr().(*net.TCPAddr)
	return config.Connection{Driver: "redis", Host: "127.0.0.1", Port: a.Port}
}

func okReply(cmd string) string {
	switch cmd {
	case "HELLO", "CLIENT", "INFO":
		return "-ERR unknown command\r\n"
	case "PING":
		return "+PONG\r\n"
	}
	return "+OK\r\n"
}

func TestExecRunsACommandOnce(t *testing.T) {
	var runs atomic.Int32
	s, err := driver{}.Open(context.Background(), fakeServer(t, func(cmd string) string {
		switch cmd {
		case "INCR", "EXEC": // it ran, but the reply is lost
			runs.Add(1)
			return ""
		case "TYPE":
			return "+list\r\n"
		case "RPUSH":
			return "+QUEUED\r\n"
		}
		return okReply(cmd)
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Exec(context.Background(), "INCR n", 0); err == nil || runs.Load() != 1 {
		t.Errorf("a command whose reply was lost ran %d times, error %v", runs.Load(), err)
	}
	runs.Store(0) // the client never retried a transaction, so this half guards the commit and did not fail before
	if err := s.Apply(context.Background(), []db.Statement{{Text: "RPUSH l a"}}); err == nil || runs.Load() != 1 {
		t.Errorf("a commit whose reply was lost ran %d times, error %v", runs.Load(), err)
	}
	if _, err := s.Exec(context.Background(), "multi", 0); err == nil || !strings.Contains(err.Error(), "own connection") {
		t.Errorf("MULTI: %v", err)
	}
}

func TestConnectGivesUp(t *testing.T) {
	old := connectTimeout
	connectTimeout = 200 * time.Millisecond
	defer func() { connectTimeout = old }()
	release := make(chan struct{})
	defer close(release)
	c := fakeServer(t, func(string) string { <-release; return "" })
	start := time.Now()
	if _, err := (driver{}).Open(context.Background(), c, nil); err == nil || !strings.Contains(err.Error(), "no answer from 127.0.0.1") {
		t.Errorf("a server that does not answer: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the connect took %s", d)
	}
}

// The client library logs a failed dial to stderr, which lands in the middle of the terminal UI. Its logger takes
// stderr when the program starts, so a second process does the dial.
func TestClientDoesNotWriteToStderr(t *testing.T) {
	if port, err := strconv.Atoi(os.Getenv("MANYDB_TEST_CLOSED_PORT")); err == nil {
		driver{}.Open(context.Background(), config.Connection{Driver: "redis", Host: "127.0.0.1", Port: port}, nil)
		return
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClientDoesNotWriteToStderr$")
	cmd.Env = append(os.Environ(), "MANYDB_TEST_CLOSED_PORT="+strconv.Itoa(port))
	var out bytes.Buffer
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil || out.Len() > 0 {
		t.Errorf("error %v, written to stderr: %s", err, out.String())
	}
}
