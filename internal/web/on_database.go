package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Two browser tabs may show one session, and a session has one current database. A page names the database (and, for
// SQL, the schema) it is showing in these headers, percent-encoded; when the session is on another one by then, because
// the other tab switched it, the request is refused instead of running there. A client that sends no header is not checked.
const (
	onDatabaseHeader = "X-Manydb-Database"
	onSchemaHeader   = "X-Manydb-Schema"
)

// switchWait is how long a database switch waits for a write that is still running.
var switchWait = 2 * time.Second

// onDatabase refuses a request whose page shows another database or schema than the session is on.
func (ss *session) onDatabase(r *http.Request) error {
	check := func(header, what, now string) error {
		v := r.Header.Values(header)
		if len(v) == 0 {
			return nil
		}
		want, err := url.PathUnescape(v[0])
		if err != nil {
			return bad("%s is not percent-encoded", header)
		}
		if want == now {
			return nil
		}
		return &apiErr{Code: http.StatusConflict, Msg: fmt.Sprintf("nothing was run: this workspace was switched from %s %q to %q in another window", what, want, now),
			Extra: map[string]any{"moved": what, "database": ss.o.Sess.CurrentDatabase(), "schema": ss.o.Sess.CurrentSchema()}}
	}
	if err := check(onDatabaseHeader, "database", ss.o.Sess.CurrentDatabase()); err != nil {
		return err
	}
	return check(onSchemaHeader, "schema", ss.o.Sess.CurrentSchema())
}

// holdsDatabase is a handler that plans or writes: from its check to its end the session stays on the database the page named.
func holdsDatabase(h sessHandler) sessHandler {
	return func(ss *session, r *http.Request) (any, error) {
		if len(r.Header.Values(onDatabaseHeader)) == 0 {
			return h(ss, r)
		}
		ss.dbMu.RLock()
		defer ss.dbMu.RUnlock()
		if err := ss.onDatabase(r); err != nil { // again: a switch may have ended while this waited
			return nil, err
		}
		return h(ss, r.WithContext(context.WithValue(r.Context(), holdsKey{}, true)))
	}
}

// holdsKey marks a request that holds dbMu for reading, for typedUse: not every route that runs SQL does.
type holdsKey struct{}

// lockDatabase waits for the writes in flight and keeps new ones out until unlock.
func (ss *session) lockDatabase() (unlock func(), err error) {
	for end := time.Now().Add(switchWait); !ss.dbMu.TryLock(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			return nil, &apiErr{Code: http.StatusConflict, Msg: fmt.Sprintf("a statement or a job is still running on %s; wait for it or cancel it, then switch", ss.o.Sess.CurrentDatabase())}
		}
	}
	return ss.dbMu.Unlock, nil
}

// typedUse runs a USE that came as SQL. It waits like a switch made in the app, so a script or a job of another tab does
// not go on in the new database. A request that holds the lock for reading lets go for that long; when another tab switched in
// the gap before it is held again, the error stops the rest of the script.
func (ss *session) typedUse(r *http.Request, use func()) error {
	run := func() (database, schema string, err error) {
		unlock, err := ss.lockDatabase()
		if err != nil {
			return "", "", err
		}
		defer unlock()
		use()
		return ss.o.Sess.CurrentDatabase(), ss.o.Sess.CurrentSchema(), nil
	}
	if r.Context().Value(holdsKey{}) == nil {
		_, _, err := run()
		return err
	}
	var database, schema string
	var err error
	func() {
		ss.dbMu.RUnlock()
		defer ss.dbMu.RLock() // after a panic too: the request unlocks it once more
		if database, schema, err = run(); useGap != nil {
			useGap()
		}
	}()
	if now := ss.o.Sess.CurrentDatabase(); err == nil && (now != database || ss.o.Sess.CurrentSchema() != schema) {
		return fmt.Errorf("another tab switched the connection to %s right after this statement; the script stops here", now)
	}
	return err
}

// useGap lets a test act between the two locks of typedUse.
var useGap func()
