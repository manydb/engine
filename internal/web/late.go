package web

import (
	"net/http"
	"time"

	"manydb/internal/db"
)

// lateRun is the running batch of a query tab. A page that cancels closes its request, so it cannot see what became of the
// statement; it asks here afterwards.
type lateRun struct {
	done chan struct{}
	note string // set before done is closed
}

// startRun notes that tab runs something; call the result when it is over.
func (ss *session) startRun(r *http.Request, tab string) func() {
	if tab == "" {
		return func() {}
	}
	l := &lateRun{done: make(chan struct{})}
	ss.mu.Lock()
	if ss.late == nil {
		ss.late = map[string]*lateRun{}
	}
	ss.late[tab] = l
	ss.mu.Unlock()
	return func() {
		ss.mu.Lock()
		if r.Context().Err() == nil && ss.late[tab] == l { // the page has the answer
			delete(ss.late, tab)
		}
		ss.mu.Unlock()
		close(l.done)
	}
}

// noteLate keeps what the page has to know about a statement it cancelled: that a write is saved, or may be.
func (ss *session) noteLate(r *http.Request, sess db.Session, run execRun, stmt string, err error) {
	if r.Context().Err() == nil {
		return
	}
	ss.pinMu.Lock()
	guess := run.auto || ss.pinTx[run.pin].tx
	ss.pinMu.Unlock()
	note := db.CancelNote(ss.o.Sess.Caps().Dialect, stmt, db.InTx(sess, guess), err)
	if note == "" {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if l := ss.late[run.tab]; l != nil {
		l.note = note
	}
}

// execLate answers what became of the run ?tab= cancelled, as soon as the server has answered: {"note": ""} when there is
// nothing to add to "cancelled".
func (s *Server) execLate(ss *session, r *http.Request) (any, error) {
	tab := r.URL.Query().Get("tab")
	ss.mu.Lock()
	l := ss.late[tab]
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
	if ss.late[tab] == l {
		delete(ss.late, tab)
	}
	return map[string]string{"note": l.note}, nil
}
