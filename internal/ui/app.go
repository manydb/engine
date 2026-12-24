package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
	"manydb/internal/keymap"
	"manydb/internal/mcp"
	"manydb/internal/schedule"
	"manydb/internal/store"
)

// Deps is everything the UI needs from the outside; tests build one with fakes.
type Deps struct {
	Cfg      config.Config
	Keys     *keymap.Map
	Conns    []config.Connection
	ConnPath string
	Typed    string // the name of the connection that was given as a URL: ConnPath does not have it until the list is saved
	CfgPath  string // the config.toml in use (the -config flag); "" = the default location. The settings action opens it.
	Hist     *store.History
	Queries  *store.Queries
	State    *store.State
	Chats    *store.Chats // assistant chats; nil = store.DefaultChats()
	Connect  ConnectFunc
	NoTimers bool // tests: toasts stay until replaced, no timer commands are created
	// Update installs a newer release, if there is one, and says so in one line ("" = nothing to say). Init runs it in
	// the background when [general] auto_update is on; nil = no updates (tests, embedding).
	Update func() string
}

type App struct {
	d           *Deps
	th          Theme
	w, h        int
	welcome     *welcome
	wss         []*Workspace
	active      int
	askDB       bool // set by new_session: offer the database list once the connection opens
	inWS        bool // false: welcome screen
	overlays    []Overlay
	machine     keymap.Machine
	toast       string
	toastErr    bool
	toastSeq    int
	toastDone   bool                     // it reports something that was done (did)
	atWork      atomic.Int64             // statements and jobs on their way (see working)
	trouble     string                   // shown as a toast that the next one must not wipe: that one often follows at once ("saved")
	startWarn   string                   // what config.toml had wrong at the start, said again with the first connection
	queues      map[string]chan struct{} // the last work asked for per key (offLoop)
	writes      writes                   // what is being saved off the loop (offWrite)
	queries     []store.Query            // the saved queries as last read (readQueries)
	queriesAt   time.Time
	queriesBusy int    // reads of them on their way
	connsBusy   bool   // storeConns is saving
	connStamp   string // of the files that d.Conns was read from (lookAgain)
	spin        int    // current spinner frame
	spinning    bool   // a spinner tick is in flight
	nextID      int
	quit        bool
	deferred    []wsMsg // async results held back while a dialog is open
	startConn   *config.Connection
	mcp         *mcp.Server                   // when [mcp] enabled
	mcpErr      error                         // the listener could not start
	pending     map[string]context.CancelFunc // connections being opened (by name): one attempt each, cancellable
	asked       map[string]int                // by name: touched when the connection was asked for; -1 = reopened at the start
	touched     int                           // keys, pastes and clicks that went to a pane, not to a dialog
	sched       *schedule.Runner              // the [[schedule]] runner; nil = none configured
	schedErr    error                         // why the configured schedules could not be used
	mcpUI       chan func() tea.Cmd           // MCP goroutine -> UI loop (drained by pump from Init)
	term        termState                     // focus, idle time and mouse state (layout.go)
	panes       map[string]int                // pane sizes dragged with the mouse (state.json pane_sizes; layoutSized)

	clipAsked, clipAnswered int // reads of the clipboard, and the last one that got an answer
}

func NewApp(d *Deps) *App {
	if d.Connect == nil {
		d.Connect = DefaultConnect
	}
	d.Connect = GuardConnect(d.Connect, d.Cfg.Security.Audit, d.Cfg.Security.AuditFile, "tui")
	copyCSV, autoPrettyJSON = d.Cfg.CSV, d.Cfg.Table.AutoPrettyJSON
	var pluginConflicts []string
	if pb := pluginBindings(); len(pb) > 0 { // plugin shortcuts are Global bindings "plugin:<name>"
		if km, c, err := pluginBindingsChecked(d.Cfg); err == nil {
			d.Keys, pluginConflicts = km, c
		}
	}
	a := &App{d: d, th: NewTheme(d.Cfg.Theme), machine: keymap.Machine{Map: d.Keys}, panes: map[string]int{}}
	if d.State != nil {
		a.panes = d.State.PaneSizes()
	}
	a.logPluginConflicts(pluginConflicts)
	a.mcpUI = make(chan func() tea.Cmd) // also carries prompts from connect goroutines
	db.AskPassphrase = func(keyPath string) (string, error) { return a.askSecret("SSH key passphrase", keyPath) }
	askSecret = func(c config.Connection) (string, error) { return a.askSecret("Password", c.Name) }
	a.welcome = newWelcome(a)
	a.addSharedDirs()
	a.startSchedules()
	if d.Cfg.MCP.Enabled {
		a.mcp = mcp.New(d.Cfg, d.Conns)
		a.mcp.Approver = a.approve
		a.mcp.Queries, a.mcp.Hist, a.mcp.Boards = d.Queries, d.Hist, true
		if ln, err := net.Listen("tcp", a.mcpAddr()); err != nil {
			a.mcpErr = err
		} else if m := d.Cfg.MCP; m.TLSCert != "" {
			go func() { a.mcpServed(http.ServeTLS(ln, a.mcp.Handler(), m.TLSCert, m.TLSKey)) }()
		} else {
			go func() { a.mcpServed(http.Serve(ln, a.mcp.Handler())) }()
		}
	}
	return a
}

// mcpServed runs once the MCP listener has stopped serving (a bad tls_cert fails here, after the
// bind); the error reaches the UI loop instead of being dropped.
func (a *App) mcpServed(err error) {
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return
	}
	a.mcpUI <- func() tea.Cmd {
		a.mcpErr = err
		a.toast, a.toastErr = "MCP server stopped: "+err.Error(), true
		return nil
	}
}

// StartWith makes the program connect to c as soon as it starts.
func (a *App) StartWith(c config.Connection) {
	a.startConn = &c
	a.welcome.selectConn(c.Name) // where the list is left when it fails: Enter tries this one again, and e edits it
}

// keepAliveEvery: idle connections are pinged so servers, firewalls and SSH tunnels do not drop them.
const keepAliveEvery = 30 * time.Second

func (a *App) keepAliveTick() tea.Cmd {
	if !a.d.Cfg.General.KeepAlive || a.d.NoTimers {
		return nil
	}
	return tea.Tick(keepAliveEvery, func(time.Time) tea.Msg { return keepAliveMsg{} })
}

