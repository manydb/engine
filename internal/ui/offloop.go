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
	"runtime/debug"
	"slices"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/crashlog"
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
		moved := a.followConns(after)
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

func (a *App) renamed(from, to string) {
	for _, w := range a.wss {
		if w.conn.Name == from {
			w.conn.Name = to
		}
	}
}

// followConns makes the open workspaces follow the list of connections, which was was and is a.d.Conns now: another program
// may have renamed one. A workspace whose connection was deleted, or leads elsewhere now, gets a name no connection has
// (as a session of the browser does): what it stores from here on is not for the connection that has its name now. said
// tells of the ones that stay open.
func (a *App) followConns(was []config.Connection) (said func() tea.Cmd) {
	if from, to := store.Renamed(was, a.d.Conns); to != "" {
		a.renamed(from, to)
	}
	edited := ""
	for _, w := range a.wss {
		c, ok := a.connByName(w.conn.Name)
		if w.saved == nil || ok && config.OpensLike(*w.saved, c) {
			continue
		}
		w.saveTabs() // what is in them so far was written for the connection of that name
		if name := w.conn.Name; ok {
			edited = name
		} else {
			w.left = name
		}
		w.conn.Name, w.saved = store.Aside(w.conn.Name), nil
	}
	return func() tea.Cmd {
		if edited == "" {
			return nil
		}
		return a.say("saved %s; its open workspace stays on the place before, under a name of its own: connect again for the new one", edited)
	}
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
