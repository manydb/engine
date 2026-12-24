package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"manydb/internal/backup"
	"manydb/internal/commitlog"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/querybuild"
	"manydb/internal/safemode"
	"manydb/internal/store"
)

// tabber is one tab in a workspace: a table (data/structure/index/ddl) or a SQL editor.
type tabber interface {
	ID() int
	Title() string
	Dirty() bool
	Context() string // keymap context of the focused part
	Init() tea.Cmd
	Input(msg tea.Msg) tea.Cmd  // plain keys and paste while focused
	Handle(msg tea.Msg) tea.Cmd // async results addressed to this tab
	Action(name string) (bool, tea.Cmd)
	View(th Theme, w, h int) string
}

// detailer is implemented by tabs that can show the row-detail pane; DetailKey lets the pane take
// focus and edit the field under its cursor (the grid's current column).
type detailer interface {
	Detail() []string
	DetailCol() int
	DetailKey(key string) tea.Cmd
}

type Workspace struct {
	a *App
	// focusHint is the plain text of the focused frame's key hints from the last render; the status line
	// leaves out the pairs it already shows, so one key is not advertised twice on screen.
	focusHint string
	id        int
	conn      config.Connection
	o         *Opened
	side      *Opened // the process list's own session, opened on first use
	sess      db.Session
	caps      db.Capabilities
	level     safemode.Level
	sb        *sidebar
	tabs      []tabber
	cur       int
	nextTab   int

	focusSB      bool
	focusDetail  bool  // the row-detail pane has the keyboard (focus_right from the grid)
	detailField  []int // for the pointer: the field on each line of the row-detail pane, -1 for none
	detailOff    int   // the first body line of the row-detail pane that shows: it scrolls to keep the current field in view
	showSB       bool
	showDetail   bool
	showConsole  bool
	console      store.Console      // the last 1000 statements; clear_console empties it
	names        map[int]string     // tab id -> name set by rename_tab
	kept         []store.OpenTab    // the stored editors as this workspace read or saved them last
	saved        *config.Connection // its entry in the list when it was opened; nil once that is gone or leads elsewhere (followConns)
	tabsSeq      int                // counts the changes of the editors, for keepTabs
	tabsSince    time.Time          // the first of them that is not stored yet
	left         string             // the name of its connection, which was deleted
	renames      int64              // the renames of connections that conn.Name goes by (nameNow)
	reread       bool               // its tables were read before the connection got a mask or read_only (tighten)
	W, H         int
	closed       bool
	plan         *planJob           // statements being prepared off the UI loop (plan.go), nil when none
	applying     bool               // statements are being sent: edits and a second commit are refused meanwhile (see frozen)
	apply        *applyRun          // the sending while applying
	jobCancel    context.CancelFunc // the running export / import / search, nil when none
	jobSeq       int                // bumped per job: a cancelled job's late callback must not clear its successor's jobCancel
	switching    bool               // a database switch is in flight: tab input is refused, the tabs are about to close
	away         *trip              // a run is in another database and comes back (roundtrip.go)
	reconnCancel context.CancelFunc // the running reconnect attempt, nil when none
	sharedList   *pickerDlg         // the list of shared folders that was opened last: a push or pull from it reads the folder again
	jobs         []*jobEntry        // the jobs centre: running and finished jobs until dismissed (jobs.go)
	jobFile      string             // the file the next job writes, for "Open folder"
	jobOut       *backup.Output     // where the tool of the next job prints, for its message
	lastImport   map[string]string  // the import dialog's last answers: reopening after a failure keeps them
	nextJob      int
	focusConsole bool // the console pane has the keyboard (focus_down)
	zen          bool // toggle_panels: sidebar, console, row detail and status line hidden
	zenSaved     [3]bool
	vars         map[string]string // query parameter values, remembered for the session
	varRuns      map[string]varRun // by db.StmtKey: how the parameters of a statement were last filled
	// meta caches column metadata per object, so reopening a table or its structure skips that
	// round trip. Only touched on the UI loop; cleared by reload, reconnect and schema changes.
	meta map[db.ObjRef][]db.Column
	lost bool // the last keep-alive ping failed
	// gen counts session changes (database switch, reconnect, reload). Messages created under an
	// older generation are dropped: their rows, columns and errors belong to another database.
	gen   int
	stale bool         // typed DDL ran: the sidebar is read again when the run is over
	shown string       // the database the tabs and the sidebar belong to (see follow)
	held  []Overlay    // dialogs that came while another workspace was on screen (see App.late)
	panes paneState    // split panes and back/forward history (panes.go)
	con   consoleState // the console pane: cursor, find, errors only (console.go)
}

type pingMsg struct{ err error }

// ping checks the connection in the background; a failure is shown once, success clears it.
func (w *Workspace) ping() tea.Cmd {
	return w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return pingMsg{err: sess.Ping(ctx)}
	})
}

func newWorkspace(a *App, id int, c config.Connection, o *Opened) *Workspace {
	// general.default_safe_mode covers connections that set none; an unparsable value fails closed.
	lvl, err := safemode.Parse(orDefault(c.SafeMode, a.d.Cfg.General.DefaultSafeMode))
	if err != nil {
		lvl = safemode.Safe2
	}
	w := &Workspace{a: a, id: id, conn: c, o: o, sess: o.Sess, caps: o.Sess.Caps(), level: lvl, showSB: true, focusSB: true, meta: map[db.ObjRef][]db.Column{}, shown: o.Sess.CurrentDatabase()}
	_, w.renames = a.d.State.NameNow("", 0)
	w.sb = newSidebar(w)
	return w
}

func (w *Workspace) init() tea.Cmd { return tea.Batch(w.sb.load(), w.warmUp()) }

// warmUp opens a few pooled connections in the background right after connecting, so the first
// parallel loads (rows, count, columns) do not each pay a fresh connection handshake.
func (w *Workspace) warmUp() tea.Cmd {
	sess := w.sess
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); sess.Ping(ctx) }()
		}
		wg.Wait()
		return nil
	}
}

// colsMetaMsg carries column metadata (with foreign keys merged in) for ref.
type colsMetaMsg struct {
	ref  db.ObjRef
	cols []db.Column
	err  error
	seq  int // the table tab's load sequence that asked for it (0 for prefetches)
}

// fetchColumns loads columns and foreign keys concurrently and merges them.
func fetchColumns(ctx context.Context, sess db.Session, caps db.Capabilities, ref db.ObjRef) ([]db.Column, error) {
	var (
		cols []db.Column
		fks  []db.ForeignKey
		err  error
		wg   sync.WaitGroup
	)
	if caps.ForeignKeys {
		wg.Add(1)
		go func() { defer wg.Done(); fks, _ = sess.ForeignKeys(ctx, ref) }()
	}
	cols, err = sess.Columns(ctx, ref)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	return mergeFKs(cols, fks), nil
}

// mergeFKs fills Column.FK where the driver did not.
func mergeFKs(cols []db.Column, fks []db.ForeignKey) []db.Column {
	for i := range cols {
		for j := range fks {
			for _, c := range fks[j].Columns {
				if c == cols[i].Name && cols[i].FK == nil {
					cols[i].FK = &fks[j]
				}
			}
		}
	}
	return cols
}

// forget drops cached metadata: one object, or everything when ref is nil.
func (w *Workspace) forget(ref *db.ObjRef) {
	if ref == nil {
		w.forgetNames()
		w.meta = map[db.ObjRef][]db.Column{}
		w.gen++
		return
	}
	delete(w.meta, *ref)
}

// forgetNames drops what completion knows by name only: the name may be another table now.
func (w *Workspace) forgetNames() {
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil {
			q.cols, q.schemaObjs, q.loading = map[string][]string{}, map[string][]db.Object{}, map[string]bool{}
		}
	}
}

func (w *Workspace) close() {
	if !w.closed {
		w.closed = true
		w.saveTabs()
		if w.jobCancel != nil { // the job's session closes below: stop it instead of letting it write on
			w.jobCancel()
			w.jobCancel = nil
		}
		if w.reconnCancel != nil {
			w.reconnCancel()
		}
		w.plan = nil
		for i := len(w.tabs) - 1; i >= 0; i-- {
			w.closeTab(i) // cancels running statements
		}
		w.closeSide()
		w.a.shut(w.o)
	}
}

func (w *Workspace) resize(W, H int) {
	w.W, w.H = W, H
	// too narrow for the side panes: layoutOf drops them, so the keys must not stay on an invisible pane
	if sbW, detW, _, _, _ := w.layout(W, H); w.tab() != nil {
		if sbW == 0 && w.focusSB {
			w.focusSB = false
		}
		if detW == 0 {
			w.focusDetail = false
		}
	}
}

func (w *Workspace) tab() tabber {
	if w.cur >= 0 && w.cur < len(w.tabs) {
		return w.tabs[w.cur]
	}
	return nil
}

func (w *Workspace) dirty() bool {
	for _, t := range w.tabs {
		if t.Dirty() {
			return true
		}
	}
	return false
}

func (w *Workspace) context() string {
	if w.consoleFocused() && !w.con.searching { // typing in the find box must not hit the bare console keys
		return keymap.Console
	}
	if w.focusSB || w.tab() == nil {
		return keymap.Sidebar
	}
	return w.tab().Context()
}

// ---- async plumbing ---------------------------------------------------------------------

// async runs f off the UI loop and routes its message back to this workspace (and tab, if tab>=0).
// The session is captured here, on the UI loop: a reconnect swaps w.sess, and a closure that read
// it later from its own goroutine would race with that.
func (w *Workspace) async(tab int, f func(ctx context.Context, sess db.Session) tea.Msg) tea.Cmd {
	cmd, _ := w.asyncCancel(tab, f)
	return cmd
}

// asyncCancel is async plus a cancel function; loads use it so a newer load, a closed tab or a
// disconnect can stop the old one. The deadline follows general.query_timeout_secs (0 = none).
func (w *Workspace) asyncCancel(tab int, f func(ctx context.Context, sess db.Session) tea.Msg) (tea.Cmd, context.CancelFunc) {
	id, sess, gen := w.id, w.sess, w.gen
	ctx, cancel := context.WithCancel(context.Background())
	if secs := w.a.d.Cfg.General.QueryTimeoutSecs; secs > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(secs)*time.Second)
	}
	return func() tea.Msg {
		defer w.a.working()()
		defer cancel()
		return wsMsg{ws: id, tab: tab, gen: gen, msg: f(ctx, sess)}
	}, cancel
}

