// offloop.go: Work that can wait (a file on a slow disk or a network folder, the keychain, closing a connection) off the
// UI loop: the keys go on meanwhile.
//
// What stays on the loop is manydb's own small files on the local disk: state.json, the history, connections.toml and
// config.toml.

package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/crashlog"
	"manydb/internal/guard"
	"manydb/internal/safemode"
	"manydb/internal/store"
)

// offLoop runs work off the UI loop, then done on it. Work with the same key ("" = none) runs in the order it was asked
// for, so of two saves of one file the later one wins. It starts at once, and quitting waits for it like for a
// statement (settle).
func (a *App) offLoop(key string, work func() error, done func(error) tea.Cmd) tea.Cmd {
	res, began := make(chan error, 1), time.Now()
	a.behind(key, func() { res <- safely(work) })
	return liveCmd(func() func() tea.Cmd {
		err := <-res
		return func() tea.Cmd { return a.lateDialog(began, func() tea.Cmd { return done(err) }) }
	})
}

// safely is work with a panic as its error: on a goroutine it would end the program and leave the terminal as it is.
func safely(work func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
			if crashlog.Save(r, debug.Stack()) == nil {
				err = fmt.Errorf("%w (see %s)", err, crashlog.Path())
			}
		}
	}()
	return work()
}

// writes are the changes of files and other stores on their way, by the names the user knows them by.
type writes struct {
	mu  sync.Mutex
	all []*write
}

type write struct {
	what string
	err  error // why it failed; it goes once that was shown
}

func (ws *writes) add(what string) *write {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	w := &write{what: what}
	ws.all = append(ws.all, w)
	return w
}

func (ws *writes) end(w *write, err error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if w.err = err; err == nil {
		ws.all = slices.DeleteFunc(ws.all, func(x *write) bool { return x == w })
	}
}

// pending names what is still being written.
func (ws *writes) pending() (out []string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	for _, w := range ws.all {
		if w.err == nil && !slices.Contains(out, w.what) {
			out = append(out, w.what)
		}
	}
	return out
}

// lost is what was not written when the program ends, one line each.
func (ws *writes) lost() (out []string) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	for _, w := range ws.all {
		why := "it took too long"
		if w.err != nil {
			why = w.err.Error()
		}
		out = append(out, "not saved: "+w.what+": "+why)
	}
	return out
}

// offWrite is offLoop for work that saves what: quitting asks while it is on its way, and says so when it was lost.
func (a *App) offWrite(key, what string, work func() error, done func(error) tea.Cmd) tea.Cmd {
	w := a.writes.add(what)
	return a.offLoop(key, func() error {
		err := safely(work)
		a.writes.end(w, err)
		return err
	}, func(err error) tea.Cmd {
		a.writes.end(w, nil)
		return done(err)
	})
}

// behind is offLoop for work whose end interests nobody.
func (a *App) behind(key string, work func()) {
	end := a.working()
	var before, mine chan struct{}
	if key != "" {
		if a.queues == nil {
			a.queues = map[string]chan struct{}{}
		}
		before, mine = a.queues[key], make(chan struct{})
		a.queues[key] = mine
	}
	go func() {
		defer end()
		if mine != nil {
			defer close(mine)
		}
		if before != nil {
			<-before
		}
		safely(func() error { work(); return nil })
	}()
}

// shut closes a session off the UI loop: some drivers wait for the server, or for a statement that still runs.
func (a *App) shut(s interface{ Close() }) { a.behind("", s.Close) }

// ---- saved queries ----------------------------------------------------------------------

// queriesAge is how old the kept list of saved queries may be while someone types.
const queriesAge = 2 * time.Second

// readQueries reads the saved queries again, for completion and every sidebar.
func (a *App) readQueries() tea.Cmd { return a.queriesDo("", nil, nil) }

// staleQueries is readQueries when the list is older than queriesAge and is not being read already.
func (a *App) staleQueries() tea.Cmd {
	if a.queriesBusy > 0 || time.Since(a.queriesAt) < queriesAge {
		return nil
	}
	return a.readQueries()
}

// queriesDo changes what of the saved queries with work (nil: nothing), reads the list again and then runs done.
func (a *App) queriesDo(what string, work func() error, done func(error) tea.Cmd) tea.Cmd {
	var qs []store.Query
	a.queriesBusy++
	run := func(work func() error, done func(error) tea.Cmd) tea.Cmd {
		if what == "" {
			return a.offLoop("queries", work, done)
		}
		return a.offWrite("queries", what, work, done)
	}
	return run(func() error {
		var err error
		if work != nil {
			err = work()
		}
		qs, _ = a.d.Queries.List()
		return err
	}, func(err error) tea.Cmd {
		a.queriesBusy--
		a.queries, a.queriesAt = qs, time.Now()
		for _, w := range a.wss {
			w.sb.queries = qs
		}
		if done == nil {
			return nil
		}
		return done(err)
	})
}

