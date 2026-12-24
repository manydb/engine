package web

import (
	"context"
	"crypto/subtle"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/safemode"
	"manydb/internal/tools"
	"manydb/internal/ui"
)

const (
	maxCachedResults = 50
	maxCachedBytes   = 256 << 20 // of all cached results together
	smallResult      = 1 << 20   // one below this is never dropped for its bytes: 50 of them are nothing, and somebody may be editing it
	maxPlans         = 20        // previewed changes that were not sent; every open dialog needs one
	maxPlanBytes     = 64 << 20  // of all of them together
	maxSessions      = 32
	idleSessionTTL   = time.Hour
)

// cached is a result the browser may edit: the original driver values stay on the server so
// bytes, times and decimals round-trip without a JSON type system.
type cached struct {
	ref   db.ObjRef // zero Name = not editable
	cols  []db.Column
	page  db.RowQuery // what a table page was read with
	res   *db.Result
	stmt  string   // the query it came from, "" = a table page
	grown db.Grown // for the rows Load more adds
	tab   string   // the query tab that ran it, "" = a table page: its edits are sent on that tab's connection
	size  int64    // about how many bytes res holds
}

// plan is a previewed change waiting for apply.
type plan struct {
	stmts []db.Statement
	src   string      // the result it was planned from, "" = none
	tab   string      // see cached.tab
	ref   db.ObjRef   // the table of that result
	rows  []db.Change // the row changes behind it, whose rows are logged before the commit (log_original_values)
	size  int64       // about how many bytes stmts take
}

type session struct {
	id      string
	conn    config.Connection
	named   atomic.Pointer[string] // the connection's name since it was renamed, else nil (see name)
	left    atomic.Pointer[string] // "deleted" or "edited": the connection is not what the session was opened with any more (followConns)
	renames int64                  // the renames of connections that its name goes by; under Server.mu (followConns)
	locked  atomic.Bool            // the connection was made read-only after the session was opened (tighten)
	o       *ui.Opened
	level   safemode.Level
	srv     *Server
	stop    chan struct{}
	once    sync.Once      // close runs once
	live    sync.WaitGroup // in-flight handlers; close waits for them

	dbMu     sync.RWMutex // held for reading while something writes to the current database, for writing while it is switched
	mu       sync.Mutex
	lastUsed time.Time
	lost     atomic.Value // string: why the last keep-alive ping failed, "" = it answered
	busy     int          // handlers currently running; the reaper leaves such a session alone
	gen      int          // bumped whenever colCache is cleared, so a stale fetch is not stored
	migs     map[string]*tools.Migration
	jobs     map[string]*job // background imports and searches
	spooled  int64           // bytes reserved by import spools in flight (guarded by mu)
	jobDisk  int64           // per-session temp-file budget in bytes; 0 = defaultJobDisk
	results  map[string]*cached
	order    []string
	plans    map[string]*plan
	planIDs  []string // of plans, the oldest first
	colCache map[db.ObjRef][]db.Column
	late     map[string]*lateRun // query tab -> its running or cancelled batch (guarded by mu)
	applying bool
	apply    *applyRun         // the plan that is being sent, nil when none is
	notices  map[string]string // notice id -> the result's message
	noticeQ  []string
	sideMu   sync.Mutex
	sideO    *ui.Opened // second connection for the process list, so it answers while the workspace is busy
	pinMu    sync.Mutex
	pins     map[string]db.Session // query tab id -> its dedicated connection (db.Pinner)
	pinUsed  map[string]time.Time  // query tab id -> last statement (guarded by pinMu)
	pinBusy  map[string]int        // query tab id -> runs in progress on its connection (guarded by pinMu)
	pinLost  map[string]lostPin    // query tab id -> its open transaction was rolled back by the sweep (guarded by pinMu)
	curMu    sync.Mutex
	curs     map[string]*openResult // cursor id -> a cut result still open on the server (cursors.go)
	pinTx    map[string]pinState    // query tab id -> how it was pinned and whether a transaction is open (guarded by pinMu)
}