func (w *Workspace) handle(m wsMsg) tea.Cmd {
	cmd := w.route(m)
	qd, ok := m.msg.(queryDoneMsg)
	if !ok {
		return cmd
	}
	w.stale = w.stale || qd.err == nil && db.ChangesObjects(w.caps.Dialect, qd.stmt.Text)
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil && q.ID() == m.tab && q.running { // once, when the run is over
			return cmd
		}
	}
	if !w.stale {
		return cmd
	}
	w.stale, w.meta = false, map[db.ObjRef][]db.Column{}
	return tea.Batch(cmd, w.sb.load())
}

func (w *Workspace) route(m wsMsg) tea.Cmd {
	if pm, ok := m.msg.(plannedMsg); ok { // whatever the generation: it checks by itself, and says when nothing was sent
		return w.planned(pm)
	}
	switch m.msg.(type) {
	case applyDoneMsg, dbSwitchedMsg, schemaSetMsg: // the session has moved, whatever was read again meanwhile
		m.gen = w.gen
	}
	if m.gen != w.gen {
		if qd, ok := m.msg.(queryDoneMsg); ok { // the run it belonged to is gone: free the tab instead of leaving it "running"
			qd.drop()
			for _, t := range w.tabs {
				if q := queryOf(t); q != nil && q.ID() == m.tab && q.batch == qd.batch {
					return tea.Batch(q.Cancel(), w.follow())
				}
			}
			return w.follow() // its tab was closed
		}
		if pd, ok := m.msg.(pageDoneMsg); ok {
			pd.drop()
			for _, t := range w.tabs {
				if q := queryOf(t); q != nil && q.ID() == m.tab && q.batch == pd.batch {
					return q.Cancel()
				}
			}
		}
		for _, t := range w.tabs {
			if tt, ok := t.(*tableTab); ok && tt.ID() == m.tab {
				return tt.refetch(m.msg)
			}
		}
		return nil // from before a database switch / reconnect: not this session's data
	}
	if cm, ok := m.msg.(colsMetaMsg); ok && cm.err == nil && cm.cols != nil && m.tab < 0 { // a table tab caches its own, after its seq check
		w.meta[cm.ref] = cm.cols
	}
	if m.tab < 0 {
		return w.sb.handle(m.msg)
	}
	var moved tea.Cmd
	if qd, ok := m.msg.(queryDoneMsg); ok {
		moved = w.followRun(m.tab, qd) // before the next statement starts: it must not be taken for one of the old database
	}
	for _, t := range w.tabs {
		if t.ID() == m.tab {
			return tea.Batch(moved, t.Handle(m.msg), w.endTrip())
		}
	}
	if d, ok := m.msg.(interface{ drop() }); ok {
		d.drop()
	}
	return tea.Batch(moved, w.endTrip()) // tab closed meanwhile
}

func (w *Workspace) log(sql string, dur time.Duration, err error) {
	unknown := db.OutcomeUnknown(err)
	w.console.AddLine(store.ConsoleLine{SQL: sql, Failed: err != nil && !unknown, Unknown: unknown, Dur: dur})
}

// record writes an executed statement to the console and, when it changed something or came from
// the user, to the per-connection history.
func (w *Workspace) record(sql, source string, dur time.Duration, err error) {
	w.recordOn("", sql, source, dur, err)
}

// recordOn is record for a statement that ran on another database than the workspace is on (on, else "").
func (w *Workspace) recordOn(on, sql, source string, dur time.Duration, err error) {
	w.log(sql, dur, err)
	unknown := db.OutcomeUnknown(err)
	if (err == nil || unknown) && strings.TrimSpace(sql) != "" {
		w.addHistory(store.HistoryEntry{Database: cmp.Or(on, w.sess.CurrentDatabase()), SQL: sql, Duration: dur, Source: source, Unknown: unknown})
	}
}

func (w *Workspace) addHistory(e store.HistoryEntry) {
	w.a.d.Hist.Append(w.conn.Name, e)
	w.sb.histOld = true
	for _, o := range w.a.wss { // the same connection open once more
		o.sb.histOld = o.sb.histOld || o.conn.Name == w.conn.Name
	}
	if m := w.a.d.Hist.Trouble(); m != "" {
		m = "it ran, but was " + m
		w.console.AddLine(store.ConsoleLine{SQL: "-- " + m, Failed: true})
		w.a.toast, w.a.toastErr, w.a.trouble = marks(m), true, m
		w.a.toastSeq++ // it stays until the next toast, which repeats it
	}
}

// ---- safe mode --------------------------------------------------------------------------

// gate asks for confirmation / password according to the safe-mode level, then runs run.
func (w *Workspace) gate(stmts []db.Statement, run func() tea.Cmd) tea.Cmd {
	return w.gateAt(w.where(w.sess.CurrentSchema()), w.caps.Lexer(), stmts, run)
}

// gateAt is gate for statements that go to place (see where), read by the string rules of the connection they run on
// (db.Capabilities.Lexer).
func (w *Workspace) gateAt(place, lexer string, stmts []db.Statement, run func() tea.Cmd) tea.Cmd {
	if w.conn.ReadOnly && db.WritesRefused(lexer, stmts) { // every engine, not only the ones whose driver guards itself
		return w.a.fail(errors.New(db.ReadOnlyRefusal))
	}
	readOnly := true
	lines := []string{"On " + place}
	for _, s := range stmts {
		if !s.ReadOnly && !db.IsReadOnly(lexer, s.Text) {
			readOnly = false
		}
		lines = append(lines, s.Shown())
	}
	confirm, password := w.level.Gate(readOnly)
	switch {
	case password && w.o.Password == "":
		// nothing to compare against: a blank field must not pass as "the database password"
		w.a.push(&confirmDlg{title: w.level.Label() + ": this connection has no stored password. Send?", lines: lines, yes: "Send", danger: true, onYes: run})
		return nil
	case password:
		pw := w.o.Password
		f := newForm(w.level.Label()+": enter the database password", []formField{
			{Key: "pw", Label: "Password", Kind: fSecret},
			{Key: "sql", Label: "", Kind: fLabel, Value: visible(lines[0] + ": " + truncLines(lines[1:], 3))},
		}, func(map[string]string) tea.Cmd { return run() })
		f.validate = func(v map[string]string) error {
			if v["pw"] != pw {
				return fmt.Errorf("wrong password")
			}
			return nil
		}
		f.submit = "Enter: send"
		w.a.push(f)
		return nil
	case confirm:
		w.a.push(&confirmDlg{title: w.level.Label() + ": send to the server?", lines: lines, yes: "Send", onYes: run})
		return nil
	}
	return run()
}

func truncLines(l []string, n int) string {
	if len(l) <= n {
		return strings.Join(l, " | ")
	}
	return strings.Join(l[:n], " | ") + fmt.Sprintf(" … +%d more", len(l)-n)
}

// execute runs stmts through Apply, logging each; used by commit and admin operations.
func (w *Workspace) execute(stmts []db.Statement, then func(err error) tea.Cmd) tea.Cmd {
	return w.executeWith(nil, stmts, then)
}

// executeWith is execute for row changes: with general.log_original_values on, the rows are read before the commit
// and stored on its first history entry.
func (w *Workspace) executeWith(changes []db.Change, stmts []db.Statement, then func(err error) tea.Cmd) tea.Cmd {
	return w.executeOn(nil, w.sess, w.origin(w.sess).moved, changes, stmts, then)
}

// executeOn is executeWith on an explicit session: a pinned query tab commits on its pin. tab is the one whose edits are
// sent (nil: none). stale says why stmts must not be sent (any more); it is asked now, and again when the safe-mode
// question is answered.
func (w *Workspace) executeOn(tab tabber, sess db.Session, stale func() string, changes []db.Change, stmts []db.Statement, then func(err error) tea.Cmd) tea.Cmd {
	return w.executeLosing(nil, tab, sess, stale, changes, stmts, then)
}

// executeLosing is executeOn for statements after which then loads the rows of tabs again: their unsent edits are asked about
// before anything else, and go when the statements have succeeded.
func (w *Workspace) executeLosing(tabs []*tableTab, tab tabber, sess db.Session, stale func() string, changes []db.Change, stmts []db.Statement, then func(err error) tea.Cmd) tea.Cmd {
	if w.applying {
		return w.a.say("%s", w.sending())
	}
	if why := stale(); why != "" {
		return w.a.fail(errors.New("nothing was sent: " + why))
	}
	if len(tabs) > 0 && !(w.conn.ReadOnly && db.WritesRefused(sess.Caps().Lexer(), stmts)) {
		return w.askLosing(tabs, func(drop func()) tea.Cmd {
			return w.executeOn(tab, sess, stale, changes, stmts, func(err error) tea.Cmd {
				if err == nil {
					drop()
				}
				return then(err)
			})
		})
	}
	return w.gateAt(w.whereOn(sess, sess.CurrentSchema()), sess.Caps().Lexer(), stmts, func() tea.Cmd {
		if why := stale(); why != "" { // a USE ran while a dialog was up
			return w.a.fail(errors.New("nothing was sent: " + why))
		}
		ctx, cancel := context.WithCancel(context.Background())
		run := &applyRun{tab: tab, cancel: cancel, began: time.Now()}
		w.applying, w.apply = true, run
		// a MySQL pin runs the batch without a BEGIN of its own (it would commit the user's transaction), so it is not atomic
		id, atomic := w.id, w.caps.Transactions && !(sess != w.sess && w.caps.Dialect == "mysql")
		if !w.a.d.Cfg.General.LogOriginalValues {
			changes = nil
		}
		run.atomic = atomic && db.Atomic(sess, stmts)
		return tea.Batch(w.sendSlow(run), func() tea.Msg { // no deadline: only the user may cut a commit off (cancelSend)
			defer w.a.working()()
			defer cancel()
			// a pinned tab counts as inside a transaction unless its driver can say that none is open
			rows := commitlog.Before(ctx, sess, changes, db.InTx(sess, sess != w.sess))
			start := time.Now()
			err := sess.Apply(ctx, stmts)
			dur := time.Since(start)
			hist := commitlog.History(context.Background(), sess, stmts, dur, rows, err)
			return wsMsg{ws: id, tab: -2, msg: applyDoneMsg{stmts: stmts, err: err, dur: dur, then: then, atomic: !db.MayBePartial(sess, stmts, err), history: hist}}
		})
	})
}