// saveQuery saves sql as a saved query and says so; then gets it first.
func (a *App) saveQuery(folder, name string, kws []string, sql string, then func(store.Query) tea.Cmd) tea.Cmd {
	var q store.Query
	return a.queriesDo("the saved query "+name, func() (err error) {
		q, err = a.d.Queries.Save(folder, name, kws, sql)
		return err
	}, func(err error) tea.Cmd {
		if err != nil {
			return a.fail(err)
		}
		said := a.did("saved %s", q.Name)
		if then != nil {
			return tea.Batch(said, then(q))
		}
		return said
	})
}

// readHistory reads the history list of the sidebar again, and searches it again for the text of the filter.
// Until the answer is there the list stays as it is.
func (s *sidebar) readHistory() tea.Cmd {
	s.histOld = s.histBusy // read again after the one that is on its way
	if s.histBusy {
		return nil
	}
	s.histBusy = true
	var es []store.HistoryEntry
	hist, conn := s.w.a.d.Hist, s.w.conn.Name
	return s.w.a.offLoop("history", func() error { es, _ = hist.List(conn, "", histLimit+1); return nil }, func(error) tea.Cmd {
		id, moved := s.selectedID(), s.sel > 0
		s.hist, s.histMore, s.histBusy = es[:min(len(es), histLimit)], len(es) > histLimit, false
		if s.tab == 2 && moved { // as readPast: the cursor stays on its entry, or on the newest one
			s.selectID(id)
		}
		if s.tab != 2 || s.past == nil {
			return nil
		}
		s.past.text = "" // its answer is out of date
		return s.findInHistory()
	})
}

// followHistory reads the list again where the History tab is open and something ran since, once for all that one message added.
func (a *App) followHistory() tea.Cmd {
	var cmds []tea.Cmd
	for _, w := range a.wss {
		if w.sb.tab == 2 && w.sb.histOld && !w.sb.histBusy {
			cmds = append(cmds, w.sb.readHistory())
		}
	}
	return tea.Batch(cmds...)
}

// ---- connections ------------------------------------------------------------------------

var errConnsBusy = errors.New("the connections are still being saved; try again")

// connsIdle keeps a form open that could not save the connections now.
func (a *App) connsIdle(map[string]string) error {
	if a.connsBusy {
		return errConnsBusy
	}
	return nil
}

// storeConns is saveConns for a change that may have to ask the keychain, which is another program and may ask the user:
// next becomes the list of connections once it is saved. first runs before that and can refuse.
func (a *App) storeConns(next []config.Connection, first func() error, done func(error) tea.Cmd) tea.Cmd {
	if a.connsBusy {
		return done(errConnsBusy)
	}
	a.connsBusy = true
	next = slices.Clone(next)
	path, before, after := a.d.ConnPath, slices.Clone(a.d.Conns), slices.Clone(next)
	return a.offWrite("", "the connections", func() error {
		if first != nil {
			if err := first(); err != nil {
				return err
			}
		}
		if err := config.StashSecrets(next); err != nil {
			return err
		}
		var err error
		next, err = writeConns(path, next)
		return err
	}, func(err error) tea.Cmd {
		a.connsBusy = false
		if err != nil {
			return done(err)
		}
		a.d.Conns = next
		kept := a.listChanged(before, after)
		moved := a.followConns(after, false)
		return tea.Batch(done(nil), kept, moved())
	})
}

// listChanged makes what is stored per connection, and the open workspaces, follow a saved change of the list.
func (a *App) listChanged(before, after []config.Connection) tea.Cmd {
	chats := a.d.Chats
	if chats == nil {
		chats = store.DefaultChats()
	}
	err := store.Kept{State: a.d.State, Hist: a.d.Hist, Chats: chats, Config: a.cfgPath(), Data: config.DataDir()}.ListChanged(before, after)
	if from, to := store.Renamed(before, after); to != "" {
		if a.sched != nil {
			a.sched.Renamed(from, to)
		}
		a.renamed(from, to)
	}
	if err != nil {
		return a.fail(err)
	}
	return nil
}

// renamed gives the open workspaces of the connection from its new name. The log of the state has it too, unless it could not
// be written.
func (a *App) renamed(from, to string) {
	for _, w := range a.wss {
		w.nameNow()
		if w.conn.Name == from {
			w.conn.Name = to
		}
	}
}

// nameNow brings the name of the workspace's connection up to date with what this or another program renamed. A name that a
// new connection has taken since is not followed there: what the old one had was put aside, and so is the workspace.
func (w *Workspace) nameNow() {
	w.conn.Name, w.renames = w.a.d.State.NameNow(w.conn.Name, w.renames)
}