// name is the connection's name now: it may have been renamed while the session is open.
func (ss *session) name() string {
	if n := ss.named.Load(); n != nil {
		return *n
	}
	return ss.conn.Name
}

// putNotice remembers a result's server notices (kept apart from results so they never evict an editable one).
func (ss *session) putNotice(msg string) string {
	if _, ns := noticeLines(msg); len(ns) == 0 {
		return ""
	}
	id := randID(6)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.notices == nil {
		ss.notices = map[string]string{}
	}
	ss.notices[id] = msg
	ss.noticeQ = append(ss.noticeQ, id)
	for len(ss.noticeQ) > maxCachedResults {
		delete(ss.notices, ss.noticeQ[0])
		ss.noticeQ = ss.noticeQ[1:]
	}
	return id
}

func (s *Server) findConn(name string) (config.Connection, bool) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	for _, c := range s.o.Conns {
		if c.Name == name {
			return c, true
		}
	}
	return config.Connection{}, false
}

func (s *Server) newSession(ctx context.Context, c config.Connection) (*session, error) {
	_, renames := s.o.State.NameNow("", 0)
	o, err := s.o.Connect(ctx, c)
	if err != nil {
		return nil, err
	}
	def := c.SafeMode
	if def == "" {
		def = s.o.Cfg.General.DefaultSafeMode
	}
	lvl, _ := safemode.Parse(def) // unknown value parses to Safe2: fail closed
	ss := &session{
		id: randID(8), conn: c, renames: renames, o: o, level: lvl, srv: s, stop: make(chan struct{}),
		results: map[string]*cached{}, plans: map[string]*plan{}, colCache: map[db.ObjRef][]db.Column{},
		migs: map[string]*tools.Migration{}, jobs: map[string]*job{}, lastUsed: time.Now(),
	}
	s.mu.Lock()
	full := len(s.sessions) >= maxSessions
	s.mu.Unlock()
	if full { // free sessions idle for 10 minutes now instead of making everyone wait for the hourly reaper
		s.reapOnce(10 * time.Minute)
	}
	s.mu.Lock()
	if len(s.sessions) >= maxSessions {
		s.mu.Unlock()
		o.Close()
		return nil, fmt.Errorf("too many open sessions (%d); disconnect one first", maxSessions)
	}
	s.sessions[ss.id] = ss
	s.mu.Unlock()
	if s.o.Cfg.General.KeepAlive {
		go ss.keepAlive()
	}
	return ss, nil
}

func (ss *session) keepAlive() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			ss.pingOnce()
		case <-ss.stop:
			return
		}
	}
}

func (ss *session) pingOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	msg := ""
	if err := ss.o.Sess.Ping(ctx); err != nil {
		msg = err.Error()
	}
	ss.lost.Store(msg)
}

// close is idempotent. It waits (bounded) for in-flight handlers so they do not lose the pool.
func (ss *session) close() {
	ss.once.Do(func() {
		close(ss.stop)
		done := make(chan struct{})
		go func() { ss.live.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		ss.closeCursors("")
		ss.releasePins()
		ss.sideMu.Lock()
		if ss.sideO != nil {
			ss.sideO.Close()
		}
		ss.sideMu.Unlock()
		ss.o.Close()
		ss.mu.Lock()
		for _, j := range ss.jobs {
			j.mu.Lock()
			j.removeFile()
			j.mu.Unlock()
		}
		ss.mu.Unlock()
	})
}

// reapIdle closes sessions unused for ttl, so reloaded tabs do not leak pools forever.
func (s *Server) reapIdle(ctx context.Context, ttl time.Duration) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reapOnce(ttl)
		}
	}
}

func (s *Server) reapOnce(ttl time.Duration) {
	var old, live []*session
	s.mu.Lock()
	for id, ss := range s.sessions {
		ss.mu.Lock()
		idle := ss.busy == 0 && time.Since(ss.lastUsed) > ttl && !ss.jobsRunning()
		ss.mu.Unlock()
		if idle {
			delete(s.sessions, id)
			old = append(old, ss)
		} else {
			live = append(live, ss)
		}
	}
	s.mu.Unlock()
	for _, ss := range live {
		ss.sweepPins(pinTTL) // an active session must not keep a forgotten BEGIN open; closing is network I/O, so outside s.mu
	}
	for _, ss := range old {
		go ss.close()
	}
}