// applyRun is one sending of statements (executeOn).
type applyRun struct {
	tab     tabber // the tab whose edits are sent, nil when they come from none
	cancel  context.CancelFunc
	atomic  bool // a cancel leaves nothing behind
	stopped bool // the user cancelled it
	began   time.Time
}

// frozen reports whether t takes no edits because statements are being sent: the reload after them would wipe what is typed.
// A SQL tab goes on, unless its own result edits are the ones that are sent: the commit may wait for its transaction.
func (w *Workspace) frozen(t tabber) bool {
	if !w.applying {
		return false
	}
	return queryOf(t) == nil || w.sends(t)
}

// sends reports whether the edits of t are the ones that are being sent. What becomes of them is for the server to say, so
// nothing may close t or drop them meanwhile.
func (w *Workspace) sends(t tabber) bool {
	return w.applying && w.apply != nil && w.apply.tab != nil && w.apply.tab.ID() == t.ID()
}

// sending is why something has to wait while statements are being sent, and what ends the wait.
func (w *Workspace) sending() string {
	return "a change is still being sent; wait for it to finish or cancel it (" + w.cancelKey() + ")"
}

// slowSend is how long a commit may take before the status line says what it may be waiting for.
const slowSend = 2 * time.Second

func (w *Workspace) sendSlow(run *applyRun) tea.Cmd {
	if w.a.d.NoTimers {
		return nil
	}
	return tea.Tick(slowSend, func(time.Time) tea.Msg {
		return liveMsg{func() tea.Cmd {
			if w.apply != run || run.stopped {
				return nil
			}
			again := w.sendSlow(run) // it stays for as long as the wait does
			if t := w.a.toast; t != "" && !strings.HasPrefix(t, stillSending) {
				return again
			}
			return tea.Batch(w.a.say("%s", w.waitsFor()), again)
		}}
	})
}

const stillSending = "still sending"

// waitsFor explains a commit that takes long: a lock of a transaction that is open in another tab is the usual reason.
func (w *Workspace) waitsFor() string {
	if names := w.openTx(); len(names) > 0 {
		return fmt.Sprintf(stillSending+": it may be waiting for a lock. %s has an open transaction: COMMIT or ROLLBACK there, or cancel the change (%s)", strings.Join(names, ", "), w.cancelKey())
	}
	return stillSending + ": it may be waiting for a lock of another session (" + w.cancelKey() + " cancels it)"
}

// cancelSend stops the statements that are being sent. A batch that is not atomic is cut off half way, so that is asked.
func (w *Workspace) cancelSend() tea.Cmd {
	run := w.apply
	stop := func() tea.Cmd {
		if w.apply != run {
			return w.a.say("the change had already been sent")
		}
		run.stopped = true
		run.cancel()
		return w.a.say("cancelling the change…")
	}
	if run.atomic {
		return stop()
	}
	w.a.push(&confirmDlg{title: "Stop sending the change?", lines: []string{"What the server has already done of it stays."}, yes: "Stop", danger: true, onYes: stop})
	return nil
}

// savedTitle is the title of the error of a commit that saved a part of its changes: only the others are still pending, when
// they are edits of a tab.
func savedTitle(saved []bool, edits bool) string {
	n := 0
	for _, s := range saved {
		if s {
			n++
		}
	}
	rest := "still pending"
	if !edits {
		rest = "not saved"
	}
	return fmt.Sprintf("%d of %d changes saved, %d %s", n, len(saved), len(saved)-n, rest)
}

type applyDoneMsg struct {
	stmts   []db.Statement
	err     error
	dur     time.Duration
	then    func(err error) tea.Cmd
	atomic  bool // when it failed, nothing of the batch is saved
	history []store.HistoryEntry
}

// ---- tabs -------------------------------------------------------------------------------

func (w *Workspace) addTab(t tabber) tea.Cmd {
	w.tabs = append(w.tabs, t)
	w.cur = len(w.tabs) - 1
	w.focusSB = false
	w.panes.place(t)
	return t.Init()
}

func (w *Workspace) newID() int { w.nextTab++; return w.nextTab }

func (w *Workspace) closeTab(i int) {
	if i < 0 || i >= len(w.tabs) {
		return
	}
	w.dropPlan(w.tabs[i])
	if c, ok := w.tabs[i].(interface{ Close() }); ok {
		c.Close()
	}
	w.tabs = append(w.tabs[:i], w.tabs[i+1:]...)
	w.cur = clamp(w.cur, 0, len(w.tabs)-1)
	if len(w.tabs) == 0 {
		w.focusSB = true
	}
	w.fixSplit()
}

func (w *Workspace) selectTab(i int) {
	if len(w.tabs) > 0 {
		i = (i%len(w.tabs) + len(w.tabs)) % len(w.tabs)
		if w.panes.split && w.pane(w.tabs[i]) != w.panes.pane { // a tab of the other group: that group takes the focus
			w.panes.otherID, w.panes.pane = w.tabs[w.cur].ID(), 1-w.panes.pane
		}
		w.cur = i
		w.focusSB = false
	}
}

// openObject opens a table/view in a tab following TablePlus's reuse rule: a clean table tab
// is replaced unless newTab is set.
func (w *Workspace) openObject(ref db.ObjRef, newTab bool) tea.Cmd {
	switch ref.Kind {
	case db.KindTable, db.KindView, db.KindMatView:
	case db.KindFunction, db.KindProcedure:
		return w.editDefinition(ref)
	default:
		return w.showDDL(ref)
	}
	key := ref.Schema + "." + ref.Name
	w.a.d.State.Touch(w.conn.Name, key)
	w.panes.visit(ref)
	for _, t := range w.tabs { // already open in this pane: just switch
		if tt, ok := t.(*tableTab); ok && tt.ref == ref && !newTab && w.pane(t) == w.panes.pane {
			w.selectTab(indexOf(w.tabs, t))
			return nil
		}
	}
	nt := newTableTab(w, w.newID(), ref)
	if c, ok := w.tab().(*tableTab); ok && !newTab && !c.Dirty() {
		w.tabs[w.cur] = nt
		w.panes.place(nt)
		w.focusSB = false
		return nt.Init()
	}
	return w.addTab(nt)
}

// indexOf is the place of t in ts, -1 when it is not there (any more).
func indexOf(ts []tabber, t tabber) int {
	for i := range ts {
		if ts[i] == t {
			return i
		}
	}
	return -1
}

func (w *Workspace) showDDL(ref db.ObjRef) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	return w.async(-2, func(ctx context.Context, sess db.Session) tea.Msg {
		d, err := sess.DDL(ctx, ref)
		return ddlShownMsg{ref: ref, ddl: d, err: err}
	})
}

type ddlShownMsg struct {
	ref db.ObjRef
	ddl string
	err error
}

func (w *Workspace) newQueryTab(text string) tea.Cmd {
	t := newQueryTab(w, w.newID())
	if text != "" {
		t.ed.SetText(text)
		t.ed.SetFolded(w.a.d.State.Folds(t.foldKey()))
	}
	return w.addTab(t)
}

// openSaved opens a saved query in a new tab that auto-saves back to its file.
func (w *Workspace) openSaved(q store.Query) tea.Cmd {
	st := w.a.d.Queries
	return w.a.offLoop("queries", func() (err error) {
		q, err = st.Read(q.Path) // the list may be older than the file, and this text is what auto-save goes on from
		return err
	}, func(err error) tea.Cmd {
		if err != nil {
			return w.a.fail(err)
		}
		if w.closed {
			return nil
		}
		cmd := w.newQueryTab(q.SQL)
		if t, ok := w.tab().(*queryTab); ok && !q.Shared { // a shared query is read-only: no auto-save back to it
			t.edits(q.Path, q.SQL, q.SQL)
			t.ed.SetFolded(w.a.d.State.Folds(t.foldKey()))
		}
		return cmd
	})
}

// ---- messages without a tab -------------------------------------------------------------

func (w *Workspace) handleGlobal(msg tea.Msg) (tea.Cmd, bool) {
	if cmd, ok := w.handleOverviewMsg(msg); ok {
		return cmd, true
	}
	if cmd, ok := w.handleDefinitions(msg); ok {
		return cmd, true
	}
	switch m := msg.(type) {
	case applyDoneMsg:
		stopped, edits := w.apply != nil && w.apply.stopped, w.apply != nil && w.apply.tab != nil
		var from tabber
		var began time.Time
		if edits {
			from, began = w.apply.tab, w.apply.began
		}
		w.applying, w.apply = false, nil
		if strings.HasPrefix(w.a.toast, stillSending) || strings.HasPrefix(w.a.toast, "a change is still being sent") {
			w.a.toast = "" // it no longer is
		}
		done := db.Done(m.err)
		for i, s := range m.stmts {
			err := m.err
			if done[i] { // saved, though the commit failed
				err = nil
			}
			w.log(s.Shown(), m.dur/time.Duration(len(m.stmts)), err)
		}
		for _, e := range m.history {
			w.addHistory(e)
		}
		var note tea.Cmd
		if m.err != nil && stopped && m.atomic && !db.OutcomeUnknown(m.err) {
			note = w.a.say("cancelled: nothing was saved")
		} else if m.err != nil {
			title := "Statement failed (nothing was committed)"
			if db.OutcomeUnknown(m.err) {
				title = "Commit not confirmed (reload and check before you send it again)"
			} else if saved := db.SavedChanges(m.stmts, m.err); saved != nil {
				title = savedTitle(saved, edits)
			} else if !m.atomic {
				title = "Statement failed (earlier statements in the batch may have been applied)"
			} else if db.Stale(m.err) != nil {
				title = "Nothing was committed: the row is not as it was loaded"
			}
			if !w.offerReload(from, title, m.err, began) {
				w.a.errorDialog(title, m.err)
			}
		}
		if m.then != nil {
			return tea.Batch(note, m.then(m.err)), true
		}
		return note, true
	case pingMsg:
		switch {
		case m.err != nil && !w.lost:
			w.lost = true
			return w.a.fail(fmt.Errorf("lost connection to %s (%v): press %s to reconnect", w.conn.Name, m.err, orDefault(w.a.d.Keys.ShownAnywhere("reconnect"), "the reconnect key"))), true
		case m.err == nil && w.lost:
			w.lost = false
			return w.a.did("%s is reachable again", w.conn.Name), true
		}
		return nil, true
	case scriptMsg:
		if m.err != nil {
			return w.a.fail(m.err), true
		}
		return tea.Batch(setClip(m.text), w.a.did("script copied to the clipboard")), true
	case ddlShownMsg:
		if m.err != nil {
			return w.a.fail(m.err), true
		}
		w.a.push(&textViewDlg{title: m.ref.Name, lines: strings.Split(m.ddl, "\n"), actions: []viewAction{{Key: "c", Label: "c: copy", Do: func() tea.Cmd { return setClip(m.ddl) }}}})
		return nil, true
	}
	return nil, false
}