// followConns makes the open workspaces follow the list of connections, which was was and is a.d.Conns now: this or another
// program (outside) may have renamed, changed or deleted one. A workspace whose connection was deleted, or leads elsewhere now,
// gets a name no connection has (as a session of the browser does): what it stores from here on is not for the connection that
// has its name now. The others take over a stricter safe mode, read_only and masks. said tells of what changed in them.
func (a *App) followConns(was []config.Connection, outside bool) (said func() tea.Cmd) {
	from, to := store.Renamed(was, a.d.Conns)
	var news []string
	for _, w := range a.wss {
		if w.saved == nil {
			continue
		}
		had := w.conn.Name
		w.nameNow()
		c, ok := a.connByName(w.conn.Name)
		if to, renamed := a.connByName(to); !ok && renamed && w.conn.Name == from && config.SamePlace(*w.saved, to) { // by hand, in the file: no log has it
			w.conn.Name, c, ok = to.Name, to, true
		}
		if ok && config.SamePlace(*w.saved, c) {
			if outside && w.conn.Name != had {
				news = append(news, fmt.Sprintf("%s is called %s now", had, w.conn.Name))
			}
			if s := w.tighten(c); s != "" {
				news = append(news, fmt.Sprintf("%s was changed: %s", c.Name, s))
			}
			w.saved = &c
			continue
		}
		if ok || !outside {
			w.saveTabs() // what is in them so far was written for the connection of that name
		}
		switch {
		case ok:
			did := "saved " + had
			if outside {
				did = had + " was changed and leads elsewhere now"
			}
			news = append(news, did+"; its open workspace stays on the place before, under a name of its own: connect again for the new one")
		case outside:
			news = append(news, fmt.Sprintf("%s was deleted: its open workspace goes on under a name of its own, and what it stores is not kept for the connection", had))
		}
		if !ok {
			w.left = had
		}
		if w.saved = nil; ok || w.conn.Name == had {
			w.conn.Name = store.Aside(w.conn.Name)
		}
	}
	return func() tea.Cmd {
		cmd := a.reread()
		if len(news) == 0 {
			return cmd
		}
		slices.Sort(news)
		m := strings.Join(slices.Compact(news), "  ·  ")
		cmd = tea.Batch(cmd, a.say("%s", m))
		if outside { // the key that led here may have a message of its own
			a.trouble = m
		}
		return cmd
	}
}

// reread loads the tables again that were read before tighten changed the rules, except where edits wait.
func (a *App) reread() tea.Cmd {
	var cmds []tea.Cmd
	for _, w := range a.wss {
		if !w.reread {
			continue
		}
		w.reread = false
		for _, t := range w.tabs {
			if tt, ok := t.(*tableTab); ok && !tt.creating && !tt.keepsEdits() {
				cmds = append(cmds, tt.load())
			}
		}
	}
	return tea.Batch(cmds...)
}

// tighten takes over what the saved connection guards more strictly than the open workspace does, and says what. The other way
// round nothing changes: a workspace keeps what it was opened with.
func (w *Workspace) tighten(c config.Connection) string {
	var what []string
	lvl, _ := safemode.Parse(orDefault(c.SafeMode, w.a.d.Cfg.General.DefaultSafeMode))        // an unknown one is Safe Mode 2
	if s := safemode.Stricter(w.level, lvl); s != w.level && c.SafeMode != w.saved.SafeMode { // else it was lowered here, for this session only
		w.level, w.conn.SafeMode = s, string(s)
		what = append(what, "its workspace is on "+s.Label()+" now")
	}
	conn, masked := w.conn, 0
	conn.Mask = slices.Clone(conn.Mask)
	for _, m := range c.Mask {
		if !slices.Contains(conn.Mask, m) {
			conn.Mask = append(conn.Mask, m)
			masked++
		}
	}
	locked := c.ReadOnly && !conn.ReadOnly
	if conn.ReadOnly = conn.ReadOnly || c.ReadOnly; masked == 0 && !locked {
		return strings.Join(what, ", ")
	}
	if locked {
		what = append(what, "its workspace is read-only now")
	}
	if masked > 0 {
		what = append(what, plural(masked, "more mask")+" for its columns")
	}
	if sess, err := guard.Again(w.sess, conn); err == nil { // else the rules are not valid, and the list was not loaded
		o := *w.o
		o.Sess = sess
		w.o, w.sess, w.conn = &o, sess, conn
	}
	w.closeSide()
	if w.reread = true; masked > 0 { // rows on their way were read without the masks
		w.forget(nil)
	}
	for _, t := range w.tabs {
		if q := queryOf(t); q != nil {
			if q.pin != nil {
				if pin, err := guard.Again(q.pin, conn); err == nil {
					q.pin = pin
				}
			}
			if masked > 0 && !q.running && !q.pendingResults() {
				q.closeCursors()
				q.res, q.rc, q.focusResults = nil, 0, false
			}
		}
	}
	return strings.Join(what, ", ")
}

