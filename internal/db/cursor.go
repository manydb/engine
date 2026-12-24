package db

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
)

// Cursor is the rest of a result whose first page ExecCursor returned: the statement is still open on the server,
// so the next page is read where the last one stopped instead of running the statement again.
type Cursor interface {
	// Next reads up to limit more rows; Truncated says whether even more follow. Once the last row was read, or on
	// any error, the cursor has closed itself. A *CursorGone error means the caller has to run the statement again.
	Next(ctx context.Context, limit int) (*Result, error)
	// Close may be called at any time, also twice or while Next runs (which it stops).
	Close() error
}

// CursorExecer is implemented by sessions that may leave a cut result open. ExecCursor is Exec, plus a cursor when
// more rows follow and the driver could keep the statement open; a nil cursor is always a valid answer.
type CursorExecer interface {
	ExecCursor(ctx context.Context, stmt string, limit int) (*Result, Cursor, error)
}

// ExecCursor runs stmt with a cursor where sess offers one, else it is Exec.
func ExecCursor(ctx context.Context, sess Session, stmt string, limit int) (*Result, Cursor, error) {
	if c, ok := sess.(CursorExecer); ok {
		return c.ExecCursor(ctx, stmt, limit)
	}
	res, err := sess.Exec(ctx, stmt, limit)
	return res, nil, err
}

// An open cursor costs the server a connection, an old snapshot and a table lock that a structure change waits for,
// so it is given up soon and only a few are kept per session (the pools allow MaxCursors connections on top).
const MaxCursors = 4

// CursorIdle is how long a cursor waits for the next page (a variable for the tests).
var CursorIdle = time.Minute

// CursorGone says why a cursor cannot deliver the next page.
type CursorGone struct{ Why string }

func (e *CursorGone) Error() string { return "the open result is gone: " + e.Why }

// RerunNotice is what the UIs say after they ran a statement again because its cursor was gone.
func RerunNotice(why string) string {
	return "The statement ran again (" + why + "), so rows that changed in between may differ"
}

// ReorderedNotice is what they say when the rows of the second run do not start with the ones that were on screen.
const ReorderedNotice = "The statement ran again and its rows came in another order, so the whole result was replaced"

// UnorderedNote is what they say about a page that is Unordered.
const UnorderedNote = "The pages of this table have no fixed order: a row may be on two of them, and another on none. Sort by a column with different values."

// CursorStatement reports a statement a cursor may keep open: one plain SELECT / WITH that writes and locks nothing.
func CursorStatement(lexer, stmt string) bool {
	if _, ok := DialectFor(lexer); !ok || !IsReadOnly(lexer, stmt) || SeveralReads(lexer, stmt) || len(Split(lexer, stmt)) != 1 {
		return false
	}
	dialect, _ := cutLexer(lexer)
	up := upper(scan(lexer, stmt))
	if len(up) == 0 || up[0] != "SELECT" && up[0] != "WITH" || hasAny(up, "INTO", "FOR", "LOCK") || ChangesSession(dialect, stmt) {
		return false
	}
	switch dialect {
	case "mysql": // the system tables of mysql.* are not all InnoDB (quoted or not: the text decides)
		return !strings.Contains(strings.ToLower(stmt), "mysql")
	case "mssql": // table hints that take or keep locks, and another database, which may not use row versions
		if hasAny(up, "UPDLOCK", "XLOCK", "TABLOCK", "TABLOCKX", "PAGLOCK", "ROWLOCK", "HOLDLOCK", "SERIALIZABLE", "REPEATABLEREAD", "READCOMMITTEDLOCK") {
			return false
		}
		dots := 0
		for i, w := range up {
			switch {
			case w == ".":
				dots++
			case i > 0 && up[i-1] != ".":
				dots = 0
			}
			if dots > 1 {
				return false
			}
		}
	}
	return true
}

// RawCursor is what a driver hands to HoldCursor. Next and Close never overlap; Cancel stops a running Next and is
// called before Close unless the rows were read to the end.
type RawCursor struct {
	Next   func(limit int) (*Result, error)
	Cancel func()
	Close  func()
}

type heldCursor struct {
	raw    RawCursor
	server string
	owner  any
	seq    int
	run    sync.Mutex // held while the driver works
	done   chan struct{}

	mu    sync.Mutex
	why   string // set once: closed, and why
	timer *time.Timer
}

// open cursors of this process, by server: a write has to find the ones other tabs and sessions hold.
var cursors struct {
	sync.Mutex
	seq  int
	open map[string]map[*heldCursor]bool
}

// CursorServer names the server a connection reaches, for HoldCursor and YieldCursors.
func CursorServer(c config.Connection) string {
	if c.Host == "" {
		return c.Driver + "|" + c.Database // a file
	}
	return fmt.Sprintf("%s|%s|%d", c.Driver, strings.ToLower(c.Host), c.EffectivePort())
}