// approve shows the approval sheet for an MCP statement and blocks until it is answered.
// shortcut: if ctx ends first the sheet stays until dismissed (its answer is dropped).
func (a *App) approve(ctx context.Context, ap mcp.Approval) (bool, error) {
	ans := make(chan bool, 1)
	sheet := func() tea.Cmd {
		a.push(&confirmDlg{title: "MCP wants to run a statement", yes: "Approve", danger: true, armed: time.Now().Add(700 * time.Millisecond),
			lines: []string{"Token: " + ap.Token, "Connection: " + ap.Connection, "", ap.SQL},
			onYes: func() tea.Cmd { ans <- true; return nil },
			onNo:  func() tea.Cmd { ans <- false; return nil }})
		return nil
	}
	select {
	case a.mcpUI <- sheet:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	select {
	case ok := <-ans:
		return ok, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (a *App) Init() tea.Cmd {
	cmds := []tea.Cmd{a.init(), pump(a.mcpUI), a.idleTick()}
	a.term.lastKey = time.Now()
	if a.passcodeSet() { // the app starts locked
		a.lock()
	}
	if a.d.Cfg.Theme.Name == "auto" {
		cmds = append(cmds, tea.RequestBackgroundColor) // answered by a BackgroundColorMsg
	}
	if up := a.d.Update; up != nil && a.d.Cfg.General.AutoUpdate {
		cmds = append(cmds, func() tea.Msg { return updateMsg(up()) }) // a Cmd runs on its own goroutine: nothing waits for it
	}
	return tea.Batch(cmds...)
}

// askSecret shows a password dialog from a non-UI goroutine and blocks until it is answered.
func (a *App) askSecret(title, what string) (string, error) {
	ans := make(chan string, 1)
	var locked bool // written on the UI loop before ans is closed, read after: the channel orders them
	a.mcpUI <- func() tea.Cmd {
		if a.locked() { // no dialog can be answered behind the lock screen: fail the caller instead of hanging it
			locked = true
			close(ans)
			return nil
		}
		f := newForm(title, []formField{{Key: "v", Label: what, Kind: fSecret}}, func(v map[string]string) tea.Cmd {
			ans <- v["v"]
			return nil
		})
		f.onCancel = func() tea.Cmd { close(ans); return nil }
		a.push(f)
		return nil
	}
	v, ok := <-ans
	if !ok {
		if locked {
			return "", errors.New("locked")
		}
		return "", errors.New("cancelled")
	}
	return v, nil
}

func (a *App) init() tea.Cmd {
	var startup []string // every startup problem shows, none overwrites another; it stays until the next toast
	if a.mcpErr != nil {
		startup = append(startup, "MCP server could not start: "+a.mcpErr.Error())
	}
	startup = append(startup, a.d.Cfg.Warnings...) // also printed to stderr by main
	a.startWarn = strings.Join(a.d.Cfg.Warnings, "  ·  ")
	if e := themeError(a.d.Cfg.Theme); e != "" {
		startup = append(startup, e)
	}
	if w := a.d.Keys.Warnings(); len(w) > 0 { // T-P2-06: also printed to stderr by main
		startup = append(startup, w...)
	}
	if len(startup) > 0 {
		a.toast, a.toastErr = strings.Join(startup, "  ·  "), true
		a.toastSeq++
	}
	if a.startConn != nil {
		return tea.Batch(a.openConnection(*a.startConn), a.keepAliveTick())
	}
	if !a.d.Cfg.General.ReopenWorkspaces {
		return a.keepAliveTick()
	}
	// reopen what was open when manydb last quit (each in the database it was showing)
	var cmds []tea.Cmd
	for _, ws := range a.d.State.LastSession() {
		if c, ok := a.connByName(ws.Connection); ok {
			c.Database = orDefault(ws.Database, c.Database)
			cmds = append(cmds, a.openConnection(c))
			a.asked[c.Name] = -1 // the one that is shown first stays in front
		}
	}
	return tea.Batch(append(cmds, a.keepAliveTick())...)
}

// saveSession remembers the open workspaces for the next start.
func (a *App) saveSession() {
	var last []store.Workspace
	for _, w := range a.wss {
		if w.nameNow(); w.saved == nil { // the next start would not find its connection, or another one
			continue
		}
		last = append(last, store.Workspace{Connection: w.conn.Name, Database: w.home()})
	}
	a.d.State.SetLastSession(last)
}

// ---- messages ---------------------------------------------------------------------------

type wsMsg struct { // async result for workspace ws (and optionally one of its tabs)
	ws  int
	tab int
	gen int // workspace generation when the work started
	msg tea.Msg
}

type connectedMsg struct {
	name string
	seen int64 // the renames that name goes by
	o    *Opened
	err  error
}

type toastClearMsg struct{ seq int }

type updateMsg string

type keepAliveMsg struct{}

type testedMsg struct {
	name, info string
	err        error
}

// ---- helpers used by the other files ------------------------------------------------------

func (a *App) push(o Overlay) {
	if _, isLock := o.(*lockDlg); !isLock && a.locked() { // the lock stays on top: nothing opens over it
		a.overlays = append(a.overlays[:len(a.overlays)-1], o, a.overlays[len(a.overlays)-1])
		return
	}
	a.overlays = append(a.overlays, o)
	a.machine = keymap.Machine{Map: a.d.Keys} // a pending prefix must not outlive a dialog
}

// say shows a message that claims nothing was done: a refusal, a hint, work that has begun.
func (a *App) say(format string, args ...any) tea.Cmd {
	return a.notify(false, fmt.Sprintf(format, args...))
}

func (a *App) fail(err error) tea.Cmd { return a.notify(true, err.Error()) }

func (a *App) notify(isErr bool, text string) tea.Cmd {
	if a.trouble != "" {
		isErr, text, a.trouble = true, text+"  ·  "+a.trouble, ""
	}
	a.toast, a.toastErr = marks(strings.NewReplacer("\n\t", " ", "\n", " ").Replace(text)), isErr
	a.toastSeq, a.toastDone = a.toastSeq+1, false
	if a.d.NoTimers {
		return nil
	}
	seq := a.toastSeq
	return tea.Tick(6*time.Second, func(time.Time) tea.Msg { return toastClearMsg{seq} })
}

func (a *App) errorDialog(title string, err error) {
	lines := strings.Split(marks(err.Error()), "\n")
	if s := db.AdviceOf(err); s != "" { // what to check first, then the driver's words
		lines = append([]string{marks(s), ""}, lines...)
	}
	a.push(&textViewDlg{title: "✗ " + title, danger: true, lines: lines})
}

func (a *App) ws() *Workspace {
	if a.inWS && a.active >= 0 && a.active < len(a.wss) {
		return a.wss[a.active]
	}
	return nil
}

func (a *App) wsByID(id int) *Workspace {
	for _, w := range a.wss {
		if w.id == id {
			return w
		}
	}
	return nil
}

// saveConns writes connections.toml; connections from [[source]] folders belong to their own files.
func (a *App) saveConns() error {
	if a.connsBusy {
		return errConnsBusy
	}
	cs, err := writeConns(a.d.ConnPath, a.d.Conns)
	if err == nil {
		was := a.d.Conns
		a.d.Conns = cs
		a.followConns(was, true) // it deletes nothing itself: what is gone now, another program deleted
	}
	return err
}

// writeConns writes conns to path and returns the list as it is from then on.
func writeConns(path string, conns []config.Connection) ([]config.Connection, error) {
	own := make([]config.Connection, 0, len(conns))
	for _, c := range conns {
		if c.Source == "" {
			own = append(own, c)
		}
	}
	if err := config.SaveConnections(path, own); err != nil {
		return nil, err
	}
	// the file may hold what another window changed meanwhile: show that from here on
	if cs, err := config.LoadConnections(path); err == nil {
		for _, c := range conns {
			if c.Source != "" && !slices.ContainsFunc(cs, func(o config.Connection) bool { return o.Name == c.Name }) {
				cs = append(cs, c) // as LoadAllConnections: the main file wins
			}
		}
		conns = cs
	}
	return conns, nil
}

// tagNames lists the tags a connection can carry: the defaults, then the [[tag]] entries.
func (a *App) tagNames() []string {
	out := append([]string(nil), config.DefaultTags...)
	for _, t := range a.d.Cfg.Tags {
		if !contains(out, t.Name) {
			out = append(out, t.Name)
		}
	}
	return out
}

// tagColor is the colour of a connection's tag: its own Color, else the [[tag]] colour ("" = the theme's).
// A preset colour is drawn as the theme's colour of that name (config.ThemedColor), so it changes with the theme.
func (a *App) tagColor(c config.Connection) string {
	if c.Color != "" {
		return config.ThemedColor(a.th.pal, c.Color)
	}
	return config.ThemedColor(a.th.pal, config.Tags(a.d.Cfg.Tags)[c.Tag])
}

// openConnection connects asynchronously and opens a workspace when done.
func (a *App) openConnection(c config.Connection) tea.Cmd {
	connect := a.d.Connect
	if _, busy := a.pending[c.Name]; busy {
		return a.say("already connecting to %s (Esc on the connection list cancels)", c.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	if a.pending == nil {
		a.pending, a.asked = map[string]context.CancelFunc{}, map[string]int{}
	}
	a.pending[c.Name], a.asked[c.Name] = cancel, a.touched
	_, seen := a.d.State.NameNow("", 0)
	return tea.Batch(a.say("connecting to %s…", c.Name), func() tea.Msg {
		o, err := connect(ctx, c)
		return connectedMsg{name: c.Name, seen: seen, o: o, err: err}
	})
}

// elsewhere reports whether the user went on working while name was being connected: its workspace must not take the
// screen then, or the rest of what is being typed would run as commands there.
func (a *App) elsewhere(name string) bool {
	if a.ws() == nil {
		return a.welcome.searching
	}
	return len(a.overlays) > 0 || a.asked[name] != a.touched
}

// wayTo names the key that shows the last workspace.
func (a *App) wayTo() string {
	action := "workspaces"
	switch last := len(a.wss) - 1; {
	case a.ws() == nil:
	case a.active == last-1:
		action = "next_workspace"
	case a.active == 0:
		action = "prev_workspace"
	}
	return orDefault(boundKey(a.d.Keys, keymap.Global, action), "the list of workspaces")
}

// connectTimeout bounds one connection attempt (password prompts and SSH included).
const connectTimeout = 2 * time.Minute

// cancelConnecting aborts every connection attempt in flight; it reports how many there were.
func (a *App) cancelConnecting() int {
	n := len(a.pending)
	for _, cancel := range a.pending {
		cancel()
	}
	return n
}

func (a *App) connByName(name string) (config.Connection, bool) {
	for _, c := range a.d.Conns {
		if c.Name == name {
			return c, true
		}
	}
	return config.Connection{}, false
}

// ---- update -----------------------------------------------------------------------------

// spinFrames animate the health dot and "loading…" labels while something runs.
var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type spinMsg struct{}

func spinTick() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg { return spinMsg{} })
}

func (a *App) spinner() string { return spinFrames[a.spin%len(spinFrames)] }

func (a *App) anyBusy() bool {
	for _, w := range a.wss {
		if w.busy() || w.applying || w.sb.loading || w.sb.find.busy || w.sb.past.running() {
			return true
		}
	}
	return false
}

// Update runs the message, then starts the spinner if that made a workspace busy; the
// spinner keeps ticking only while something is still running.
func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(spinMsg); ok {
		a.spin++
		if a.anyBusy() {
			return a, spinTick()
		}
		a.spinning = false
		return a, nil
	}
	m, cmd := a.update(msg)
	if more := a.followHistory(); more != nil {
		cmd = tea.Batch(cmd, more)
	}
	a.showHeld()
	if !a.spinning && !a.d.NoTimers && a.anyBusy() {
		a.spinning = true
		cmd = tea.Batch(cmd, spinTick())
	}
	return m, cmd
}

func (a *App) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var look tea.Cmd
	switch msg.(type) { // what can store something for a connection, or send something to it
	case tea.KeyPressMsg, tea.PasteMsg, tea.MouseClickMsg, tea.FocusMsg, wsMsg, runActionMsg:
		look = a.lookAgain()
	}
	m, cmd := a.handle(msg)
	if look == nil {
		return m, cmd
	}
	return m, tea.Batch(look, cmd)
}

func (a *App) handle(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg.(type) {
	case tea.KeyMsg, tea.MouseMsg, tea.PasteMsg, tea.FocusMsg: // all that says somebody is there; MouseMsg is the wheel too
		was := a.locked()
		cmd := a.idleCheck(time.Now()) // it can come before the tick, after a sleep of the computer
		a.term.lastKey = time.Now()
		if !was && a.locked() { // it was meant for the screen that is covered now, not for the passcode
			if _, ok := msg.(tea.FocusMsg); ok {
				a.term.blurred = false
			}
			return a, cmd
		}
	}
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		a.w, a.h = m.Width, m.Height
		for _, w := range a.wss {
			w.resize(a.w, a.h-2)
		}
		return a, nil
	case liveMsg:
		return a, m.f()
	case checkFormMsg:
		return a, a.check(m.f, m.vals)
	case clipMsg:
		return a, a.clipDone(m)
	case clipLateMsg:
		return a, a.clipLate(m)
	case runActionMsg:
		return a, a.run(m.action)
	case keepAliveMsg:
		var cmds []tea.Cmd
		for _, w := range a.wss {
			cmds = append(cmds, w.ping())
		}
		return a, tea.Batch(append(cmds, a.keepAliveTick())...)
	case testedMsg:
		if m.err != nil {
			a.toast = ""
			a.errorDialog("Connection test failed: "+m.name, m.err)
			return a, nil
		}
		return a, a.did("%s: connection works (%s)", m.name, m.info)
	case tea.FocusMsg:
		a.term.blurred = false
		return a, nil
	case tea.BlurMsg:
		a.term.blurred = true
		return a, nil
	case idleTickMsg:
		return a, tea.Batch(a.idleCheck(time.Now()), a.idleTick())
	case settingsDoneMsg:
		if m.err != nil {
			return a, a.fail(m.err)
		}
		return a, a.did("%s saved: restart manydb to apply changes to it", a.cfgPath())
	case updateMsg:
		if m == "" {
			return a, nil
		}
		return a, a.say("%s", string(m))
	case toastClearMsg:
		if m.seq == a.toastSeq {
			a.toast = ""
		}
		return a, nil
	case connectedMsg:
		if cancel := a.pending[m.name]; cancel != nil {
			cancel()
			delete(a.pending, m.name)
		}
		if m.err != nil && errors.Is(m.err, context.Canceled) {
			a.askDB = false
			return a, a.say("connection to %s cancelled", m.name)
		}
		if m.err != nil {
			a.askDB = false
			if a.elsewhere(m.name) { // a dialog would take the keys that are being typed
				return a, a.fail(fmt.Errorf("connection to %s failed: %w", m.name, m.err))
			}
			a.toast = ""
			a.errorDialog("Connection failed", m.err)
			return a, nil
		}
		c, ok := a.connByName(m.name)
		if now, _ := a.d.State.NameNow(m.name, m.seen); now != m.name { // renamed by another program while it was being opened
			c, ok = a.connByName(now)
		}
		if !ok {
			a.shut(m.o)
			return a, nil
		}
		a.d.State.TouchConnected(c.Name) // "last connected" on the welcome screen
		a.nextID++
		w := newWorkspace(a, a.nextID, c, m.o)
		w.saved = &c
		w.resize(a.w, a.h-2)
		a.wss = append(a.wss, w)
		news := "connected to " + c.Name
		if a.elsewhere(m.name) {
			a.askDB = false // its list of databases would take the keys as well
			news += ": " + a.wayTo() + " goes there"
		} else {
			a.active, a.inWS = len(a.wss)-1, true
		}
		w.logBootstrap()
		if a.startWarn != "" { // "connecting" and "connected" follow the start at once: nobody would have read it
			a.trouble, a.startWarn = a.startWarn, ""
		}
		cmds := []tea.Cmd{a.did("%s", news), w.init(), w.restoreTabs()}
		if c.Open != nil {
			cmds = append(cmds, w.openTarget(*c.Open))
		}
		if a.askDB { // new_session: databasesMsg shows the picker only when there is a choice
			cmds = append(cmds, w.pickDatabase())
		}
		return a, tea.Batch(cmds...)
	case reconnectedMsg:
		w := a.wsByID(m.ws)
		if w != nil && w.reconnCancel != nil {
			w.reconnCancel()
			w.reconnCancel = nil
		}
		if m.err != nil {
			a.errorDialog("Reconnect failed", m.err)
			return a, nil
		}
		if w == nil {
			a.shut(m.o)
			return a, nil
		}
		if on := [2]string{w.home(), w.homeSchema()}; on != m.on { // a USE or the schema picker moved the workspace while it was being opened
			a.shut(m.o)
			return a, a.fail(fmt.Errorf("not reconnected: the workspace moved from %s to %s meanwhile; reconnect again", dotted(m.on), dotted(on)))
		}
		old, unsent := w.o, w.dropPlan(nil)
		w.closeSide()
		if m.conn.ReadOnly != w.conn.ReadOnly || len(m.conn.Mask) != len(w.conn.Mask) { // tightened meanwhile
			if sess, err := guard.Again(m.o.Sess, w.conn); err == nil {
				m.o.Sess = sess
			}
		}
		w.o, w.sess, w.caps = m.o, m.o.Sess, m.o.Sess.Caps()
		w.lost = false
		trip := w.away != nil
		if !trip {
			w.shown = m.o.Sess.CurrentDatabase()
		}
		w.forget(nil) // also bumps the generation: in-flight results from the old session are dropped
		a.shut(old)
		w.logBootstrap()
		cmds := []tea.Cmd{a.did("reconnected to %s", w.conn.Name), w.sb.load()}
		if unsent {
			cmds[0] = a.fail(fmt.Errorf("reconnected to %s; what was being prepared was not sent: do it again", w.conn.Name))
		}
		if trip { // the run that was elsewhere ended with the old session
			cmds = append(cmds, w.away.q.CancelWork(), w.follow())
		}
		for _, t := range w.tabs {
			if tt, ok := t.(*tableTab); ok && !tt.creating && !tt.keepsEdits() {
				cmds = append(cmds, tt.load())
			}
		}
		return a, tea.Batch(cmds...)
	case wsMsg:
		_, found := m.msg.(foundMsg)                                 // opens nothing, and Open Anything waits for it
		if len(a.overlays) > 0 && !found && !a.passesSlowPrompt(m) { // results that would open a dialog over the current one wait until it closes
			a.deferred = append(a.deferred, m)
			return a, nil
		}
		if w := a.wsByID(m.ws); w != nil {
			return a, a.late(w, func() tea.Cmd { return w.handle(m) })
		}
		return a, nil
	case tea.ColorProfileMsg:
		a.colourProfile(m.Profile)
		return a, nil
	case tea.BackgroundColorMsg: // theme.name = "auto" follows the terminal
		if termDark != m.IsDark() {
			termDark = m.IsDark()
			a.th = NewTheme(a.d.Cfg.Theme)
		}
		return a, nil
	case tea.KeyPressMsg:
		return a, a.key(m)
	case tea.MouseClickMsg, tea.MouseReleaseMsg, tea.MouseMotionMsg:
		return a, a.mouse(msg.(tea.MouseMsg))
	case tea.MouseWheelMsg:
		// the wheel is three arrow keys (the terminal convention), so every pane and dialog
		// scrolls without knowing about the mouse; horizontal ticks move one column
		code, n := tea.KeyDown, 3
		switch m.Button {
		case tea.MouseWheelUp:
			code = tea.KeyUp
		case tea.MouseWheelLeft:
			code, n = tea.KeyLeft, 1
		case tea.MouseWheelRight:
			code, n = tea.KeyRight, 1
		}
		if a.machine.Pending() { // a scroll is not the key after the prefix: drop the prefix instead of running up/down's action
			a.machine = keymap.Machine{Map: a.d.Keys}
		}
		back, ok := a.wheelTo(m.X, m.Y, code == tea.KeyLeft || code == tea.KeyRight)
		var cmds []tea.Cmd
		for i := 0; i < n && ok; i++ {
			cmds = append(cmds, a.key(tea.KeyPressMsg{Code: code}))
		}
		back()
		return a, tea.Batch(cmds...)
	case tea.ClipboardMsg:
		a.clipAnswered = a.clipAsked
		if m.Content == "" {
			return a, a.fail(errClipEmpty)
		}
		if len(a.overlays) == 0 {
			return a, a.forward(m)
		}
		return a, nil
	case tea.PasteMsg:
		if len(a.overlays) > 0 {
			return a, a.updateTop(m)
		}
		a.touched++
		return a, a.forward(m)
	}
	return a, nil
}