// jobsRunning reports an unfinished background job (caller holds ss.mu).
func (ss *session) jobsRunning() bool {
	for _, j := range ss.jobs {
		j.mu.Lock()
		d := j.done
		j.mu.Unlock()
		if !d {
			return true
		}
	}
	return false
}

func (s *Server) closeAll() {
	s.mu.Lock()
	all := s.sessions
	s.sessions = map[string]*session{}
	s.mu.Unlock()
	for _, ss := range all {
		ss.close()
	}
}

type sessHandler func(ss *session, r *http.Request) (any, error)

func (s *Server) withSession(h sessHandler) handler {
	return func(r *http.Request) (any, error) {
		s.mu.Lock()
		ss := s.sessions[r.PathValue("id")]
		if ss != nil {
			ss.live.Add(1) // under s.mu: close removes the entry first, then waits
		}
		s.mu.Unlock()
		if ss == nil {
			return nil, &apiErr{Code: http.StatusNotFound, Msg: "no such session (it was closed or the server restarted)"}
		}
		defer ss.live.Done()
		ss.mu.Lock()
		ss.lastUsed = time.Now()
		ss.busy++
		ss.mu.Unlock()
		defer func() {
			ss.mu.Lock()
			ss.busy--
			ss.lastUsed = time.Now() // idle time counts from the end of a long request
			ss.mu.Unlock()
		}()
		if r.Method != http.MethodGet && s.connMu.TryLock() { // the safe mode and read_only that another program gave the connection since hold for this request
			_ = s.reloadConns()
			s.connMu.Unlock()
		}
		if err := ss.onDatabase(r); err != nil {
			return nil, err
		}
		return h(ss, r)
	}
}

