package web

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"manydb/internal/db"
)

// lateRun is the running batch of a query tab. A page that cancels closes its request, so it cannot see what became of the
// statement; it asks here afterwards.
type lateRun struct {
	done chan struct{}
	note string // set before done is closed

	tx             db.TxTrack // for a driver that cannot say whether a transaction is open
	hit            string     // what became of the statement the cancel hit
	saved, pending int        // writes that had finished before the one that was cancelled: saved, and waiting for a COMMIT
}

// maxLate bounds the notes that are kept for pages that never ask.
const maxLate = 64

// startRun notes that a run begins, under the name the page gave it, else that of its tab; call the result when it is over.
func (ss *session) startRun(r *http.Request, run *execRun) func() {
	l := &lateRun{done: make(chan struct{})}
	run.late = l
	key := cmp.Or(run.name, run.tab)
	if key == "" {
		return func() {}
	}
	ss.pinMu.Lock()
	l.tx.Open = ss.pinTx[run.pin].tx
	ss.pinMu.Unlock()
	ss.mu.Lock()
	if ss.late == nil {
		ss.late = map[string]*lateRun{}
	}
	if len(ss.late) >= maxLate {
		maps.DeleteFunc(ss.late, func(_ string, l *lateRun) bool {
			select {
			case <-l.done:
				return true
			default:
				return false
			}
		})
	}
	ss.late[key] = l
	ss.mu.Unlock()
	return func() {
		ss.mu.Lock()
		if l.saved == 1 {
			l.note = "A statement had finished before the cancel: what it changed is saved."
		} else if l.saved > 1 {
			l.note = fmt.Sprintf("%d statements had finished before the cancel: what they changed is saved.", l.saved)
		}
		l.note = strings.TrimSpace(l.note + " " + l.hit)
		if r.Context().Err() == nil && ss.late[key] == l { // the page has the answer
			delete(ss.late, key)
		}
		ss.mu.Unlock()
		close(l.done)
	}
}

// noteLate keeps what the page has to know about a run it cancelled: that writes are saved, or may be.
func (ss *session) noteLate(r *http.Request, sess db.Session, run execRun, stmt string, err error) {
	l, dialect := run.late, ss.o.Sess.Caps().Dialect
	if l == nil {
		return
	}
	l.tx.Ran(dialect, stmt, err == nil, err == nil)
	inTx := db.InTx(sess, l.tx.Open)
	if r.Context().Err() != nil {
		if l.hit == "" { // the statement the cancel hit: nothing is sent after it
			l.hit = db.CancelNote(dialect, stmt, inTx, err)
		}
		return
	}
	switch own := db.CommitsItself(dialect, stmt); {
	case err != nil:
	case db.IsCommit(dialect, stmt):
		l.saved, l.pending = l.saved+l.pending, 0
	case db.TxVerb(dialect, stmt) < 0:
		l.pending = 0
	case db.IsReadOnly(dialect, stmt) || db.TxVerb(dialect, stmt) > 0:
	case inTx && !own:
		l.pending++
	default:
		l.saved, l.pending = l.saved+l.pending+1, 0
	}
}

// execLate answers what became of the cancelled run ?run= (or the last one of ?tab=), as soon as the server has answered:
// {"note": ""} when there is nothing to add to "cancelled".
func (s *Server) execLate(ss *session, r *http.Request) (any, error) {
	key := cmp.Or(r.URL.Query().Get("run"), r.URL.Query().Get("tab"))
	ss.mu.Lock()
	l := ss.late[key]
	ss.mu.Unlock()
	if l == nil {
		return map[string]string{"note": ""}, nil
	}
	select {
	case <-l.done:
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
		return map[string]string{"note": "The server is still at work on the statement: see the process list."}, nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.late[key] == l {
		delete(ss.late, key)
	}
	return map[string]string{"note": l.note}, nil
}