// ---- input & actions --------------------------------------------------------------------

func (w *Workspace) input(msg tea.Msg) tea.Cmd {
	if w.consoleFocused() {
		return w.consoleInput(msg)
	}
	if w.focusSB || w.tab() == nil {
		return w.sb.input(msg)
	}
	if w.switching {
		return nil
	}
	if w.frozen(w.tab()) {
		if _, key := msg.(tea.KeyPressMsg); key {
			return w.a.say("%s", w.sending())
		}
		return nil
	}
	_, isClip := msg.(tea.ClipboardMsg) // the paste keys work from the row detail pane too
	if d, ok := w.tab().(detailer); ok && w.detailOn() && !isClip {
		if k, ok := msg.(tea.KeyPressMsg); ok {
			if k.Keystroke() == "esc" {
				w.focusDetail = false
				return nil
			}
			return d.DetailKey(keymap.FromMsg(k))
		}
		return nil
	}
	return w.tab().Input(msg)
}

// mutating actions are refused while statements are in flight, so edits typed in that window
// cannot be wiped by the reload that follows the commit. A SQL tab that is not frozen goes on; see moving.
var mutating = map[string]bool{"commit": true, "discard": true, "undo": true, "redo": true, "add_row": true, "duplicate_rows": true,
	"delete_rows": true, "set_value": true, "paste_rows": true, "paste_cells": true, "reload_tab": true, "reload": true, "delete_item": true, "truncate": true,
	"run_current": true, "run_all": true, "open_database": true, "reconnect": true, "disconnect": true}

// moving actions replace the connection or the database under the statements in flight, whichever tab they are asked in.
var moving = map[string]bool{"open_database": true, "reconnect": true, "disconnect": true}

// busy reports whether any tab has a running query or load.
func (w *Workspace) busy() bool {
	for _, t := range w.tabs {
		if b, ok := t.(interface{ Busy() bool }); ok && b.Busy() {
			return true
		}
	}
	return w.jobCancel != nil || w.reconnCancel != nil || w.plan != nil
}

// onRows are the actions that read or change the rows of a grid.
var onRows = map[string]bool{"add_row": true, "duplicate_rows": true, "delete_rows": true, "set_value": true, "paste_rows": true, "paste_cells": true,
	"copy_rows": true, "copy_cells": true, "copy_rows_as": true, "copy_cells_as": true, "copy_column": true, "column_menu": true, "quick_look": true, "find": true,
	"undo": true, "redo": true, "commit": true, "discard": true}

// rowsAway refuses an action on rows that something else is shown in place of (a chart, the messages, a DDL): it says
// how to get back to them, "" = go on. The rows themselves would change where nobody sees which one. preview shows the SQL, so it stays.
func (w *Workspace) rowsAway(name string) string {
	if !onRows[name] {
		return ""
	}
	why, pending, focused := "", 0, true
	if q := queryOf(w.tab()); q != nil {
		why, pending, focused = q.rowsAway(), q.Pending(), q.Context() == keymap.Results
	} else if t, ok := w.tab().(*tableTab); ok {
		why, pending = t.rowsAway(), t.Pending()
	}
	switch name {
	case "commit", "discard": // these work from every pane
		if pending == 0 {
			return ""
		}
	case "undo", "redo":
		if !focused { // of the editor
			return ""
		}
	default:
		if !focused || w.focusSB {
			return ""
		}
	}
	return why
}

func (w *Workspace) action(name string) tea.Cmd {
	if w.applying && mutating[name] && (moving[name] || w.focusSB || w.tab() == nil || w.frozen(w.tab())) {
		return w.a.say("%s", w.sending())
	}
	if w.switching && mutating[name] {
		return w.a.say("the database is being switched; wait for it to finish")
	}
	if name == "cancel_queries" {
		name = "cancel_query"
	}
	if name == "process_list" && (w.busy() || w.apply != nil && !w.apply.stopped) {
		name = "cancel_query" // the same key: cancel while something runs, process list otherwise
	}
	if name == "cancel_query" { // works from any pane: the running tab is found, not the focused one
		var cmds []tea.Cmd
		if w.apply != nil && !w.apply.stopped {
			stop := w.cancelSend()
			if !w.busy() { // its end says what became of it: no process list on top
				return stop
			}
			cmds = append(cmds, stop)
		}
		if w.jobCancel != nil {
			w.jobCancel()
			w.jobCancel = nil // a new job may start now; the old one's late callback leaves this alone (jobSeq)
			cmds = append(cmds, w.a.say("cancelled"))
		}
		if w.reconnCancel != nil {
			w.reconnCancel()
			cmds = append(cmds, w.a.say("reconnect cancelled"))
		}
		if w.plan != nil {
			if w.dropPlan(nil) {
				cmds = append(cmds, w.a.say("cancelled: nothing was sent"))
			} else {
				cmds = append(cmds, w.a.say("preview cancelled"))
			}
		}
		for _, t := range w.tabs {
			if c, ok := t.(interface{ CancelWork() tea.Cmd }); ok {
				cmds = append(cmds, c.CancelWork())
			}
		}
		if len(cmds) == 0 {
			if w.applying {
				return w.a.say("cancelling the change…")
			}
			return w.a.say("nothing is running")
		}
		if d := w.caps.Dialect; (d == "postgres" || d == "mysql") && w.caps.ProcessList { // see what else is still running on the server
			cmds = append(cmds, w.processesLeft())
		}
		return tea.Batch(cmds...)
	}
	switch name { // the console pane is below the tabs: focus_down reaches it, the other focus moves leave it
	case "focus_down":
		if q := queryOf(w.tab()); w.showConsole && !w.focusConsole && !(q != nil && len(q.res) > 0 && !q.hideResults && !q.focusResults && !w.focusSB) {
			w.focusConsole, w.focusSB, w.focusDetail = true, false, false
			return nil
		}
	case "focus_up", "focus_left", "focus_right":
		if w.focusConsole {
			w.focusConsole = false
			if name == "focus_up" {
				return nil
			}
		}
	}
	if strings.HasPrefix(name, "console_") { // P2-72: the console keys resolve through the keymap (bare, or after the prefix)
		return w.consoleKeyAction(name)
	}
	if why := w.rowsAway(name); why != "" {
		return w.a.say("%s", why)
	}
	// tab-level first: it knows its own focus (grid vs editor vs structure)
	if t := w.tab(); t != nil && !w.focusSB {
		if ok, cmd := t.Action(name); ok {
			return cmd
		}
	}
	if w.focusSB {
		if ok, cmd := w.sb.action(name); ok {
			return cmd
		}
	}
	switch name {
	case "new_query_tab":
		return w.newQueryTab("")
	case "query_builder":
		return w.openBuilder(nil)
	case "new_tab":
		if w.a.d.Cfg.General.NewTabOpens == "empty" { // as on the web: the sidebar's search opens
			w.showSB, w.focusSB, w.sb.searching = true, true, true
			return nil
		}
		return w.newQueryTab("")
	case "close_tab":
		if w.tab() == nil {
			return w.a.say("no tabs open")
		}
		if w.sends(w.tab()) {
			return w.a.say("%s", w.sending())
		}
		if t := w.tab(); t.Dirty() {
			w.askClose(t, func() tea.Cmd { w.closeTab(indexOf(w.tabs, t)); return nil })
			return nil
		}
		w.closeTab(w.cur)
	case "next_tab":
		w.stepTab(1)
	case "prev_tab":
		w.stepTab(-1)
	case "toggle_sidebar":
		w.showSB = !w.showSB
		if !w.showSB {
			w.focusSB = false
		}
	case "toggle_row_detail":
		return w.toggleDetail()
	case "toggle_console":
		w.showConsole = !w.showConsole
		w.focusConsole = w.focusConsole && w.showConsole
	case "toggle_panels":
		return w.togglePanels()
	case "move_tab_left":
		return w.moveTab(-1)
	case "move_tab_right":
		return w.moveTab(1)
	case "jobs":
		return w.jobsAction()
	case "focus_left":
		if w.detailOn() {
			w.focusDetail = false
		} else if w.panes.split && w.panes.pane == 1 && !w.focusSB { // the left of two panes comes before the sidebar
			return w.cyclePane()
		} else if w.showSB {
			w.focusSB = true
			if sbW, detW, _, _, _ := w.layout(w.a.w, w.a.bodyH()); sbW == 0 && detW > 0 { // the details took the sidebar's room
				w.showDetail = false
			}
		}
	case "focus_right":
		if w.tab() == nil {
			break
		}
		if w.panes.split && !w.focusDetail && w.focusSB == (w.panes.pane == 1) { // from the sidebar to the left of two panes, from there to the right one
			return w.cyclePane()
		}
		if !w.focusSB && w.showDetail && w.canDetail() {
			w.focusDetail = true
		}
		w.focusSB = false
	case "commit":
		return w.commit()
	case "preview":
		return w.preview()
	case "discard":
		return w.discard()
	case "undo", "redo", "reload_tab":
		if t, ok := w.tab().(interface{ Do(string) tea.Cmd }); ok {
			return t.Do(name)
		}
		return w.nothing(name)
	case "triggers":
		if t, ok := w.tab().(*tableTab); ok {
			return w.triggerMenu(t.ref)
		}
		return w.a.say("open a table first: triggers belong to a table")
	case "item_overview":
		return w.itemOverview()
	case "close_other_tabs", "close_tabs_right", "close_all_tabs", "rename_tab", "clear_console":
		return w.tabAction(name)
	case "reload":
		if err := w.elsewhere(); err != nil {
			return w.a.fail(err)
		}
		w.forget(nil)
		return tea.Batch(w.sb.load(), w.reloadTab())
	case "reconnect":
		return w.reconnect()
	case "disconnect":
		return w.disconnect()
	case "safe_mode":
		return w.pickSafeMode()
	case "open_anything":
		return w.openAnything()
	case "open_database":
		return w.pickDatabase()
	case "search_in_database":
		return w.searchInDatabase()
	case "process_list":
		return w.processList(false)
	case "export":
		return w.exportAction()
	case "import":
		return w.importAction()
	case "users", "diagram", "metrics", "backup", "restore", "split_right", "next_pane", "prev_pane", "assistant", "plugins", "go_back", "go_forward", "mcp_log", "schedules", "audit_log", "notebook", "publish_notebook", "shared_folders",
		"close_pane", "assistant_new", "assistant_clear", "assistant_history":
		return w.toolsAction(name)
	default:
		if n, ok := strings.CutPrefix(name, "plugin:"); ok { // a plugin's own shortcut
			return w.pluginsAction(n)
		}
		if strings.HasPrefix(name, "tab_") {
			var n int
			fmt.Sscanf(name, "tab_%d", &n)
			if idx := w.groupIdx(w.panes.pane); n >= 1 && n <= len(idx) {
				w.selectTab(idx[n-1])
			}
			return nil
		}
		if cmd, ok := w.paletteAction(name); ok {
			return cmd
		}
		if t := w.tab(); t != nil && w.focusSB { // as on the web, the open tab answers whichever pane has the keys
			ctx := w.bindingOf(name).Context
			if ok, cmd := t.Action(name); ok {
				if view := strings.HasPrefix(name, "show_") && (w.caps.Document || name != "show_json" && name != "show_tree"); view || ctx != keymap.Global {
					w.focusSB = false // the keys go to what was asked for
				}
				return cmd
			}
		}
		return w.nothing(name)
	}
	return nil
}