// setSaved changes a field of the connection the workspace was opened from, in the list and in connections.toml. kept is false
// when there is no such connection any more, because another program deleted it or made it lead elsewhere: nothing is written then.
func (w *Workspace) setSaved(set func(c *config.Connection)) (kept bool, err error) {
	name := w.conn.Name
	i := slices.IndexFunc(w.a.d.Conns, func(c config.Connection) bool { return c.Name == name })
	if w.saved == nil || i < 0 {
		return false, nil
	}
	if set(&w.a.d.Conns[i]); w.conn.Source != "" { // [[source]] files are read-only: for this session only
		return true, nil
	}
	if err := w.a.saveConns(); err != nil {
		return true, err
	}
	return w.saved != nil, nil // followConns has looked
}

// notSaved ends the message about a setting that setSaved did not keep.
const notSaved = " for this workspace only: its connection was deleted or leads elsewhere now, so nothing was saved"

// connFiles are the files the list of connections comes from: connections.toml, and the ones of the [[source]] folders.
func (a *App) connFiles() []string {
	files := []string{a.d.ConnPath}
	for _, c := range a.d.Conns {
		if c.Source != "" && !slices.Contains(files, c.Source) {
			files = append(files, c.Source)
		}
	}
	return files
}

// connSettles is how long a connection that is gone from the file may still turn up in the log of renames: another program
// writes the two one after the other.
var connSettles = time.Second

// lookAgain reads the connections again when another program changed them, before what the user does next goes by the old ones.
// shortcut: a new file in a [[source]] folder is found with the next change of the others.
func (a *App) lookAgain() tea.Cmd {
	again := a.reread()
	if a.d.ConnPath == "" || a.connsBusy || !a.inWS && len(a.overlays) > 0 { // a form that is open was filled from the list as it is
		return again
	}
	var stamp string
	var last time.Time
	for _, f := range a.connFiles() {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		stamp += fmt.Sprintf("%s|%d|%d;", f, st.ModTime().UnixNano(), st.Size())
		if st.ModTime().After(last) {
			last = st.ModTime()
		}
	}
	if stamp == a.connStamp || stamp == "" {
		return again
	}
	if names, err := config.StoredNames(a.d.ConnPath); err == nil && time.Since(last) < connSettles {
		for _, w := range a.wss {
			name, _ := a.d.State.NameNow(w.conn.Name, w.renames)
			if w.saved != nil && w.saved.Source == "" && name != a.d.Typed && name == w.conn.Name && !slices.Contains(names, name) {
				return again // see connSettles; the next key looks again
			}
		}
	}
	cs, err := config.LoadAllConnections(a.d.ConnPath, a.d.Cfg.Sources)
	if err != nil {
		a.connStamp = stamp
		return a.fail(fmt.Errorf("the connections were changed and cannot be read, so the list stays as it was: %w", err))
	}
	if there := func(c config.Connection) bool { return c.Name == a.d.Typed }; slices.ContainsFunc(cs, there) {
		a.d.Typed = "" // saved since
	} else if i := slices.IndexFunc(a.d.Conns, there); i >= 0 {
		cs = append(cs, a.d.Conns[i])
	}
	was := a.d.Conns
	a.connStamp, a.d.Conns = stamp, cs
	if from, to := store.Renamed(was, cs); to != "" && a.sched != nil {
		a.sched.Renamed(from, to)
	}
	return a.followConns(was, true)()
}

// closeLeft closes the workspaces that the deleted connections names left open, but not one that began to send something
// while the list was saved.
func (a *App) closeLeft(names []string) {
	var open []*Workspace
	for _, w := range a.wss {
		if slices.Contains(names, w.left) && !w.applying && w.jobCancel == nil && w.unsent() == "" {
			w.close()
			continue
		}
		w.left = ""
		open = append(open, w)
	}
	if len(open) != len(a.wss) {
		a.wss, a.active = open, 0
		a.inWS = a.inWS && len(open) > 0
	}
}

// saveFile fills the file at path off the UI loop and says so with said once it is there.
func (a *App) saveFile(path string, fill func(io.Writer) error, said string) tea.Cmd {
	return a.offWrite(path, path, func() error { return writeAtomic(path, fill) }, func(err error) tea.Cmd {
		if err != nil {
			return a.fail(err)
		}
		return a.did("%s", said)
	})
}

// textOf is the filler of a file that holds s.
func textOf(s string) func(io.Writer) error {
	return func(w io.Writer) error { _, err := io.WriteString(w, s); return err }
}
