package web

import (
	"context"
	"fmt"
	"manydb/internal/db"
	"net/http"
	"slices"
	"time"
)

const maxPins = 8

// pinTTL is how long a pinned connection may sit unused before it is released (an open transaction holds locks).
var pinTTL = 10 * time.Minute

// sweepPins releases the pins that have been idle for ttl; one with a statement still running is not idle. A tab that
// had a transaction open is remembered, so its next run is refused (lostTx) instead of committing on a new connection.
func (ss *session) sweepPins(ttl time.Duration) {
	ss.pinMu.Lock()
	var old []db.Session
	for tab, p := range ss.pins {
		if ss.pinBusy[tab] == 0 && time.Since(ss.pinUsed[tab]) > ttl {
			old = append(old, p)
			if st := ss.pinTx[tab]; st.tx {
				if ss.pinLost == nil {
					ss.pinLost = map[string]lostPin{}
				}
				ss.pinLost[tab] = lostPin{auto: st.auto, idle: ttl}
			}
			delete(ss.pins, tab)
			delete(ss.pinUsed, tab)
			delete(ss.pinTx, tab)
		}
	}
	ss.pinMu.Unlock()
	for _, p := range old {
		p.Close()
		ss.srv.con.add(ss.conn.Name, "-- a pinned query tab idle for "+ttl.String()+" was closed; anything it had open (BEGIN, temp tables) was rolled back")
	}
}

// lostPin is a tab whose open transaction the sweep rolled back; auto as in pinState.
type lostPin struct {
	auto bool
	idle time.Duration
}

// lostTx answers the first request of a tab after its open transaction was rolled back: nothing runs, because what was
// meant for the transaction would be committed on its own. The error carries the tab's state like a run's answer does,
// so the browser stops showing the transaction as open.
func (ss *session) lostTx(tab string) error {
	ss.pinMu.Lock()
	l, ok := ss.pinLost[tab]
	delete(ss.pinLost, tab)
	ss.pinMu.Unlock()
	if tab == "" || !ok {
		return nil
	}
	return &apiErr{Code: http.StatusBadRequest, Msg: fmt.Sprintf("the transaction of this tab was rolled back after %d idle minutes, so this was not run; start again from BEGIN", int(l.idle.Minutes())),
		Extra: map[string]any{"transactionLost": true, "pinned": !l.auto, "inTx": false, "autoPinned": false}}
}

// capsOf are the capabilities of the connection a tab runs on: a SET on a pinned one may have changed how it reads strings.
func (ss *session) capsOf(tab string) db.Capabilities {
	ss.pinMu.Lock()
	p := ss.pins[tab]
	ss.pinMu.Unlock()
	if p != nil {
		return p.Caps()
	}
	return ss.o.Sess.Caps()
}

func isPinner(s db.Session) bool { _, ok := s.(db.Pinner); return ok }