// bindingOf is the binding whose words name an action: of the focused pane, then of the open tab, then of any.
func (w *Workspace) bindingOf(action string) keymap.Binding {
	ctxs := []string{w.context(), keymap.Global}
	if t := w.tab(); t != nil {
		ctxs = append(ctxs, t.Context())
	}
	all := w.a.d.Keys.All()
	for _, ctx := range ctxs {
		for _, b := range all {
			if b.Action == action && b.Context == ctx {
				return b
			}
		}
	}
	for _, b := range all {
		if b.Action == action {
			return b
		}
	}
	return keymap.Binding{Action: action, Desc: strings.ReplaceAll(action, "_", " ")}
}

// nothing says that an action does nothing here, in the words of the help (and of the web).
func (w *Workspace) nothing(action string) tea.Cmd {
	return w.a.say("%s: nothing to do here", w.bindingOf(action).Desc)
}

var paneNames = map[string]string{keymap.Sidebar: "the sidebar", keymap.Grid: "the data grid", keymap.Structure: "the structure view",
	keymap.Editor: "the SQL editor", keymap.Results: "the results", keymap.FilterBar: "the filter bar"}

// elsewhereKey is the text for a key after the prefix that only works in another pane: where, and the key that goes
// there from here. "" when no pane has the key.
func (w *Workspace) elsewhereKey(key string) string {
	here, t := w.context(), w.tab()
	type place struct{ ctx, by string }
	var places []place
	if t != nil {
		inTab := here != keymap.Sidebar && here != keymap.Console
		step := func(by string) string { // a move between the panes of the tab
			if !inTab {
				return "" // two steps away
			}
			return by
		}
		if !inTab {
			by := "focus_right"
			if w.panes.split && w.panes.pane == 1 {
				by = "" // to the left pane first
			}
			places = append(places, place{t.Context(), by})
		}
		if q := queryOf(t); q != nil {
			places = append(places, place{keymap.Editor, step("focus_up")})
			by := "" // nothing to go to before a run
			if len(q.res) > 0 && !q.hideResults {
				by = step("focus_down")
			}
			places = append(places, place{keymap.Results, by})
		} else if tt, ok := t.(*tableTab); ok && tt.view != viewData {
			places = append(places, place{keymap.Grid, "show_data"})
		} else if ok {
			places = append(places, place{keymap.Structure, "show_structure"})
		}
	}
	toSB := "focus_left"
	if w.panes.split && w.panes.pane == 1 {
		toSB = ""
	}
	places = append(places, place{keymap.Sidebar, toSB})
	for _, ctx := range []string{keymap.Grid, keymap.Editor, keymap.Results, keymap.Structure, keymap.FilterBar} { // not open now
		places = append(places, place{ctx, ""})
	}
	for _, p := range places {
		for _, b := range w.a.d.Keys.All() {
			if b.Context != p.ctx || b.Key != key || b.NoPrefix || b.Context == here {
				continue
			}
			msg := b.Desc + " works in " + paneNames[p.ctx]
			if k := w.goKey(p.by); k != "" {
				msg += " (" + k + " goes there)"
			}
			return msg
		}
	}
	return ""
}

// goKey is the key of a global action as it is typed: without the prefix when it has such a binding.
func (w *Workspace) goKey(action string) string {
	for _, b := range w.a.d.Keys.All() {
		if b.NoPrefix && b.Context == keymap.Global && b.Action == action {
			return keymap.Display(b.Key)
		}
	}
	return boundKey(w.a.d.Keys, keymap.Global, action)
}

func (w *Workspace) reloadTab() tea.Cmd {
	if t, ok := w.tab().(interface{ Do(string) tea.Cmd }); ok {
		return t.Do("reload_tab")
	}
	return nil
}

func (w *Workspace) commit() tea.Cmd {
	if t, ok := w.tab().(interface{ Commit() tea.Cmd }); ok {
		return t.Commit()
	}
	return w.a.say("nothing to commit here")
}

func (w *Workspace) preview() tea.Cmd {
	if t, ok := w.tab().(committer); ok {
		return w.planEdits(t, false, "no pending changes")
	}
	return w.a.say("nothing to preview here")
}

func (w *Workspace) discard() tea.Cmd {
	t, ok := w.tab().(interface {
		Discard()
		Pending() int
	})
	if !ok {
		return w.nothing("discard")
	}
	do := func() tea.Cmd {
		if tt, ok := t.(*tableTab); ok && tt.moved != nil && tt.view != viewData {
			return tt.discardMoved(*tt.moved)
		}
		t.Discard()
		if w.dropPlan(w.tab()) {
			return w.a.did("changes discarded; the commit was not sent")
		}
		return w.a.did("changes discarded")
	}
	// Undo cannot bring discarded edits back, and C-d Backspace is next to C-d Delete (delete rows).
	if n := t.Pending(); n > 1 {
		return w.askDiscard(n, do)
	}
	return do()
}

func (w *Workspace) askDiscard(n int, do func() tea.Cmd) tea.Cmd {
	w.a.push(&confirmDlg{title: fmt.Sprintf("Discard the changes in %d rows?", n), lines: []string{"They cannot be brought back with undo."}, yes: "Discard", danger: true, onYes: do})
	return nil
}

func (w *Workspace) reconnect() tea.Cmd {
	idx := w.a.active
	w.a.push(&confirmDlg{title: "Reconnect " + w.conn.Name + "?", lines: []string{"The connection is reopened; tabs stay, unsent edits are kept."}, yes: "Reconnect", onYes: func() tea.Cmd {
		if w.reconnCancel != nil {
			return w.a.say("already reconnecting (cancel_queries stops it)")
		}
		c := w.conn
		c.Database = w.home() // come back to the database that is open now, not the configured one
		connect, schema := w.a.d.Connect, w.homeSchema()
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
		w.reconnCancel = cancel
		return tea.Batch(w.a.say("reconnecting to %s…", c.Name), func() tea.Msg {
			o, err := reopen(ctx, connect, c, schema)
			return reconnectedMsg{ws: w.id, idx: idx, o: o, on: [2]string{c.Database, schema}, conn: c, err: err}
		})
	}})
	return nil
}

type reconnectedMsg struct {
	ws, idx int
	o       *Opened
	on      [2]string // the database and schema it was opened on
	conn    config.Connection
	err     error
}

// losses says what closing the workspace now cuts off or discards.
func (w *Workspace) losses() (lines []string) {
	if names := w.openTx(); len(names) > 0 {
		lines = append(lines, txLost(names))
	}
	if n := w.unsaved(); n > 0 {
		lines = append(lines, editsLost(n, w.conn.Name))
	}
	if n := w.runs(); n > 0 {
		lines = append(lines, runsLost(n, w.conn.Name))
	}
	if why := w.unsent(); why != "" {
		lines = append(lines, why)
	}
	if w.jobCancel != nil {
		lines = append(lines, "A background job (export, import, search or backup) is still running: it is stopped.")
	}
	return lines
}

func (w *Workspace) disconnect() tea.Cmd {
	lines := append([]string{"All of its tabs are closed."}, w.losses()...)
	w.a.push(&confirmDlg{title: "Disconnect " + w.conn.Name + "?", lines: lines, yes: "Disconnect", danger: w.dirty() || w.jobCancel != nil || w.unsent() != "", onYes: func() tea.Cmd {
		w.close()
		for i, x := range w.a.wss {
			if x == w {
				w.a.wss = append(w.a.wss[:i], w.a.wss[i+1:]...)
				break
			}
		}
		w.a.active = clamp(w.a.active, 0, len(w.a.wss)-1)
		w.a.inWS = len(w.a.wss) > 0
		return nil
	}})
	return nil
}