func (a *App) updateTop(msg tea.Msg) tea.Cmd {
	top := len(a.overlays) - 1
	o, cmd := a.overlays[top].Update(msg)
	// The callback may have pushed a follow-up dialog above this one (pick -> form):
	// drop only the one that closed, never truncate.
	if o == nil {
		a.overlays = append(a.overlays[:top], a.overlays[top+1:]...)
	} else {
		a.overlays[top] = o
	}
	if len(a.overlays) == 0 && len(a.deferred) > 0 {
		q := a.deferred
		a.deferred = nil
		cmds := []tea.Cmd{cmd}
		for _, m := range q {
			m := m
			cmds = append(cmds, func() tea.Msg { return m })
		}
		return tea.Batch(cmds...)
	}
	return cmd
}

// forward hands a key to the focused widget.
func (a *App) forward(msg tea.Msg) tea.Cmd {
	if w := a.ws(); w != nil {
		return w.input(msg)
	}
	return a.welcome.input(msg)
}

func (a *App) context() string {
	if w := a.ws(); w != nil {
		return w.context()
	}
	return keymap.Global
}

func (a *App) key(k tea.KeyPressMsg) tea.Cmd {
	a.term.mouse.item = nil // the cursor can be elsewhere now: the next click is not the second half of a double click
	if len(a.overlays) > 0 {
		return a.updateTop(k)
	}
	a.touched++
	res := a.machine.Feed(a.context(), keymap.FromMsg(k))
	switch {
	case res.Action != "":
		return a.run(res.Action)
	case res.Unknown:
		if w := a.ws(); w != nil {
			if where := w.elsewhereKey(keymap.FromMsg(k)); where != "" {
				return a.say("%s", where)
			}
		}
		return a.notify(true, "no binding for that key after the prefix ("+orDefault(boundKey(a.d.Keys, a.context(), "help"), "the help")+" lists them)")
	case res.Pending:
		return nil
	case res.Passthrough:
		if keymap.FromMsg(k) == a.d.Keys.Prefix { // prefix twice: deliver the raw key
			return a.forward(k)
		}
		if keymap.FromMsg(k) == "ctrl+c" && a.context() != keymap.Editor { // T-P3-11: Ctrl+C does not quit; say what does
			q := boundKey(a.d.Keys, keymap.Global, "quit")
			if n := lockQuitNoPrefix(a.d.Keys); n != "" { // a no-prefix quit is the quicker answer
				q = keymap.Display(n)
			}
			if q != "" {
				return tea.Batch(a.forward(k), a.say("Quit with %s", q))
			}
		}
		return a.forward(k)
	}
	return nil
}