// pinned is the session a query tab runs on: its dedicated connection (made on first use) when the tab
// is pinned, else the pool. BEGIN, SET and temp tables then carry over between the tab's statements.
// shortcut: a database switch leaves a pinned connection on the old database; unpin the tab and run again.
func (ss *session) pinned(tab string) (db.Session, error) {
	if tab == "" {
		return ss.o.Sess, nil
	}
	if err := ss.lostTx(tab); err != nil { // swept since the caller looked
		return nil, err
	}
	ss.pinMu.Lock()
	defer ss.pinMu.Unlock()
	if ss.pinUsed == nil {
		ss.pinUsed = map[string]time.Time{}
	}
	ss.pinUsed[tab] = time.Now()
	if p := ss.pins[tab]; p != nil {
		return p, nil
	}
	pn, ok := ss.o.Sess.(db.Pinner)
	if !ok {
		return nil, bad("%s cannot pin a connection to a tab", ss.conn.Driver)
	}
	if len(ss.pins) >= maxPins {
		return nil, bad("%d tabs are already pinned; unpin one first", maxPins)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := pn.Pin(ctx)
	if err != nil {
		return nil, bad("%v", err)
	}
	if ss.pins == nil {
		ss.pins = map[string]db.Session{}
	}
	ss.pins[tab] = p
	return p, nil
}

// usePin is pinned for a run: until release is called the connection counts as in use, however long a statement takes,
// and its idle time starts at release.
func (ss *session) usePin(tab string) (sess db.Session, release func(), err error) {
	if tab == "" {
		return ss.o.Sess, func() {}, nil
	}
	count := func(n int) {
		ss.pinMu.Lock()
		defer ss.pinMu.Unlock()
		if ss.pinBusy == nil {
			ss.pinBusy = map[string]int{}
		}
		if ss.pinBusy[tab] += n; ss.pinBusy[tab] == 0 {
			delete(ss.pinBusy, tab)
		}
		if ss.pins[tab] != nil {
			ss.pinUsed[tab] = time.Now()
		}
	}
	count(1) // before the connection is looked up: the sweep must not take it in between
	if sess, err = ss.pinned(tab); err != nil {
		count(-1)
		return nil, nil, err
	}
	return sess, func() { count(-1) }, nil
}

// saveOn is the session the edits of a query tab's result are planned and sent on, as in the terminal: the tab's own
// connection while it has one, so that they join its open transaction, else the pool.
func (ss *session) saveOn(tab string, ref db.ObjRef) (db.Session, func(), error) {
	if err := ss.lostTx(tab); err != nil {
		return nil, nil, err
	}
	ss.pinMu.Lock()
	if ss.pins[tab] == nil {
		tab = ""
	}
	ss.pinMu.Unlock()
	sess, release, err := ss.usePin(tab)
	if err == nil && tab != "" && ss.otherNames(tab, sess) && !db.SameTable(ref, sess, ss.o.Sess) {
		release()
		return nil, nil, bad("%v", db.ErrOtherNames)
	}
	return sess, release, err
}

// atomic is whether a batch that fails on sess leaves nothing behind. A MySQL pin runs it without a BEGIN of its own,
// which would commit the user's transaction.
func (ss *session) atomic(sess db.Session) bool {
	return ss.o.Sess.Caps().Transactions && !(sess != ss.o.Sess && ss.o.Sess.Caps().Dialect == "mysql")
}

// otherNames is whether a table name may mean another table on the tab's connection than on the pool.
func (ss *session) otherNames(tab string, pin db.Session) bool {
	ss.pinMu.Lock()
	moved := ss.pinTx[tab].moved
	ss.pinMu.Unlock()
	return moved || !db.SameNames(pin, ss.o.Sess)
}

// moved notes that a statement changed what names mean on the tab's connection (db.MovesNames).
func (ss *session) moved(tab string) {
	ss.pinMu.Lock()
	defer ss.pinMu.Unlock()
	if ss.pinTx == nil {
		ss.pinTx = map[string]pinState{}
	}
	st := ss.pinTx[tab]
	st.moved = true
	ss.pinTx[tab] = st
}

// pinState: auto = BEGIN pinned the tab (the pin is released again at COMMIT / ROLLBACK); tx = a transaction is
// open, guessed from the statements for drivers that cannot say (db.TxReporter); moved = see otherNames.
type pinState struct{ auto, tx, moved bool }

// autoPin gives an unpinned tab its own connection when the batch opens a transaction, so that it carries over to the
// tab's next run instead of autocommitting on another pooled connection, or when its statements build on each other
// (SET, a temporary table). With every pin taken, only the transaction is worth an error.
func (ss *session) autoPin(tab, pin string, stmts []db.Stmt) (string, bool) {
	dialect := ss.o.Sess.Caps().Dialect
	if pin != "" || tab == "" || !isPinner(ss.o.Sess) || !db.OneConnection(dialect, stmts) {
		return pin, false
	}
	ss.pinMu.Lock()
	full := len(ss.pins) >= maxPins
	ss.pinMu.Unlock()
	if full && !slices.ContainsFunc(stmts, func(s db.Stmt) bool { return db.TxVerb(dialect, s.Text) == 1 }) {
		return pin, false
	}
	return tab, true
}

// afterRun records what ran on a pinned tab and answers whether it is still pinned and holds a transaction; a pin
// that BEGIN made is released once the transaction is over.
func (ss *session) afterRun(pin string, auto bool, ran []string) (pinned, inTx bool) {
	if pin == "" {
		return false, false
	}
	ss.pinMu.Lock()
	p, st := ss.pins[pin], ss.pinTx[pin]
	st.auto = st.auto || auto
	ss.pinMu.Unlock()
	if p == nil {
		return false, false
	}
	st.tx = db.InTx(p, db.TxAfter(ss.o.Sess.Caps().Dialect, st.tx, ran))
	if st.auto && !st.tx {
		ss.releasePin(pin)
		return false, false
	}
	ss.pinMu.Lock()
	if ss.pinTx == nil {
		ss.pinTx = map[string]pinState{}
	}
	ss.pinTx[pin] = st
	ss.pinMu.Unlock()
	return true, st.tx
}

func (ss *session) releasePin(tab string) {
	ss.pinMu.Lock()
	p := ss.pins[tab]
	delete(ss.pins, tab)
	delete(ss.pinTx, tab)
	delete(ss.pinUsed, tab)
	delete(ss.pinLost, tab)
	ss.pinMu.Unlock()
	if p != nil {
		p.Close() // ends an open transaction
	}
}

func (ss *session) releasePins() {
	ss.pinMu.Lock()
	ps := ss.pins
	ss.pins, ss.pinTx = nil, nil
	ss.pinMu.Unlock()
	for _, p := range ps {
		p.Close()
	}
}

// pinTab: POST {tab} pins the tab now (so the toggle shows the truth), DELETE releases it.
func (s *Server) pinTab(ss *session, r *http.Request) (any, error) {
	if r.Method == http.MethodDelete {
		ss.releasePin(r.PathValue("tab"))
		return nil, nil
	}
	ss.lostTx(r.PathValue("tab")) // pinned anew: what was open before no longer matters
	_, err := ss.pinned(r.PathValue("tab"))
	return nil, err
}