func (w *Workspace) pickSafeMode() tea.Cmd {
	var items []pickItem
	desc := map[safemode.Level]string{
		safemode.Silent: "send queries with no warning", safemode.Alert1: "confirm every query", safemode.Alert2: "confirm all but SELECT/EXPLAIN/SHOW",
		safemode.Safe1: "password for every query", safemode.Safe2: "password for all but SELECT/EXPLAIN/SHOW",
	}
	for _, l := range safemode.All {
		mark := "  "
		if l == w.level {
			mark = "• "
		}
		items = append(items, pickItem{Label: mark + l.Label(), Detail: desc[l], Value: l})
	}
	apply := func(l safemode.Level) tea.Cmd {
		w.level = l
		// the level lives in the connection (as in TablePlus), so config and toolbar cannot disagree
		w.conn.SafeMode = string(l)
		kept, err := w.setSaved(func(c *config.Connection) { c.SafeMode = string(l) })
		switch {
		case err != nil:
			return w.a.fail(err)
		case !kept:
			return w.a.say("safe mode: %s%s", l.Label(), notSaved)
		case w.conn.Source != "": // [[source]] files are read-only: say so instead of claiming it was saved
			return w.a.did("safe mode: %s for this session only (%s comes from %s; set safe_mode there to keep it)", l.Label(), w.conn.Name, w.conn.Source)
		}
		return w.a.did("safe mode: %s", l.Label())
	}
	w.a.push(&pickerDlg{title: "Safe mode for " + w.conn.Name, items: items, sel: itemAt(items, w.level), onPick: func(it pickItem, _ bool) tea.Cmd {
		l := it.Value.(safemode.Level)
		if l == w.level {
			return nil
		}
		// leaving a password-protected level needs the password, like TablePlus
		if (w.level == safemode.Safe1 || w.level == safemode.Safe2) && w.o.Password == "" {
			// nothing to compare against: a blank field must not pass as "the database password"
			w.a.push(&confirmDlg{title: "This connection has no stored password. Change safe mode to " + l.Label() + "?", yes: "Change", danger: true, onYes: func() tea.Cmd { return apply(l) }})
			return nil
		}
		if w.level == safemode.Safe1 || w.level == safemode.Safe2 {
			f := newForm("Enter the database password to change safe mode", []formField{{Key: "pw", Label: "Password", Kind: fSecret}},
				func(map[string]string) tea.Cmd { return apply(l) })
			f.validate = func(v map[string]string) error {
				if v["pw"] != w.o.Password {
					return fmt.Errorf("wrong password")
				}
				return nil
			}
			w.a.push(f)
			return nil
		}
		return apply(l)
	}})
	return nil
}

func (w *Workspace) pickDatabase() tea.Cmd {
	return w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		dbs, err := sess.Databases(ctx)
		return databasesMsg{dbs: dbs, err: err}
	})
}

type databasesMsg struct {
	dbs []string
	err error
}

func (w *Workspace) openDatabase(name string) tea.Cmd {
	switch {
	case w.switching:
		return w.a.say("the database is being switched; wait for it to finish")
	case w.applying: // Open anything comes here without asking action
		return w.a.say("%s", w.sending())
	case w.away == nil && name == w.sess.CurrentDatabase(): // the tabs belong here
		return w.a.say("%s is open", name)
	case w.busy():
		return w.a.say("a query is still running; cancel it before switching database")
	}
	lines := w.losses()
	if names := w.typed(); len(names) > 0 {
		lines = append(lines, "The SQL typed in "+strings.Join(names, ", ")+" is lost: save it first to keep it.")
	}
	if len(lines) > 0 {
		w.a.push(&confirmDlg{title: "Switching database closes all tabs", lines: lines, yes: "Switch", danger: true,
			onYes: func() tea.Cmd { return w.switchDatabase(name) }})
		return nil
	}
	return w.switchDatabase(name)
}

// typed names the query tabs whose text is stored nowhere, and the builders with a query in them.
func (w *Workspace) typed() (names []string) {
	for _, t := range w.tabs {
		q := queryOf(t)
		if q == nil {
			continue
		}
		b, _ := t.(*builderTab)
		if b != nil && len(b.q.Tables) > 0 || b == nil && q.file == "" && strings.TrimSpace(q.ed.Text()) != "" && (q.savedAs == "" || q.ed.Text() != q.lastAuto) {
			names = append(names, w.tabTitle(t))
		}
	}
	return names
}

func (w *Workspace) switchDatabase(name string) tea.Cmd {
	w.switching = true // until dbSwitchedMsg: anything typed into a tab now would be closed with it
	return w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		return dbSwitchedMsg{name: name, err: sess.UseDatabase(ctx, name)}
	})
}

type dbSwitchedMsg struct {
	name string
	err  error
}

// useSchema shows name in the sidebar and makes it the session's current schema (db.SchemaSetter), so the SQL
// editor, search in database, completion and the schema diff work in the schema on screen.
func (w *Workspace) useSchema(name string) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	if w.runs() > 0 || w.applying || w.plan != nil { // the rest of a run would go to the tables of the new schema, and its rows would be taken for theirs
		return w.a.say("something is still running on %s; wait for it or cancel it before switching schema", dotted([2]string{w.home(), w.sess.CurrentSchema()}))
	}
	_, ok := w.sess.(db.SchemaSetter)
	if ok && name != w.sess.CurrentSchema() {
		return w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg { // off the UI loop: a slow server must not freeze the app
			set, _ := sess.(db.SchemaSetter)
			if set == nil {
				return schemaSetMsg{name: name}
			}
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return schemaSetMsg{name: name, err: set.SetSchema(ctx, name)}
		})
	}
	w.sb.schema, w.sb.sel, w.sb.top = name, 0, 0
	if on := w.sess.CurrentSchema(); !ok && on != "" && name != on {
		return tea.Batch(w.sb.load(), w.a.say("the list shows %s; SQL without a schema name still runs in %s", name, on))
	}
	return w.sb.load()
}

type schemaSetMsg struct {
	name string
	err  error
}

// ---- Open Anything ----------------------------------------------------------------------

func (w *Workspace) openAnything() tea.Cmd {
	type target struct {
		kind string
		ref  db.ObjRef
		name string
		q    store.Query
	}
	var all []pickItem
	find := &finder{w: w}
	objects := func() []pickItem { // a search adds to the list (finder)
		out := make([]pickItem, 0, len(w.sb.objs))
		for _, o := range w.sb.objs {
			out = append(out, pickItem{Label: o.Name, Detail: string(o.Kind) + schemaSuffix(o.Schema), Value: target{kind: "object", ref: o.ObjRef}})
		}
		return out
	}
	var queries []pickItem
	readQs := func() {
		queries = nil
		for _, q := range w.a.queries {
			queries = append(queries, pickItem{Label: q.Name, Detail: "saved query", Value: target{kind: "query", q: q}})
		}
	}
	for _, name := range w.sb.dbs {
		all = append(all, pickItem{Label: name, Detail: "database", Value: target{kind: "database", name: name}})
	}
	for _, f := range []struct{ label, act string }{
		{"New SQL editor", "new_query_tab"}, {"Open connection", "open_connection"}, {"New session", "new_session"}, {"Switch session", "switch_session"}, {"Open database", "open_database"},
		{"Safe mode", "safe_mode"}, {"Key bindings", "help"}, {"Reload", "reload"}, {"Process list", "process_list"}, {"Disconnect", "disconnect"},
		{"User management", "users"}, {"ER diagram", "diagram"}, {"Metrics board", "metrics"}, {"Backup", "backup"}, {"Restore", "restore"},
		{"AI assistant", "assistant"}, {"MCP activity", "mcp_log"}, {"Run a plugin", "plugins"},
		{"Scheduled queries", "schedules"}, {"Audit log", "audit_log"}, {"Save a notebook report", "notebook"},
		{"Publish this notebook to a shared folder", "publish_notebook"}, {"Shared folders: pull and push", "shared_folders"},
		{"Cancel running queries", "cancel_queries"}, {"Close other tabs", "close_other_tabs"}, {"Close tabs to the right", "close_tabs_right"},
		{"Close all tabs", "close_all_tabs"}, {"Pin connection to this tab", "pin_connection"}, {"Schema diff", "schema_diff"}, {"Data diff", "data_diff"}, {"Fake data", "fake_rows"}, {"Connection details", "connection_details"}, {"Item overview", "item_overview"}, {"Rename tab", "rename_tab"}, {"Clear console", "clear_console"},
		{"Open a SQL file", "open_file"}, {"Open a recent file", "open_recent"}, {"Settings", "settings"}, {"Close other connections", "close_other_connections"},
		{"Background jobs", "jobs"}, {"Lock", "lock"}, {"Zen: hide panels", "toggle_panels"}, {"Move tab left", "move_tab_left"}, {"Move tab right", "move_tab_right"},
		{"New… (table, view, function, schema, database, group)", "new_menu"}, {"Tab menu", "tab_menu"}, {"Open docs", "open_docs"}, {sshLogLabel(), "ssh_log"},
	} {
		all = append(all, pickItem{Label: f.label, Detail: "feature", Value: target{kind: "action", name: f.act}})
	}
	if querybuild.Supported(w.caps.Dialect) {
		all = append(all, pickItem{Label: "Query builder", Detail: "feature", Value: target{kind: "action", name: "query_builder"}})
	}
	for _, n := range pluginNames() {
		all = append(all, pickItem{Label: n, Detail: "plugin", Value: target{kind: "plugin", name: n}})
	}
	rest := all
	readQs()
	all = slices.Concat(objects(), queries, rest)
	p := &pickerDlg{title: "Open anything  (^name anchors the start, name$ the end)", filter: true, items: all}
	p.onType = func(q string) tea.Cmd {
		return find.search(q, 100, func() tea.Cmd {
			all = slices.Concat(objects(), queries, rest)
			p.keepItem()
			return nil
		})
	}
	p.note = func() string {
		if find.busy {
			return "searching all keys…"
		}
		return find.note
	}
	p.onClose = find.stop
	p.dynamic = func(q string) []pickItem {
		type sc struct {
			it pickItem
			s  int
		}
		var hits []sc
		for _, it := range all {
			s, ok := matchName(q, it.Label, true)
			if t := it.Value.(target); ok || t.kind == "object" && find.hits[t.ref.Name] {
				hits = append(hits, sc{it, s})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].s > hits[j].s })
		var out []pickItem
		for _, h := range hits {
			out = append(out, h.it)
		}
		return out
	}
	p.items = p.dynamic("")
	p.onPick = func(it pickItem, ctrl bool) tea.Cmd {
		t := it.Value.(target)
		switch t.kind {
		case "object":
			return w.openObject(t.ref, ctrl)
		case "query":
			return w.openSaved(t.q)
		case "database":
			return w.openDatabase(t.name)
		case "plugin":
			return w.pluginsAction(t.name)
		}
		if cmd, ok := w.openAnythingExtra(t.name); ok {
			return cmd
		}
		return w.a.run(t.name)
	}
	// Tab completes the keyword with the selected name, so the next characters narrow it further
	p.keys = map[string]func(it pickItem, ok bool) tea.Cmd{"tab": func(it pickItem, ok bool) tea.Cmd {
		if ok {
			p.q.Set(it.Label)
			p.refresh()
		}
		return nil
	}}
	p.hint = "Enter: open   Alt+Enter: new tab   Tab: complete   Esc: close"
	w.a.push(p)
	return w.a.queriesDo("", nil, func(error) tea.Cmd { // the list on hand may be old
		readQs()
		all = slices.Concat(objects(), queries, rest)
		p.keepItem()
		return nil
	})
}