// ctxNoTimeout is ctx without the hard query_timeout_secs: exec handlers end when the client cancels
// (the keep-waiting prompt), the session stops, or a generous server cap passes (the larger of ten
// times query_timeout_secs and one hour), so a vanished client cannot leave a query running forever.
func (ss *session) ctxNoTimeout(r *http.Request) (context.Context, context.CancelFunc) {
	limit := time.Hour
	if n := ss.srv.cfg().General.QueryTimeoutSecs; n > 0 && time.Duration(n)*10*time.Second > limit {
		limit = time.Duration(n) * 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	go func() {
		select {
		case <-ss.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// ctx applies the configured query timeout on top of the request context.
func (ss *session) ctx(r *http.Request) (context.Context, context.CancelFunc) {
	if n := ss.srv.cfg().General.QueryTimeoutSecs; n > 0 {
		return context.WithTimeout(r.Context(), time.Duration(n)*time.Second)
	}
	return context.WithCancel(r.Context())
}

// clampLimit bounds a client-supplied row limit by the configured one: 0 or negative means "the
// configured limit", never "unlimited" (a request must not materialise a whole table).
func (ss *session) clampLimit(n int) int {
	if rl := ss.rowLimit(); n <= 0 || (rl > 0 && n > rl) {
		return rl
	}
	return n
}

// readOnlyViolation is the one place that enforces connection.read_only for the web UI: drivers that
// do not guard themselves (Redis, Mongo, ClickHouse, ...) would otherwise run the write.
func (ss *session) readOnlyViolation(stmts []db.Statement) error {
	return ss.readOnlyViolationAs(ss.o.Sess.Caps().Lexer(), stmts)
}

func (ss *session) readOnlyViolationAs(lexer string, stmts []db.Statement) error {
	if !ss.readOnly() {
		return nil
	}
	for _, st := range stmts {
		if !st.ReadOnly && !db.IsReadOnly(lexer, st.Text) {
			return &apiErr{Code: http.StatusForbidden, Msg: "this connection is read-only; data-changing statements are refused"}
		}
	}
	return nil
}

func (ss *session) rowLimit() int {
	st := ss.srv.o.State
	if st == nil {
		return ss.srv.cfg().General.RowLimit
	}
	return st.RowLimit(ss.name(), ss.srv.cfg().General.RowLimit)
}

// databaseMark ends the id of every result: one of another database must not be read again on this one, but one from before the
// session went to another database and came back may be.
func (ss *session) databaseMark() string {
	h := fnv.New64a()
	h.Write([]byte(ss.o.Sess.CurrentDatabase()))
	return fmt.Sprintf("%016x", h.Sum64())
}

// put stores a result and evicts the oldest ones that are too many or too large together.
func (ss *session) put(c *cached) string {
	c.size = valueBytes(c.res.Rows, c.res.Docs)
	id := randID(6) + ss.databaseMark()
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.results[id] = c
	ss.order = append(ss.order, id)
	ss.evict(id)
	return id
}

// evict drops the oldest results beyond maxCachedResults and maxCachedBytes, never the one named keep (caller holds ss.mu).
func (ss *session) evict(keep string) {
	ss.order = dropOldest(ss.order, keep, maxCachedResults, maxCachedBytes, func(id string) int64 { return ss.results[id].size }, func(id string) { delete(ss.results, id) })
}

// dropOldest drops the first of ids, of things that size and drop know, beyond a number and a sum of bytes, and returns the
// others. It never drops keep, nor a small one for its bytes.
func dropOldest(ids []string, keep string, number int, bytes int64, size func(string) int64, drop func(string)) []string {
	n, total := len(ids), int64(0)
	for _, id := range ids {
		total += size(id)
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		s := size(id)
		if id == keep || n <= number && (total <= bytes || s < smallResult) {
			return false
		}
		drop(id)
		n, total = n-1, total-s
		return true
	})
}

// keepPlan holds p under id until it is sent, given back or replaced (caller holds ss.mu). A preview belongs to a dialog,
// and one that was cancelled is known only by the newer one of the same result, or by the limits.
func (ss *session) keepPlan(id string, p *plan) {
	ss.plans[id] = p
	ss.planIDs = dropOldest(append(ss.planIDs, id), id, maxPlans, maxPlanBytes, func(id string) int64 { return ss.plans[id].size }, func(id string) { delete(ss.plans, id) })
}

// forgetPlan is for a plan that is being sent or was given back (caller holds ss.mu).
func (ss *session) forgetPlan(id string) {
	delete(ss.plans, id)
	ss.planIDs = slices.DeleteFunc(ss.planIDs, func(x string) bool { return x == id })
}

// planBytes is about what planned statements take in memory.
func planBytes(stmts []db.Statement) int64 {
	n := 0
	for _, st := range stmts {
		n += 200 + len(st.Text) + len(st.Display) + db.ArgBytes(st)
	}
	return int64(n)
}

// valueBytes is about what rows and their documents take in memory: the text and bytes of the values, and a fixed part for each.
func valueBytes(rows [][]any, docs []string) int64 {
	n := 0
	for _, row := range rows {
		n += 32 * len(row)
		for _, v := range row {
			switch x := v.(type) {
			case string:
				n += len(x)
			case []byte:
				n += len(x)
			}
		}
	}
	for _, d := range docs { // a nested value is counted here
		n += len(d)
	}
	return int64(n)
}

func (ss *session) result(id string) (*cached, error) {
	ss.mu.Lock()
	c := ss.results[id]
	ss.mu.Unlock()
	if c != nil {
		return c, nil
	}
	e := &apiErr{Code: http.StatusBadRequest, Msg: fmt.Sprintf("unknown or evicted result %q; reload the table", id)}
	if strings.HasSuffix(id, ss.databaseMark()) { // the web reads the rows again and keeps the changes made on them
		e.Extra = map[string]any{"evicted": true}
	}
	return nil, e
}

// grow puts the next rows below a cached result, so that row numbers mean the same here and in the browser.
func (ss *session) grow(id string, c *cached, add [][]any, more bool, grown db.Grown) error {
	res, next := *c.res, *c
	res.Rows, res.Truncated, next.res, next.grown = append(slices.Clip(c.res.Rows), add...), more, &res, grown // a plan may be reading c
	next.size += valueBytes(add, nil)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	switch ss.results[id] {
	case c:
		ss.results[id] = &next
		ss.evict(id)
	case nil: // evicted meanwhile: a commit says so
	default:
		return bad("another request loaded more of this result; try again")
	}
	return nil
}

// columns returns a table's columns with foreign keys merged in, cached per object.
func (ss *session) columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	ss.mu.Lock()
	cols, ok := ss.colCache[ref]
	gen := ss.gen
	ss.mu.Unlock()
	if ok {
		return cols, nil
	}
	cols, err := ss.o.Sess.Columns(ctx, ref)
	if err != nil {
		return nil, err
	}
	if ss.o.Sess.Caps().ForeignKeys {
		if fks, err := ss.o.Sess.ForeignKeys(ctx, ref); err == nil {
			for _, fk := range fks {
				fk := fk
				for i := range cols {
					for _, n := range fk.Columns {
						if cols[i].Name == n && len(fk.Columns) == 1 {
							cols[i].FK = &fk
						}
					}
				}
			}
		}
	}
	ss.mu.Lock()
	if ss.gen == gen { // a cache reset mid-fetch means these may belong to the old database
		ss.colCache[ref] = cols
	}
	ss.mu.Unlock()
	return cols, nil
}

func (ss *session) resetCaches() {
	ss.closeCursors("")
	ss.mu.Lock()
	ss.results, ss.order = map[string]*cached{}, nil
	ss.plans, ss.planIDs = map[string]*plan{}, nil
	ss.colCache = map[db.ObjRef][]db.Column{}
	ss.gen++
	ss.mu.Unlock()
}

func (ss *session) clearColCache() {
	ss.mu.Lock()
	ss.colCache = map[db.ObjRef][]db.Column{}
	ss.gen++
	ss.mu.Unlock()
}

// ---- safe mode ----------------------------------------------------------------------

type gateInfo struct {
	Confirm  bool `json:"confirm"`
	Password bool `json:"password"`
}

// gate mirrors ui.Workspace.gate: a batch is read-only only if every statement is.
func (ss *session) gate(stmts []db.Statement) gateInfo {
	return ss.gateAs(ss.o.Sess.Caps().Lexer(), stmts)
}

// gateAs is gate for statements of a connection with string rules of its own (db.Capabilities.Lexer).
func (ss *session) gateAs(lexer string, stmts []db.Statement) gateInfo {
	readOnly := true
	for _, st := range stmts {
		if !st.ReadOnly && !db.IsReadOnly(lexer, st.Text) {
			readOnly = false
		}
	}
	c, p := ss.lvl().Gate(readOnly)
	if p && ss.o.Password == "" { // nothing to verify: fall back to confirmation, like check and the TUI
		c, p = true, false
	}
	return gateInfo{Confirm: c, Password: p}
}

// check enforces the gate on the server; the browser can never skip it. A password level on a
// connection with no stored password falls back to plain confirmation, like the TUI.
func (ss *session) check(g gateInfo, confirmed bool, password string) error {
	lvl := ss.lvl()
	deny := func(msg string) error {
		return &apiErr{Code: http.StatusConflict, Msg: msg, Extra: map[string]any{"gate": g, "level": lvl.Label()}}
	}
	if g.Password && ss.o.Password != "" {
		if password == "" {
			return deny(lvl.Label() + ": enter the database password")
		}
		if subtle.ConstantTimeCompare([]byte(password), []byte(ss.o.Password)) != 1 {
			return deny("wrong password")
		}
		return nil
	}
	if (g.Confirm || g.Password) && !confirmed {
		return deny(lvl.Label() + ": confirmation required")
	}
	return nil
}

// lvl reads the safe-mode level under the lock (setSafeMode writes it from another request).
func (ss *session) lvl() safemode.Level {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.level
}
