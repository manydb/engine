// Package guard wraps a db.Session with what a connection asks for on top of its driver: an audit log of every
// statement that reaches the server, and masking of sensitive columns in everything read back. Both front ends
// and the MCP server wrap the sessions they open, so the same rules hold wherever a connection is used.
package guard

import (
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
)

// Entry is one line of the audit log (JSON Lines).
type Entry struct {
	Time       time.Time `json:"time"`
	UI         string    `json:"ui"`   // tui | web | mcp | schedule
	User       string    `json:"user"` // the operating-system user running manydb
	Connection string    `json:"connection"`
	Driver     string    `json:"driver"`
	Database   string    `json:"database,omitempty"`
	Action     string    `json:"action"` // exec | fetch | apply | kill
	Statement  string    `json:"statement"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
	Unknown    bool      `json:"unknown,omitempty"` // the server did not confirm the commit: it may have been saved (ok is false)
	Millis     int64     `json:"ms"`
	Rows       int64     `json:"rows,omitempty"` // rows returned or affected
}

const (
	maxStatement = 64 << 10 // longer statements are cut in the log
	maxLogSize   = 64 << 20 // the log is rotated to audit.log.1 past this size
)

// Log appends entries to one file. The zero value is unusable; use Open.
type Log struct {
	Path string
	mu   sync.Mutex
	who  string
	// Limit overrides the rotation size (tests).
	Limit int64
}

// DefaultPath is the audit log under the data directory.
func DefaultPath() string { return filepath.Join(config.DataDir(), "audit.log") }

// Open returns the log at path ("" = DefaultPath). Nothing is created until the first entry.
func Open(path string) *Log {
	if path == "" {
		path = DefaultPath()
	}
	who := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		who = u.Username
	}
	return &Log{Path: path, who: who}
}

// Write appends one entry. An audit log that cannot be written must not go unnoticed, so the error is returned
// and the session refuses the statement (see session.audit).
func (l *Log) Write(e Entry) error {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.Time = e.Time.UTC()
	if e.User == "" {
		e.User = l.who
	}
	if len(e.Statement) > maxStatement {
		e.Statement = strings.ToValidUTF8(e.Statement[:maxStatement], "") + "\n-- (truncated)"
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		return err
	}
	unlock, err := config.LockFile(l.Path) // the terminal and the web server may log at the same time
	if err != nil {
		return err
	}
	defer unlock()
	limit := l.Limit
	if limit <= 0 {
		limit = maxLogSize
	}
	if st, err := os.Stat(l.Path); err == nil && st.Size()+int64(len(line)) > limit {
		if err := os.Rename(l.Path, l.Path+".1"); err != nil { // one generation back is kept
			return err
		}
	}
	f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadyFor refuses a connection whose bootstrap statements could not be logged: the driver runs them while it opens
// the connection, so the check comes before that. A nil log (auditing is off) allows everything.
func (l *Log) ReadyFor(c config.Connection) error {
	if l == nil || len(c.Bootstrap) == 0 {
		return nil
	}
	if _, err := l.probe(); err != nil {
		return fmt.Errorf("audit log %s cannot be written, so the bootstrap statements were not run: %w", l.Path, err)
	}
	return nil
}

// probe checks that the log can be appended to, creating it when missing.
func (l *Log) probe() (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		return false, err
	}
	f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

// Read returns the newest limit entries of the log (limit <= 0: all), oldest first, that match the filter
// (a case-insensitive substring of the connection, statement, user or error; "" = all). Lines that are not
// entries are skipped.
func Read(path, filter string, limit int) ([]Entry, error) {
	if path == "" {
		path = DefaultPath()
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	filter = strings.ToLower(filter)
	var out []Entry
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e Entry
		if json.Unmarshal([]byte(line), &e) != nil || e.Time.IsZero() {
			continue
		}
		if filter != "" && !strings.Contains(strings.ToLower(e.Connection+"\n"+e.Statement+"\n"+e.User+"\n"+e.Error), filter) {
			continue
		}
		out = append(out, e)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