// run executes a prefix action. Workspace-only actions are ignored on the welcome screen.
func (a *App) run(action string) tea.Cmd {
	if cmd, ok := a.runAppAction(action); ok {
		return cmd
	}
	switch action {
	case "quit":
		return a.confirmQuit()
	case "help":
		a.showHelp()
		return nil
	case "workspaces":
		return a.pickWorkspace()
	case "open_connection":
		return a.pickConnection(false)
	case "new_session":
		return a.pickConnection(true)
	case "switch_session":
		return a.pickWorkspace()
	case "lock":
		return a.lock()
	case "next_workspace", "prev_workspace":
		if len(a.wss) > 0 {
			d := 1
			if action == "prev_workspace" {
				d = -1
			}
			a.active = (a.active + d + len(a.wss)) % len(a.wss)
			a.inWS = true
		}
		return nil
	case "new_tab":
		if a.ws() == nil {
			a.inWS = false
			return nil
		}
	}
	if w := a.ws(); w != nil {
		return w.action(action)
	}
	return a.welcome.action(action)
}

// working marks a statement or a job as on its way until the returned function is called.
func (a *App) working() (done func()) { a.atWork.Add(1); return func() { a.atWork.Add(-1) } }

// settle waits for the statements that quitting cancelled, up to d: a cancel is a message to the server, and one that is
// not sent leaves an UPDATE running that is saved after manydb has gone. A commit gets the same time to end.
func (a *App) settle(d time.Duration) {
	for end := time.Now().Add(d); a.atWork.Load() > 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
}

