package duckdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DuckDB lets one process write a file, and nobody else read it meanwhile. Every call is a process, so the calls of all
// sessions on one file take turns here; those of read-only connections run together, as DuckDB allows.

// fileLock is a read/write lock whose waiting ends with a context.
type fileLock struct {
	mu   sync.Mutex
	n    int           // calls that read, -1 = one that may write
	free chan struct{} // closed when the lock is given back; nil = nobody waits
}

var fileLocks sync.Map // the file's real path -> *fileLock

// lockOf is the lock of the file at path, the same one for every spelling of it. Case is ignored, as macOS and Windows do:
// two files that differ in nothing else only wait for each other.
func lockOf(path string) *fileLock {
	if p, err := filepath.Abs(path); err == nil {
		path = p
	}
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	} else if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil { // the first call makes the file
		path = filepath.Join(dir, filepath.Base(path))
	}
	l, _ := fileLocks.LoadOrStore(strings.ToLower(path), &fileLock{})
	return l.(*fileLock)
}

func (l *fileLock) lock(ctx context.Context, read bool) error {
	for {
		l.mu.Lock()
		if read && l.n >= 0 {
			l.n++
			l.mu.Unlock()
			return nil
		}
		if l.n == 0 {
			l.n = -1
			l.mu.Unlock()
			return nil
		}
		if l.free == nil {
			l.free = make(chan struct{})
		}
		free := l.free
		l.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return fmt.Errorf("another statement is still running on this DuckDB file, and only one at a time can open it for writing: %w", ctx.Err())
		}
	}
}

func (l *fileLock) unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n > 0 {
		l.n--
	} else {
		l.n = 0
	}
	if l.n == 0 && l.free != nil {
		close(l.free)
		l.free = nil
	}
}

// lockWait is how long a call tries again while another program has the file open. A second manydb has it for one call.
var lockWait = 2 * time.Second

// errInUse: another program has the file open. The statement did not run.
type errInUse struct{ holder, advice string }

func (e errInUse) Error() string {
	return "the DuckDB file is open in another program" + e.holder + ", and DuckDB lets only one at a time write it. Nothing was run. " + e.advice
}

var (
	heldRe   = regexp.MustCompile(`Could not set lock on file "(.*?)": Conflicting lock is held in (.*?) ?\(PID (\d+)\)`)
	heldWin  = regexp.MustCompile(`Cannot open file "(.*?)": .*being used by another process`)
	heldAny  = regexp.MustCompile(`Could not set lock on file "(.*?)"`)
	canRead  = "open this database in read-only mode"
	toolName = regexp.MustCompile(`(?i)^duckdb(\.exe)?$`)
)

// inUse is the errInUse that the tool's message stands for. Only for the connection's own file: a statement can ATTACH
// another one, and those in front of it have run then.
func (c *cli) inUse(msg string) (errInUse, bool) {
	var e errInUse
	m := heldRe.FindStringSubmatch(msg)
	if m != nil {
		name := filepath.Base(m[2])
		e.holder = fmt.Sprintf(" (%s, process %s)", name, m[3])
		if toolName.MatchString(name) {
			e.holder = fmt.Sprintf(" (process %s: the duckdb tool, or another manydb that runs it)", m[3])
		}
	} else if m = heldWin.FindStringSubmatch(msg); m == nil {
		if m = heldAny.FindStringSubmatch(msg); m == nil {
			return e, false
		}
	}
	if !samePath(m[1], c.path) {
		return e, false
	}
	e.advice = "Close it there, then try again."
	if strings.Contains(msg, canRead) {
		e.advice = "Close it there, then try again, or make this connection read-only: the other program only reads."
	}
	return e, true
}

func samePath(a, b string) bool {
	x, err := os.Stat(a)
	y, err2 := os.Stat(b)
	return errors.Join(err, err2) == nil && os.SameFile(x, y)
}
