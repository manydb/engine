package duckdb

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func openAt(t *testing.T, path string, readOnly bool) (db.Session, error) {
	t.Helper()
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	return (drv{}).Open(ctx, config.Connection{Name: "t", Driver: config.DuckDB, Database: path, ReadOnly: readOnly}, nil)
}

// Two tabs are two sessions: their statements wait for each other, whatever way the path is written (#784).
func TestSessionsShareAFile(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "a.duckdb"), filepath.Join(dir, "link.duckdb")
	a, err := openAt(t, path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(ctx, "CREATE TABLE t AS SELECT range id FROM range(100000)", 10); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		link = path
	}
	b, err := openAt(t, link, false)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := openAt(t, path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { lockWait = d }(lockWait)
	lockWait = 0 // the waiting for other programs must not hide a missing turn
	var wg sync.WaitGroup
	for i, s := range []db.Session{a, b, ro} {
		stmt := []string{"UPDATE t SET id = id + 1 WHERE id = 200000", "SELECT count(*) FROM t", "SELECT count(*) FROM t"}[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if _, err := s.Exec(ctx, stmt, 10); err != nil {
					t.Error(err)
				}
				if err := s.Ping(ctx); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestFileLock(t *testing.T) {
	l := &fileLock{}
	for range 2 { // readers run together
		if err := l.lock(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	soon, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := l.lock(soon, false); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "another statement") {
		t.Errorf("a writer next to readers: %v", err)
	}
	got := make(chan error)
	go func() { got <- l.lock(ctx, false) }()
	l.unlock()
	select {
	case <-got:
		t.Fatal("the writer did not wait for the second reader")
	case <-time.After(20 * time.Millisecond):
	}
	l.unlock()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	stop, end := context.WithCancel(ctx)
	end()
	if err := l.lock(stop, true); !errors.Is(err, context.Canceled) {
		t.Errorf("a reader next to a writer: %v", err)
	}
	l.unlock()
	if err := l.lock(ctx, false); err != nil {
		t.Error(err)
	}
}

// hold opens the file with the tool itself, as another program would, until the returned function is called.
func hold(t *testing.T, path string, args ...string) (release func()) {
	t.Helper()
	cmd := exec.Command("duckdb", append(append([]string{"-no-init", "-batch", "-json"}, args...), path)...)
	cmd.Env = append(os.Environ(), "DUCKDB_AGENT_MODE=0")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { in.Close(); cmd.Wait() }) }
	t.Cleanup(release)
	io.WriteString(in, "SELECT 1 AS a;\n")
	if _, err := out.Read(make([]byte, 64)); err != nil { // it answers, so the file is open
		t.Fatal(err)
	}
	return release
}

func TestFileOpenElsewhere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.duckdb")
	s, err := openAt(t, path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "CREATE TABLE t (a INT)", 10); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { lockWait = d }(lockWait)
	lockWait = 100 * time.Millisecond

	release := hold(t, path)
	if _, err := s.Exec(ctx, "INSERT INTO t VALUES (1)", 10); err == nil || !strings.Contains(err.Error(), "open in another program (process ") || !strings.Contains(err.Error(), "Nothing was run") {
		t.Errorf("held by a writer: %v", err)
	}
	if _, err := openAt(t, path, false); db.AdviceOf(err) == "" {
		t.Errorf("no advice for a file that does not open: %v", err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Errorf("the connection is not lost because another program has the file: %v", err)
	}
	// a file that a statement attaches is not the connection's: what stood in front of the ATTACH has run
	other, err := openAt(t, filepath.Join(filepath.Dir(path), "b.duckdb"), false)
	if err != nil {
		t.Fatal(err)
	}
	var used errInUse
	if _, err := other.Exec(ctx, "ATTACH '"+path+"' AS x", 10); err == nil || errors.As(err, &used) {
		t.Errorf("an attached file: %v", err)
	}
	lockWait = 10 * time.Second // released in time: the statement runs, once
	go func() { time.Sleep(200 * time.Millisecond); release() }()
	if _, err := s.Exec(ctx, "INSERT INTO t VALUES (2)", 10); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Exec(ctx, "SELECT * FROM t", 10); err != nil || len(res.Rows) != 1 {
		t.Errorf("%v %v", res, err)
	}

	lockWait = 100 * time.Millisecond
	hold(t, path, "-readonly")
	if _, err := s.Exec(ctx, "SELECT * FROM t", 10); err == nil || !strings.Contains(err.Error(), "make this connection read-only") {
		t.Errorf("held by a reader: %v", err)
	}
	ro, err := openAt(t, path, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.Exec(ctx, "SELECT * FROM t", 10); err != nil {
		t.Errorf("two readers: %v", err)
	}
}

func TestInUseMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.duckdb")
	os.WriteFile(path, nil, 0o600)
	c := &cli{path: path}
	for msg, want := range map[string]string{
		`IO Error: Could not set lock on file "` + path + `": Conflicting lock is held in /usr/bin/duckdb (PID 12) by user x. See also`: "(process 12: the duckdb tool, or another manydb that runs it)",
		`IO Error: Could not set lock on file "` + path + `": Conflicting lock is held in /usr/bin/python3.12 (PID 12). See also`:       "(python3.12, process 12)",
		`IO Error: Could not set lock on file "` + path + `": Resource temporarily unavailable`:                                         "open in another program, and",
		`IO Error: Cannot open file "` + path + `": The process cannot access the file because it is being used by another process.`:    "open in another program, and",
	} {
		if e, ok := c.inUse(msg); !ok || !strings.Contains(e.Error(), want) {
			t.Errorf("%s\n got %v %v", msg, ok, e)
		}
	}
	if _, ok := c.inUse(`IO Error: Could not set lock on file "/other": Conflicting lock is held in /usr/bin/duckdb (PID 12)`); ok {
		t.Error("another file")
	}
}