// quitNow saves the session, closes every workspace and ends the program (no questions asked).
func (a *App) quitNow() tea.Cmd {
	a.quit = true
	a.lookAgain() // what is stored now goes by the names that the connections have now
	a.saveSession()
	for _, w := range a.wss {
		w.close()
	}
	return tea.Quit
}

// End is called once the program has stopped, for whatever reason. A signal (kill, a closed terminal window) stops it
// without a word to Update, so the tabs are remembered and the connections closed here. It returns what could not be saved.
func (a *App) End() (lost []string) {
	if !a.quit {
		a.quitNow()
	}
	a.settle(3 * time.Second)
	return a.writes.lost()
}

func (a *App) confirmQuit() tea.Cmd {
	quit := a.quitNow
	// one question, named after the worst loss; its lines say everything that is lost
	title, yes := "", "Quit"
	var lines []string
	for _, w := range a.wss {
		if w.applying {
			title = "A commit is still running. Quit anyway?"
			lines = append(lines, "Quitting now cuts the running statements off: the change may be saved or not.")
		}
	}
	for _, w := range a.wss { // a modified .sql file asks to be saved
		for _, t := range w.tabs {
			if q, ok := t.(*queryTab); ok && q.fileDirty() && title == "" {
				q.askSave(a.confirmQuit)
				return nil
			}
		}
	}
	for _, w := range a.wss {
		if names := w.openTx(); len(names) > 0 {
			if title == "" {
				title, yes = names[0]+" has an open transaction. Quit and roll back?", "Roll back and quit"
			}
			lines = append(lines, txLost(names))
		}
	}
	for _, w := range a.wss {
		if w.jobCancel != nil {
			title = cmp.Or(title, "A background job is still running. Quit anyway?")
			lines = append(lines, "The export, import, search or backup in "+w.conn.Name+" is stopped; its output may be incomplete.")
		}
	}
	for _, w := range a.wss {
		if why := w.unsent(); why != "" {
			title = cmp.Or(title, map[bool]string{true: "A commit has not been sent yet. Quit anyway?", false: "A change has not been sent yet. Quit anyway?"}[w.commitWaits(nil)])
			lines = append(lines, why)
		}
	}
	for _, w := range a.wss {
		if n := w.runs(); n > 0 {
			title = cmp.Or(title, "A statement is still running. Quit and cancel it?")
			lines = append(lines, runsLost(n, w.conn.Name))
		}
	}
	for _, w := range a.wss {
		if n := w.unsaved(); n > 0 {
			title = cmp.Or(title, "Quit with uncommitted changes?")
			lines = append(lines, editsLost(n, w.conn.Name))
		}
	}
	if names := a.writes.pending(); len(names) > 0 {
		title = cmp.Or(title, "Something is still being saved. Quit anyway?")
		lines = append(lines, "Quitting waits up to three seconds for "+strings.Join(names, ", ")+".")
	}
	if title == "" {
		return quit()
	}
	a.push(&confirmDlg{title: title, lines: lines, yes: yes, danger: true, onYes: quit})
	return nil
}