func schemaSuffix(s string) string {
	if s == "" {
		return ""
	}
	return "  " + s
}

// ---- view -------------------------------------------------------------------------------

// statusContext is the middle zone of the status bar: where you are in the data.
func (w *Workspace) statusContext() string {
	if q, ok := w.tab().(*queryTab); ok && !w.focusSB && !w.detailOn() && !w.consoleFocused() && !q.focusResults && q.ed != nil {
		return fmt.Sprintf("Ln %d, Col %d", q.ed.cur.row+1, q.ed.cur.col+1)
	}
	t, ok := w.tab().(*tableTab)
	if !ok || t.view != viewData {
		return ""
	}
	var parts []string // the row range is in the grid's own footer; this line adds the sort and filters
	for _, s := range t.sort {
		dir := "▲"
		if s.Desc {
			dir = "▼"
		}
		parts = append(parts, oneLine(s.Column)+" "+dir)
	}
	if n := len(t.filters.Active()); n > 0 {
		parts = append(parts, fmt.Sprintf("%d filter(s)", n))
	}
	return strings.Join(parts, "  ·  ")
}

// crumbs is the top bar's content: the path on the left (connection ▸ database ▸ tab), the
// state badges on the right (safe mode, unsaved edits, sending, workspace index). In a bar of W cells (0 = any width)
// the texts of the path are cut in the middle first, then the parts that matter least go; what one looks for before a
// write (safe mode, unsaved, READ-ONLY, the tag) is whole as long as it fits at all.
func (w *Workspace) crumbs(th Theme, W int) (l, right string) {
	for step := 0; ; step++ {
		texts := []string{oneLine(w.conn.Name), oneLine(w.here()), ""}
		if t := w.tab(); t != nil {
			texts[2] = oneLine(t.Title())
		}
		var more, alone bool
		if l, right, more, alone = w.crumbsAt(th, texts, step); W <= 0 {
			return l, right
		}
		least := 10 // cells of a text: less says little
		if alone {  // the connection's name is all that is left of the path
			least = 5
		}
		over := func() int { return width(l) + width(right) + 1 + boolInt(right != "") - W } // a blank between the sides, one at the end
		for n := over(); n > 0; n = over() {
			i := 0
			for j := range texts {
				if !alone && width(texts[j]) > width(texts[i]) {
					i = j
				}
			}
			if width(texts[i]) <= least {
				break
			}
			texts[i] = cutMiddle(texts[i], max(least, width(texts[i])-(n+2)/3))
			l, right, _, _ = w.crumbsAt(th, texts, step)
		}
		if over() <= 0 || !more {
			return l, right
		}
	}
}

// crumbsAt draws the two sides with these texts for the connection, the place and the tab. Every step leaves out one part
// more; more is false when nothing is left to leave out, alone true when only the connection is left of the path.
func (w *Workspace) crumbsAt(th Theme, texts []string, step int) (l, r string, more, alone bool) {
	c, bar := w.conn, th.StatusBar
	on := func(st lipgloss.Style) lipgloss.Style { return th.on(bar, st) }
	const (
		noProgram = iota + 1
		noEncoding
		noDriver
		noIndex
		noPlace
		noTab
		noName
		noSending
		noTag
		noUnsaved
	)
	if step < noProgram {
		l = th.TabActive.Render(" ▣ manydb ") + bar.Render(" ")
	} else {
		l = bar.Render(" ")
	}
	dot := on(th.OK).Render("● ")
	if w.lost {
		dot = on(th.Err).Render("✗ ")
	} else if w.busy() || w.applying {
		dot = on(th.Warn).Render(w.a.spinner() + " ")
	}
	name := []string{}
	if step < noName {
		name = append(name, dot+th.StatusKey.Render(texts[0]))
	}
	if (c.Tag != "" || c.Color != "") && step < noTag {
		name = append(name, th.TagStyle(c.Tag, w.a.tagColor(c)).Render(" "+strings.ToUpper(orDefault(c.Tag, "●"))+" "))
	}
	if c.ReadOnly {
		name = append(name, on(th.Warn).Bold(true).Render("READ-ONLY"))
	}
	left := []string{strings.Join(name, bar.Render(" "))}
	switch {
	case step < noDriver:
		left = append(left, on(th.DriverStyle(c.Driver)).Render(c.Driver)+bar.Render(" "+texts[1]))
	case step < noPlace:
		left = append(left, bar.Render(texts[1]))
	}
	if texts[2] != "" && step < noTab {
		left = append(left, bar.Bold(true).Render(texts[2]))
	}
	l += strings.Join(left, on(th.Dim).Render(" ▸ "))

	var right []string
	switch {
	case w.level != safemode.Silent:
		right = append(right, on(th.Warn).Bold(true).Render("⚠ "+w.level.Label()))
	case c.Tag == "production": // nothing asks before a write on production: say so loudly
		right = append(right, on(th.Warn).Render("safe mode off"))
	default:
		right = append(right, on(th.Dim).Render("safe mode off"))
	}
	if c.Encoding != "" && step < noEncoding {
		right = append(right, bar.Render("enc "+c.Encoding))
	}
	if w.dirty() && step < noUnsaved {
		right = append(right, on(th.Warn).Bold(true).Render("● unsaved"))
	}
	if w.applying && step < noSending {
		right = append(right, on(th.Accent).Render("sending…"))
	}
	if len(w.a.wss) > 1 && step < noIndex {
		right = append(right, bar.Render(fmt.Sprintf("workspace %d/%d", w.a.active+1, len(w.a.wss))))
	}
	return l, strings.Join(right, bar.Render("  ")), step < noUnsaved, step >= noTab
}

// canDetail says whether the row-detail pane can have the keyboard: the tab on screen has rows. Those of a query take the
// keys from its editor.
func (w *Workspace) canDetail() bool {
	if q := queryOf(w.tab()); q != nil {
		q.focusResults = q.focusResults || q.detailGrid() != nil
		return q.detailGrid() != nil
	}
	_, ok := w.tab().(detailer)
	return ok
}

// detailOn: the row-detail pane has the keyboard. It loses it to an editor that is gone to, or that a statement was run from.
func (w *Workspace) detailOn() bool {
	if !w.focusDetail || !w.showDetail {
		return false
	}
	if q := queryOf(w.tab()); q != nil {
		return q.focusResults && q.detailGrid() != nil
	}
	return true
}

// toggleDetail shows or hides the row details; a terminal with no room for them says so.
func (w *Workspace) toggleDetail() tea.Cmd {
	w.showDetail = !w.showDetail
	if w.showDetail {
		sbW, detW, _, _, _ := w.layout(w.a.w, w.a.bodyH())
		if detW == 0 {
			w.showDetail = false
			return w.a.fail(fmt.Errorf("the terminal is too narrow for the row details"))
		}
		w.focusSB = w.focusSB && sbW > 0
	}
	w.focusDetail = w.focusDetail && w.showDetail
	return nil
}

// layout is the pane geometry of a W x H body: sidebar, detail and console sizes and the main pane.
func layoutOf(showSB, showDetail, showConsole bool, W, H int) (sbW, detW, conH, mainW, mainH int) {
	return layoutSized(showSB, showDetail, showConsole, W, H, nil)
}

// layout is the pane layout of this workspace: the default sizes, or the ones dragged with the mouse.
func (w *Workspace) layout(W, H int) (sbW, detW, conH, mainW, mainH int) {
	sbW, detW, conH, mainW, mainH = layoutSized(w.showSB, w.showDetail, w.showConsole, W, H, w.a.panes)
	if sbW == 0 && detW == 0 && w.showSB && w.focusSB { // no room for two panes: the one that has the keys is shown
		sbW, mainW = W, 0
	}
	return
}

const (
	minPaneW = 16 // a dragged side pane stays at least this wide
	minMainW = 40 // and never squeezes the main pane narrower than this: the side panes give way first
)

// layoutSized is layoutOf with sizes the user dragged (sidebar and detail in columns, console in rows; 0 or
// missing = the default share of the window).
func layoutSized(showSB, showDetail, showConsole bool, W, H int, size map[string]int) (sbW, detW, conH, mainW, mainH int) {
	if showSB {
		sbW = clamp(W/4, 24, 40)
		if n := size["sidebar"]; n > 0 {
			sbW = max(n, minPaneW)
		}
	}
	if showDetail {
		detW = clamp(W/4, 30, 46)
		if n := size["detail"]; n > 0 {
			detW = max(n, minPaneW)
		}
	}
	if showConsole && H >= 14 { // a console needs room for the main pane too
		conH = clamp(H/4, 5, 12)
		if n := size["console"]; n > 0 {
			conH = clamp(n, 4, H-8)
		}
	}
	for _, p := range []struct {
		key string
		w   *int
	}{{"detail", &detW}, {"sidebar", &sbW}} { // a narrower window takes the room back from a dragged pane
		if short := minMainW - (W - sbW - detW - boolInt(sbW > 0) - boolInt(detW > 0)); short > 0 && size[p.key] > 0 && *p.w > 0 {
			*p.w = max(*p.w-short, minPaneW)
		}
	}
	mainH = H - conH
	mainW = W - sbW - detW
	if sbW > 0 { // one blank column between panes keeps the borders from doubling up
		mainW--
	}
	if detW > 0 {
		mainW--
	}
	if mainW < 20 && detW > 0 && sbW > 0 { // no room for both side panes: the details, opened last, win
		mainW, sbW = mainW+sbW+1, 0
	}
	if mainW < 20 {
		mainW, sbW, detW = W, 0, 0
	}
	return
}