// HoldCursor makes raw a Cursor that closes itself after CursorIdle, when a write yields to it (YieldCursors), when
// owner (the driver's pool) closes, or as the oldest once owner has more than MaxCursors.
func HoldCursor(server string, owner any, raw RawCursor) Cursor {
	h := &heldCursor{raw: raw, server: server, owner: owner, done: make(chan struct{})}
	cursors.Lock()
	if cursors.open == nil {
		cursors.open = map[string]map[*heldCursor]bool{}
	}
	if cursors.open[server] == nil {
		cursors.open[server] = map[*heldCursor]bool{}
	}
	cursors.seq++
	h.seq = cursors.seq
	var oldest *heldCursor
	n := 0
	for o := range cursors.open[server] {
		if o.owner == owner {
			n++
			if oldest == nil || o.seq < oldest.seq {
				oldest = o
			}
		}
	}
	cursors.open[server][h] = true
	cursors.Unlock()
	if n >= MaxCursors {
		oldest.close(fmt.Sprintf("more than %d results were open", MaxCursors))
	}
	h.mu.Lock()
	if h.why == "" {
		h.timer = time.AfterFunc(CursorIdle, h.idle)
	}
	h.mu.Unlock()
	return h
}

func (h *heldCursor) idle() { h.close("it was not used for a minute") }

// take marks the cursor closed; false when it already was.
func (h *heldCursor) take(why string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.why != "" {
		return false
	}
	h.why = why
	if h.timer != nil {
		h.timer.Stop()
	}
	cursors.Lock()
	delete(cursors.open[h.server], h)
	if len(cursors.open[h.server]) == 0 {
		delete(cursors.open, h.server)
	}
	cursors.Unlock()
	return true
}

func (h *heldCursor) close(why string) {
	if !h.take(why) {
		<-h.done // whoever closes it is still busy: a write must not start before the locks are gone
		return
	}
	h.raw.Cancel()
	h.run.Lock()
	h.raw.Close()
	h.run.Unlock()
	close(h.done)
}

func (h *heldCursor) Close() error { h.close("it was closed"); return nil }

func (h *heldCursor) reason() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.why
}

func (h *heldCursor) Next(ctx context.Context, limit int) (*Result, error) {
	h.run.Lock()
	defer h.run.Unlock()
	h.mu.Lock()
	if h.why != "" {
		h.mu.Unlock()
		return nil, &CursorGone{h.why}
	}
	h.timer.Stop() // a slow page is not idle
	h.mu.Unlock()
	start := time.Now()
	stop := context.AfterFunc(ctx, h.raw.Cancel)
	res, err := h.raw.Next(limit)
	if !stop() && err == nil {
		err = ctx.Err() // cancelled at the last moment: the statement is dead even though this page arrived
	}
	if err == nil && res.Truncated {
		res.Duration = time.Since(start)
		h.mu.Lock()
		if h.why == "" {
			h.timer = time.AfterFunc(CursorIdle, h.idle)
		}
		h.mu.Unlock()
		return res, nil
	}
	why := "every row was read"
	if err != nil {
		why = err.Error()
	}
	if h.take(why) { // else a closer waits for h.run and does the rest
		if err != nil {
			h.raw.Cancel()
		}
		h.raw.Close()
		close(h.done)
	} else if err != nil {
		err = &CursorGone{h.reason()}
	}
	switch {
	case ctx.Err() != nil && err != nil:
		return nil, ctx.Err()
	case err != nil:
		if _, ok := err.(*CursorGone); !ok {
			err = &CursorGone{why}
		}
		return nil, err
	}
	res.Duration = time.Since(start)
	return res, nil
}

func closeCursors(server, why string, match func(*heldCursor) bool) (closed bool) {
	cursors.Lock()
	var list []*heldCursor
	for s, m := range cursors.open {
		for h := range m {
			if (server == "" || s == server) && match(h) {
				list = append(list, h)
			}
		}
	}
	cursors.Unlock()
	var wg sync.WaitGroup
	for _, h := range list {
		wg.Add(1)
		go func() { defer wg.Done(); h.close(why) }()
	}
	wg.Wait()
	return len(list) > 0
}

// CloseCursors closes the cursors held on a driver's pool; the driver calls it before it closes the pool.
func CloseCursors(owner any) {
	closeCursors("", "the connection was closed", func(h *heldCursor) bool { return h.owner == owner })
}

// YieldCursors closes every cursor this process has open on server and waits until they are. Drivers call it before
// anything that may write: a structure change (or, on some engines, any write) would wait for the lock of our own cursor.
func YieldCursors(server string) {
	closeCursors(server, "a change was sent to the server", func(*heldCursor) bool { return true })
}

// SpareCursors closes the cursors this process has open on server because another statement was refused for want of
// what they hold (memory, a place among the running queries); true when there were any, so that it is worth sending again.
func SpareCursors(server string) bool {
	return closeCursors(server, "the server had no room for another query", func(*heldCursor) bool { return true })
}

// YieldFor is YieldCursors when stmt may write. Transaction control and session settings are neither.
func YieldFor(server, dialect, stmt string) {
	cursors.Lock()
	n := len(cursors.open[server])
	cursors.Unlock()
	if n == 0 || IsReadOnly(dialect, stmt) || TxVerb(dialect, stmt) != 0 {
		return
	}
	if up := upper(scan(dialect, stmt)); len(up) > 0 && (up[0] == "SET" || up[0] == "USE" || up[0] == "RESET") {
		return
	}
	YieldCursors(server)
}

// CursorContext is the context a cursor's statement runs under: it ends with ctx only until keep is called (false:
// ctx ended first), so the statement outlives the request that started it.
func CursorContext(ctx context.Context) (qctx context.Context, cancel func(), keep func() bool) {
	qctx, cancel = context.WithCancel(context.WithoutCancel(ctx))
	return qctx, cancel, context.AfterFunc(ctx, cancel)
}