// pickConnection lists saved connections; askDB makes the new workspace offer its database list next.
func (a *App) pickConnection(askDB bool) tea.Cmd {
	var items []pickItem
	for _, c := range a.d.Conns {
		items = append(items, pickItem{Label: c.Name, Detail: c.Driver + " " + c.Host, Value: c})
	}
	a.push(&pickerDlg{title: "Open connection", filter: true, items: items, empty: "no saved connections",
		onPick: func(it pickItem, _ bool) tea.Cmd {
			a.askDB = askDB
			return a.openConnection(it.Value.(config.Connection))
		}})
	return nil
}

func (a *App) pickWorkspace() tea.Cmd {
	var items []pickItem
	for i, w := range a.wss {
		detail := w.conn.Driver
		if i == a.active && a.inWS {
			detail += "  ● current"
		}
		items = append(items, pickItem{Label: a.stackLabel(w), Detail: detail, Value: i})
	}
	items = append(items, pickItem{Label: "‹ connection list ›", Value: -1}, pickItem{Label: "‹ close other connections ›", Value: -2})
	cur := -1
	if a.inWS {
		cur = a.active
	}
	a.push(&pickerDlg{title: "Workspaces", items: items, sel: itemAt(items, cur), onPick: func(it pickItem, _ bool) tea.Cmd {
		if it.Value.(int) == -2 {
			return a.closeOthers()
		}
		if i := it.Value.(int); i >= 0 {
			a.active, a.inWS = i, true
		} else {
			a.inWS = false
		}
		return nil
	}})
	return nil
}

// ---- view -------------------------------------------------------------------------------