func (w *Workspace) view(th Theme, W, H int) string {
	w.focusHint = ""
	sbW, detW, conH, mainW, mainH := w.layout(W, H)
	var cols []string
	if sbW > 0 {
		cols = append(cols, w.frame(th, w.sb.title(th, sbW-6, w.focusSB), w.sb.hint(th), w.sb.view(th, sbW-4, mainH-2, w.focusSB), sbW, mainH, w.focusSB), " ")
	}
	if mainW == 0 {
		cols = cols[:1]
	} else if w.panes.split {
		cols = append(cols, w.splitFrames(th, mainW, mainH))
	} else {
		cols = append(cols, w.paneFrame(th, w.tab(), 0, mainW, mainH, !w.focusSB && !w.detailOn(), !w.focusSB))
	}
	if detW > 0 {
		var hint string
		if w.detailOn() {
			enter := "edit"
			if t, ok := w.tab().(*tableTab); ok {
				enter = t.enterDoes()
			} else if q := queryOf(w.tab()); q != nil {
				enter = q.detailGrid().enterDoes(q.detailGrid().Editable)
			}
			hint = th.chips(keyIf("↵", enter), enter, "jk", "field", "Esc", "back")
		}
		cols = append(cols, " ", w.frame(th, "Row details", hint, w.detailView(th, detW-4, mainH-2), detW, mainH, w.detailOn()))
	}
	out := lipgloss.JoinHorizontal(lipgloss.Top, cols...)
	if conH > 0 {
		out += "\n" + w.frame(th, w.consoleTitle(), w.consoleHint(th), w.consoleView(th, W-4, conH-2), W, conH, w.focusConsole)
	}
	return out
}

func borderCol(th Theme, h int) string {
	return strings.TrimRight(strings.Repeat(th.Border.Render("│")+"\n", h), "\n")
}

// tabBar renders "1 ▦ customers ●" per tab for the main frame's top edge; the active one is
// highlighted, dimmed while the sidebar has focus.
func (w *Workspace) tabBar(th Theme, g, active int, focused bool, W int) string {
	var bar []string
	labels, before, after := w.shownTabs(g, active, W)
	if before {
		bar = append(bar, th.Dim.Render("‹"))
	}
	for _, l := range labels {
		switch {
		case l.idx == active && focused:
			bar = append(bar, th.TabActive.Render(l.text))
		case l.idx == active:
			bar = append(bar, th.TabActive.Faint(true).Render(l.text))
		default:
			bar = append(bar, th.TabIdle.Render(l.text))
		}
	}
	if after {
		bar = append(bar, th.Dim.Render("…"))
	}
	return strings.Join(bar, " ")
}

// tabLabel is one entry of the tab bar: the tab's index in w.tabs and its text.
type tabLabel struct {
	idx  int
	text string
}

// tabWindow picks the tabs [from, to) of widths ws that fit a bar of W cells with a blank between them, the active one
// always among them. A mark and a blank stand for the tabs left out on either side.
func tabWindow(ws []int, active, W int) (from, to int) {
	used := func(from, to int) int {
		n := 2*boolInt(from > 0) + 2*boolInt(to < len(ws)) + to - from - 1
		for _, w := range ws[from:to] {
			n += w
		}
		return n
	}
	active = clamp(active, 0, len(ws)-1)
	for from < active && used(from, active+1) > W {
		from++
	}
	for to = min(active+1, len(ws)); to < len(ws) && used(from, to+1) <= W; to++ {
	}
	return from, to
}

// shownTabs are the labels of group g that a bar of W cells shows, and whether tabs are left out before and after them.
// The bar and the mouse, which maps a click on it back to a tab, both use it.
func (w *Workspace) shownTabs(g, active, W int) (shown []tabLabel, before, after bool) {
	ls := w.tabLabels(g)
	ws, at := make([]int, len(ls)), 0
	for i, l := range ls {
		ws[i] = width(l.text)
		if l.idx == active {
			at = i
		}
	}
	from, to := tabWindow(ws, at, W)
	return ls[from:to], from > 0, to < len(ls)
}

// tabLabels are the labels of group g in bar order.
func (w *Workspace) tabLabels(g int) []tabLabel {
	var out []tabLabel
	n := 0
	for i, t := range w.tabs {
		if w.pane(t) != g {
			continue
		}
		n++
		icon := "▦"
		if _, ok := t.(*queryTab); ok {
			icon = "≡"
		}
		if _, ok := t.(*builderTab); ok {
			icon = "⧉"
		}
		if tt, ok := t.(*tableTab); ok { // a view gets the sidebar's view icon (T-P3-14)
			icon = objIcon(tt.ref.Kind)
		}
		title := oneLine(w.tabTitle(t))
		if t.Dirty() {
			title += " ●"
		}
		out = append(out, tabLabel{i, fmt.Sprintf(" %d %s %s ", n, icon, fit(title, min(width(title), 24)))})
	}
	return out
}

// paneFrame is one main frame: the tab bar of group g on its top edge and tab t (or the empty
// state) inside. focused lights the frame; barLit highlights the active tab in the bar.
func (w *Workspace) paneFrame(th Theme, t tabber, g, W, H int, focused, barLit bool) string {
	title, hint := w.conn.Name, ""
	body := ""
	if t != nil {
		busy := ""
		if b, ok := t.(interface{ Busy() bool }); ok && b.Busy() {
			busy = th.Warn.Render(" " + w.a.spinner() + " loading…")
		}
		title = w.tabBar(th, g, indexOf(w.tabs, t), barLit, W-6-width(busy)) + busy
		if h, ok := t.(interface{ Hint(Theme) string }); ok {
			hint = h.Hint(th)
		}
		body = t.View(th, W-4, H-2)
	} else {
		body = w.emptyView(th, W-4, H-2)
	}
	return w.frame(th, title, hint, strings.Join(padLines(strings.Split(body, "\n"), W-4, H-2), "\n"), W, H, focused)
}

// emptyView is shown in a workspace with no tabs: where you are and what to do next.
func (w *Workspace) emptyView(th Theme, W, H int) string {
	pre := keymap.Display(w.a.d.Keys.Prefix)
	k := w.a.d.Keys.ShownAnywhere
	var lines []string
	objs := th.Dim.Render(w.sb.listed() + " objects")
	if w.sb.err != "" { // the list failed: "0 objects" would read as an empty database (T-P3-20)
		objs = th.Err.Render("Could not load objects")
	}
	lines = append(lines, "",
		"   "+th.Title.Render(w.conn.Name)+"  "+th.DriverStyle(w.conn.Driver).Render(w.conn.Driver)+th.Dim.Render("  "+w.sess.ServerInfo()),
		"   "+th.Dim.Render(oneLine(w.sess.CurrentDatabase())+"  ·  ")+objs,
		"",
		"   "+th.Section.Render("Get started"),
		"   "+th.chips("↵", "open the highlighted table in the sidebar"),
		"   "+th.chips("/", "find a table by name (in the sidebar)"),
		"   "+th.chips(k("new_query_tab"), "open a SQL editor"),
		"   "+th.chips(k("open_anything"), "open anything: tables, saved queries, features"),
		"   "+th.chip(k("focus_left"))+" "+th.chip(k("focus_right"))+th.Hint.Render(" move between panes (the bright border shows which has the keys)"),
		"",
		"   "+th.Section.Render("Then"),
		"   "+th.chips("↵", "edit a cell (edits stay local until you commit)"),
		"   "+th.chips(k("preview"), "preview the SQL", k("commit"), "commit", k("discard"), "discard"),
		"   "+th.chips(k("filters"), "filter rows", k("show_structure"), "structure", k("safe_mode"), "safe mode"),
		"",
		"   "+th.chips(k("help"), "every key for the pane you are in"),
		"   "+th.chips("Esc", "cancels the prefix", pre+" "+pre, "sends "+pre+" itself"))
	for len(lines) < H {
		lines = append(lines, "")
	}
	return strings.Join(lines[:H], "\n")
}

func ansiTrunc(s string, w int) string { return fit(s, w) }

func (w *Workspace) detailView(th Theme, W, H int) string {
	var head, body []string
	var fields []int // the field of each body line
	d, ok := w.tab().(detailer)
	if !ok || len(d.Detail()) == 0 {
		none := "select a row"
		if q := queryOf(w.tab()); q != nil {
			if none = orDefault(q.rowsAway(), "no row: run a query that returns some"); q.running {
				none = "running…"
			}
		}
		body = append(body, "")
		for _, l := range wordWrap(none, max(1, W-3)) {
			body = append(body, th.Dim.Render("  "+l))
		}
	}
	if i, has := w.tab().(interface{ DetailInfo() string }); has && ok {
		if info := i.DetailInfo(); info != "" { // the current column's type · nullable · default · key; stays pinned above the fields
			head = append(head, th.Dim.Render(" "+fit(info, max(1, W-2))), "")
		}
	}
	curA, curB := -1, -1 // the body lines of the field the cursor is on
	if ok {
		field := 0
		for _, l := range d.Detail() {
			if l == "" {
				continue
			}
			name, val, _ := strings.Cut(l, ": ")
			mark := " "
			if strings.HasPrefix(name, "*") {
				mark, name = th.Warn.Render("*"), name[1:]
			}
			cur := field == d.DetailCol()
			if w.detailOn() && cur { // the pane's cursor is the grid's column
				mark = th.Accent.Render("▸")
			}
			start := len(body)
			field++
			body = append(body, mark+th.Accent.Render(strings.TrimSpace(name)))
			if val == "NULL" {
				body = append(body, "  "+th.Null.Render("NULL"))
			} else {
				for _, wl := range wrapText(val, W-3) {
					body = append(body, "  "+wl)
				}
			}
			if cur {
				curA, curB = start, len(body)-1
			}
			for len(fields) < len(body) {
				fields = append(fields, field-1)
			}
		}
	}
	// scroll: a row with more fields than the pane is tall keeps the current field in view, moving only as far as needed
	h := max(1, H-len(head))
	off := w.detailOff
	if curA >= 0 {
		if curA < off {
			off = curA
		}
		if curB >= off+h {
			off = curB - h + 1
		}
		if curB-curA+1 > h { // a field taller than the pane starts at its name
			off = curA
		}
	}
	off = max(0, min(off, len(body)-h))
	w.detailOff, w.detailField = off, nil
	if len(fields) > 0 {
		w.detailField = append(slices.Repeat([]int{-1}, len(head)), fields[off:]...)
	}
	return strings.Join(padLines(append(head, body[off:]...), W, H), "\n")
}
