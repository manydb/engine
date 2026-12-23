// offloop.go: Work that can wait (a file on a slow disk or a network folder, the keychain, closing a connection) off the
// UI loop: the keys go on meanwhile.
//
// What stays on the loop is manydb's own small files on the local disk: state.json, the history, connections.toml and
// config.toml.

package ui

import (
	"errors"
	"io"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/store"
)

// offLoop runs work off the UI loop, then done on it. Work with the same key ("" = none) runs in the order it was asked
// for, so of two saves of one file the later one wins. It starts at once, and quitting waits for it like for a
// statement (settle).
func (a *App) offLoop(key string, work func() error, done func(error) tea.Cmd) tea.Cmd {
	res := make(chan error, 1)
	a.offWork.Add(1)
	a.behind(key, func() { defer a.offWork.Add(-1); res <- work() })
	return liveCmd(func() func() tea.Cmd {
		err := <-res
		return func() tea.Cmd { return done(err) }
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
		work()
	}()
}

// shut closes a session off the UI loop: some drivers wait for the server, or for a statement that still runs.
func (a *App) shut(s interface{ Close() }) { a.behind("", s.Close) }

// ---- saved queries ----------------------------------------------------------------------

// queriesAge is how old the kept list of saved queries may be while someone types.
const queriesAge = 2 * time.Second

// readQueries reads the saved queries again, for completion and every sidebar.
func (a *App) readQueries() tea.Cmd { return a.queriesDo(nil, nil) }

// staleQueries is readQueries when the list is older than queriesAge and is not being read already.
func (a *App) staleQueries() tea.Cmd {
	if a.queriesBusy > 0 || time.Since(a.queriesAt) < queriesAge {
		return nil
	}
	return a.readQueries()
}

// queriesDo changes the saved queries with work, reads the list again and then runs done.
func (a *App) queriesDo(work func() error, done func(error) tea.Cmd) tea.Cmd {
	var qs []store.Query
	a.queriesBusy++
	return a.offLoop("queries", func() error {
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
func (a *App) saveQuery(folder, name string, kws []string, sql string, then func(store.Query)) tea.Cmd {
	var q store.Query
	return a.queriesDo(func() (err error) {
		q, err = a.d.Queries.Save(folder, name, kws, sql)
		return err
	}, func(err error) tea.Cmd {
		if err != nil {
			return a.fail(err)
		}
		if then != nil {
			then(q)
		}
		return a.say("saved %s", q.Name)
	})
}

// readHistory reads the history list of the sidebar again.
func (s *sidebar) readHistory() tea.Cmd {
	var es []store.HistoryEntry
	hist, conn := s.w.a.d.Hist, s.w.conn.Name
	return s.w.a.offLoop("history", func() error { es, _ = hist.List(conn, "", 500); return nil }, func(error) tea.Cmd {
		s.hist = es
		return nil
	})
}

// ---- connections ------------------------------------------------------------------------

var errConnsBusy = errors.New("the connections are still being saved; try again")

// storeConns is saveConns for a change that may have to ask the keychain, which is another program and may ask the user:
// next becomes the list of connections once it is saved. first runs before that and can refuse.
func (a *App) storeConns(next []config.Connection, first func() error, done func(error) tea.Cmd) tea.Cmd {
	if a.connsBusy {
		return done(errConnsBusy)
	}
	a.connsBusy = true
	next = slices.Clone(next)
	path := a.d.ConnPath
	return a.offLoop("", func() error {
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
		if err == nil {
			a.d.Conns = next
		}
		return done(err)
	})
}

// saveFile fills the file at path off the UI loop and says so with said once it is there.
func (a *App) saveFile(path string, fill func(io.Writer) error, said string) tea.Cmd {
	return a.offLoop(path, func() error { return writeAtomic(path, fill) }, func(err error) tea.Cmd {
		if err != nil {
			return a.fail(err)
		}
		return a.say("%s", said)
	})
}

// textOf is the filler of a file that holds s.
func textOf(s string) func(io.Writer) error {
	return func(w io.Writer) error { _, err := io.WriteString(w, s); return err }
}