func (a *App) View() tea.View {
	v := tea.NewView(a.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion // for the wheel and clicks; shift-drag still selects terminal text
	v.ReportFocus = true                  // FocusMsg / BlurMsg: finish signals only fire while unfocused
	v.WindowTitle = "manydb"
	if c := a.th.pal["window_bg"]; strings.HasPrefix(c, "#") { // theme key window_bg paints the terminal background
		v.BackgroundColor = lipgloss.Color(c)
	}
	if c := a.th.pal["fg"]; strings.HasPrefix(c, "#") { // and fg its text, so a light theme is not drawn in a dark terminal's text colour
		v.ForegroundColor = lipgloss.Color(c)
	}
	return v
}

func (a *App) render() string {
	a.term.drawn, a.term.covered = drawnDlg{}, 0
	if a.w < 20 || a.h < 6 {
		msg := fmt.Sprintf("manydb needs at least 20×6 cells (this terminal is %d×%d)", a.w, a.h)
		if a.locked() { // keys still reach the lock: say it is there
			msg = "🔒 locked: " + msg
		} else if len(a.overlays) > 0 {
			msg += "; a dialog is open"
		}
		return msg
	}
	bodyH := a.bodyH()
	var body string
	if w := a.ws(); w != nil {
		body = w.view(a.th, a.w, bodyH)
	} else {
		body = a.welcome.view(a.th, a.w, bodyH)
	}
	lines := strings.Split(body, "\n")
	if a.machine.Pending() {
		wk := a.whichKey(a.w)
		if len(wk) > len(lines) { // a tiny terminal: clip the panel instead of pushing the bars off screen
			wk = wk[:len(lines)]
		}
		lines = append(lines[:max(0, len(lines)-len(wk))], wk...)
		a.term.covered = len(wk)
	} else if ep := a.noticePanel(len(lines) / 2); ep != nil {
		lines = append(lines[:len(lines)-len(ep)], ep...)
		a.term.covered = len(ep)
	}
	out := a.topBar() + "\n" + strings.Join(lines, "\n")
	if !a.zen() {
		out += "\n" + a.statusLine()
	}
	for i, o := range a.overlays {
		if l, ok := o.(*lockDlg); ok { // the lock covers everything
			a.term.drawn = drawnDlg{}
			out = l.cover(a.th, a.w, a.h)
			continue
		}
		if i == len(a.overlays)-1 { // only the top dialog is bright: everything under it recedes
			out = a.th.backdrop(out)
		}
		a.term.drawn.o = o
		out, a.term.drawn.placed = place(out, o.View(a.th, a.w, a.h), a.w, a.h)
	}
	return out
}

// whichKey is the panel shown while the prefix is pending: the bindings of the focused pane,
// then the global ones, laid out in columns that fit the width. tab_1..9 collapse to one entry.
func (a *App) whichKey(w int) []string {
	ctx := a.context()
	type entry struct{ key, desc string }
	var local, global []entry
	tabs := false
	for _, b := range a.d.Keys.Bindings(ctx) {
		if strings.HasPrefix(b.Action, "tab_") {
			tabs = true
			continue
		}
		if !a.offered(b) {
			continue
		}
		e := entry{keymap.Display(b.Key), b.Desc}
		if b.Context == keymap.Global {
			global = append(global, e)
		} else {
			local = append(local, e)
		}
	}
	if tabs {
		global = append(global, entry{"1-9", "go to tab"})
	}
	byDesc := func(es []entry) { sort.SliceStable(es, func(i, j int) bool { return es[i].desc < es[j].desc }) }
	byDesc(local)
	byDesc(global)
	colW := 0
	for _, e := range append(append([]entry{}, local...), global...) {
		colW = max(colW, width(keyGlyph(e.key))+1+width(e.desc)+3)
	}
	colW = clamp(colW, 24, 40)
	cols := max(1, w/colW)
	maxRows := max(4, a.h/4)
	layout := func(es []entry, title string) []string {
		if len(es) == 0 {
			return nil
		}
		rows := (len(es) + cols - 1) / cols
		if rows > maxRows {
			rows = maxRows
		}
		out := []string{a.th.Popup.Render(fit(" "+a.th.Section.Render(title), w))}
		shown := 0
		for r := 0; r < rows; r++ {
			var sb strings.Builder
			for c := 0; c < cols; c++ {
				i := c*rows + r
				if i < len(es) {
					e := es[i]
					sb.WriteString(" " + a.th.chip(e.key) + strings.Repeat(" ", max(1, 11-width(keyGlyph(e.key)))) + fit(e.desc, colW-13) + " ")
					shown++
				}
			}
			out = append(out, a.th.Popup.Render(fit(sb.String(), w)))
		}
		if shown < len(es) {
			out = append(out, a.th.Popup.Render(fit(a.th.Dim.Render(fmt.Sprintf("  … %d more: %s lists them all", len(es)-shown, orDefault(boundKey(a.d.Keys, ctx, "help"), "the help"))), w)))
		}
		return out
	}
	title := strings.ToUpper(ctx[:1]) + ctx[1:]
	pre := keymap.Display(a.d.Keys.Prefix)
	out := []string{
		a.th.Popup.Render(a.th.Border.Render(strings.Repeat("─", w))),
		a.th.Popup.Render(fit(a.th.Prefix.Render(" "+pre+" … ")+a.th.Popup.Bold(true).Render(" press a key")+a.th.on(a.th.Popup, a.th.Dim).Render("   Esc cancels  ·  "+pre+" again sends it literally"), w)),
	}
	out = append(out, layout(local, title)...)
	out = append(out, layout(global, "Global")...)
	return out
}

// topBar is the first line: the wordmark, then where you are (connection ▸ database ▸ tab)
// with the connection's badges, and the workspace state on the right.
func (a *App) topBar() string {
	bar := a.th.StatusBar
	l, right := a.topParts(a.w)
	if a.zen() && a.toast != "" && !a.inPanel() { // zen has no status line: the toast takes the top bar's right side
		l, _ = a.topParts(0)
		right = a.toastView(bar)
	}
	if right != "" {
		right += bar.Render(" ")
	}
	gap := a.w - width(l) - width(right)
	if gap < 1 {
		return bar.Render(fit(l+bar.Render(" ")+right, a.w))
	}
	return l + bar.Render(strings.Repeat(" ", gap)) + right
}

// topParts are the two sides of the first line, shortened to W cells together (0 = any width).
func (a *App) topParts(W int) (l, right string) {
	if w := a.ws(); w != nil {
		return w.crumbs(a.th, W)
	}
	return a.th.TabActive.Render(" ▣ manydb ") + a.th.StatusBar.Render(" "+plural(len(a.d.Conns), "connection")), ""
}

// statusLine is the last line: the prefix badge and the table context on the left, the keys
// for the focused pane (or the latest toast) on the right.
func (a *App) statusLine() string {
	l, w := a.statusLeft(), a.ws()
	if a.toast != "" && !a.statusFits(a.toast) && !a.inPanel() && !a.machine.Pending() { // the message needs the whole line
		l = ""
	}
	if width(l) > a.w {
		l = fit(l, a.w)
	}
	return a.statusRight(l, w)
}

// statusLeft is the prefix badge or the focused pane, then the table context.
func (a *App) statusLeft() string {
	var l string
	w := a.ws()
	switch {
	case a.machine.Pending():
		l = a.th.Prefix.Render(" PREFIX ")
	case w != nil && w.focusLabel() != "": // which pane has the keys, named like an editor's mode
		l = a.th.TabActive.Render(" " + w.focusLabel() + " ")
	}
	if w != nil {
		if c := w.statusContext(); c != "" {
			l += a.th.on(a.th.StatusBar, a.th.Dim).Render(" " + c + " ")
		}
	}
	return l
}

func (a *App) statusRight(l string, w *Workspace) string {
	var right string
	switch {
	case a.toast != "" && !a.inPanel():
		right = a.toastView(a.th.Notice)
	default:
		// hints give way to the context: drop pairs from the end until both fit (help stays)
		pairs, own := a.contextHintPairs(), len(a.d.Cfg.General.Hints) > 0
		if w != nil && !own {
			pairs = a.withFillers(dropShown(pairs, w.focusHint), w.focusHint)
		}
		for {
			right = a.th.StatusBar.Render(" " + a.renderHints(pairs) + " ")
			if len(pairs) <= 2 || a.w-width(l)-width(right) >= 0 {
				break
			}
			if own { // [general] hints: no help pair to keep, drop from the end
				pairs = pairs[:len(pairs)-2]
				continue
			}
			pairs = append(pairs[:len(pairs)-4], pairs[len(pairs)-2:]...)
		}
	}
	gap := a.w - width(l) - width(right)
	if gap < 0 {
		right = fit(right, max(0, a.w-width(l)))
		gap = 0
	}
	return l + a.th.StatusBar.Render(strings.Repeat(" ", gap)) + right
}

// contextHints are the three or four most useful keys for the focused pane, shown on the right of
// the status line so the next step is always visible.
// contextHintPairs are key/label pairs for the focused pane; the last pair is always help.
func (a *App) contextHintPairs() []string {
	if p := a.configuredHints(); p != nil {
		return p
	}
	k := func(action string) string { return boundKey(a.d.Keys, a.context(), action) } // "" = no key: renderHints leaves it out
	if w := a.ws(); w != nil && w.consoleFocused() && w.con.searching {
		return append(slices.Clone(consoleFindKeys), k("help"), "help")
	}
	var pairs []string
	switch a.context() {
	case keymap.Grid:
		pairs = []string{"↵", "edit", k("commit"), "commit", k("filters"), "filter", k("new_query_tab"), "sql"}
	case keymap.Editor: // run, run all and the limit sit on the run bar under the editor
		pairs = []string{k("find"), "find", k("toggle_comment"), "comment", k("complete"), "complete", k("cancel_query"), "cancel"}
	case keymap.Results: // the frame names Enter (edit or quick look) and the result tabs
		pairs = []string{k("copy_rows"), "copy", k("find"), "search", k("chart"), "chart", "Esc", "editor"}
		if q := queryOf(a.ws().tab()); q != nil {
			switch rv := q.curResult(); {
			case rv == nil:
			case rv.msgView && rv.hasRows:
				pairs = []string{"m", "rows", "s", "save as text", "Esc", "editor"}
			case rv.isText():
				pairs = []string{"Esc", "editor"}
			case rv.chart:
				pairs = []string{k("chart"), "rows", "Esc", "editor"}
			case rv.grid != nil && rv.grid.Editing():
				pairs = slices.Clone(cellEditKeys)
			}
		}
	case keymap.Sidebar:
		pairs = []string{"↵", "open", "/", "find", "m", "menu", k("new_query_tab"), "sql"}
		if a.ws().sb.searching {
			pairs = slices.Clone(searchKeys)
		}
	case keymap.FilterBar:
		pairs = []string{"↵", "apply", "Tab", "field", "Esc", "hide"}
	case keymap.Structure:
		pairs = []string{"↵", "edit", k("add_row"), "add", k("commit"), "commit"}
	default:
		if a.ws() == nil {
			pairs = []string{"↵", "connect", "n", "new"}
			if len(a.d.Conns) == 0 {
				pairs = []string{"↵", "new"}
			}
			if a.welcome.searching {
				pairs = slices.Clone(searchKeys)
			}
		}
	}
	if w := a.ws(); w != nil { // T-P3-14: a read-only view edits nothing; the assistant runs nothing
		switch t := w.tab().(type) {
		case *tableTab:
			g, enter := t.hintGrid(), t.enterDoes()
			switch ctx := a.context(); {
			case ctx != keymap.Grid && ctx != keymap.Structure:
			case g != nil && g.Editing():
				pairs = slices.Clone(cellEditKeys)
			case ctx == keymap.Grid && !t.editable():
				pairs = []string{keyIf("↵", enter), enter, k("filters"), "filter", k("new_query_tab"), "sql"}
			case ctx == keymap.Structure && t.noDesign():
				pairs = []string{k("new_query_tab"), "sql"}
			case enter == "":
				pairs = pairs[2:]
			default:
				pairs[1] = enter
			}
			if a.context() == keymap.Global {
				pairs = t.viewKeys()
			}
		case *builderTab:
			if a.context() == keymap.Editor { // run is on the line above the SQL
				pairs = []string{k("set_limit"), "limit", k("toggle_results"), "results", k("cancel_query"), "cancel"}
			}
		case *assistantTab:
			if a.context() == keymap.Editor {
				pairs = []string{"↵", "send"}
			}
		}
	}
	return append(pairs, k("help"), "help")
}

// withFillers tops up a status line that the focused frame's hints left with only help: the keys that
// work from anywhere (find anything, a new SQL editor), unless the frame already shows them.
func (a *App) withFillers(pairs []string, shown string) []string {
	if len(pairs) > 2 {
		return pairs
	}
	var fill []string
	for _, f := range [][2]string{{"open_anything", "find anything"}, {"new_query_tab", "sql"}} {
		if k := boundKey(a.d.Keys, keymap.Global, f[0]); k != "" {
			fill = append(fill, k, f[1])
		}
	}
	fill = dropShown(append(fill, "", ""), shown) // dropShown keeps the last pair, so a blank one goes last
	return append(fill[:len(fill)-2], pairs...)
}

func (a *App) renderHints(pairs []string) string {
	bar, label := a.th.StatusBar, a.th.on(a.th.StatusBar, a.th.Dim)
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i] == "" {
			continue
		}
		parts = append(parts, a.th.chip(pairs[i])+label.Render(" "+pairs[i+1]))
	}
	return strings.Join(parts, bar.Render("  "))
}
