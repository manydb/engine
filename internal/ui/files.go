// files.go: Files: opening a SQL file or a recent file, the SQL viewer, importing a file, saving history.

package ui

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/board"
	"manydb/internal/db"
	"manydb/internal/store"
)

func (s *sidebar) saveHistory() tea.Cmd {
	conn := s.w.conn.Name
	s.w.a.push(newForm("Save history as", []formField{
		{Key: "format", Label: "Format", Kind: fChoice, Options: []string{"csv", "json"}, Value: "csv"},
		{Key: "path", Label: "File", Kind: fText, Value: "history.csv"},
	}, func(v map[string]string) tea.Cmd {
		path, hist, n := strings.TrimSpace(v["path"]), s.w.a.d.Hist, 0
		return s.w.a.ifFree(func() tea.Cmd {
			return s.w.a.offWrite(path, path, func() error {
				all, err := hist.List(conn, "", 0)
				if err != nil {
					return err
				}
				n = len(all)
				return writeAtomic(path, func(f io.Writer) error { return store.ExportHistory(f, all, v["format"]) })
			}, func(err error) tea.Cmd {
				if err != nil {
					return s.w.a.fail(err)
				}
				return s.w.a.did("saved %s to %s", plural(n, "entry"), path)
			})
		}, path)
	}))
	return nil
}

// importFile is i: import a .sql file as a saved query, or a history file on the history tab.
func (s *sidebar) importFile() tea.Cmd {
	switch s.tab {
	case 1:
		s.w.a.push(newForm("Import a .sql file as a saved query", []formField{{Key: "path", Label: "File", Kind: fText}}, func(v map[string]string) tea.Cmd {
			var q store.Query
			return s.w.a.offLoop("", func() (err error) {
				q, err = store.ImportSQLFile(strings.TrimSpace(v["path"]))
				return err
			}, func(err error) tea.Cmd {
				if err != nil {
					return s.w.a.fail(err)
				}
				return s.w.a.ifNoQuery("", q.Name, func() tea.Cmd {
					return s.w.a.queriesDo("the saved query "+q.Name, func() error {
						_, err := s.w.a.d.Queries.Save("", q.Name, q.Keywords, q.SQL)
						return err
					}, func(err error) tea.Cmd {
						if err != nil {
							return s.w.a.fail(err)
						}
						return s.w.a.did("imported %s", q.Name)
					})
				})
			})
		}))
	case 2:
		s.w.a.push(newForm("Import history", []formField{{Key: "path", Label: "File (csv or json)", Kind: fText}}, func(v map[string]string) tea.Cmd {
			path := strings.TrimSpace(v["path"])
			// the file is opened and parsed in the job, off the UI loop; a failure or a cancel still
			// refreshes the list and says how far it got
			w, conn, total, written := s.w, s.w.conn.Name, 0, 0
			return w.job("import history", func(ctx context.Context, _ db.Session, report func(func() tea.Cmd)) error {
				defer func() { report(s.readHistory) }()
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				es, err := store.ImportHistory(f)
				if err != nil {
					return err
				}
				total = len(es)
				for lo := 0; lo < len(es); lo += 500 {
					if err := ctx.Err(); err != nil {
						return fmt.Errorf("stopped after %d of %d entries: %w", written, total, err)
					}
					n, err := w.a.d.Hist.AppendAll(conn, es[lo:min(lo+500, len(es))])
					written += n
					if err != nil {
						return fmt.Errorf("imported %d of %d entries, then: %w", written, total, err)
					}
					wr := written
					report(func() tea.Cmd {
						return w.a.say("importing history… %d of %d read, %d new", min(lo+500, total), total, wr)
					})
				}
				return nil
			}, func() (string, tea.Cmd) {
				return "imported " + plural(written, "new entry") + fmt.Sprintf(" (%d in the file)", total), nil
			})
		}))
	}
	return nil
}

// openFile is f on the queries tab: a .sql file straight into an editor tab, not saved anywhere.
func (s *sidebar) openFile() tea.Cmd {
	if s.tab != 1 {
		return nil
	}
	s.w.a.push(newForm("Open a file in a tab", []formField{{Key: "path", Label: "File", Kind: fText}}, func(v map[string]string) tea.Cmd {
		path := strings.TrimSpace(v["path"])
		return s.w.a.readSQL(path, func(text, _ string) tea.Cmd {
			if s.w.closed {
				return nil
			}
			return s.w.newQueryTab(text)
		})
	}))
	return nil
}

// addSharedDirs lists the [queries] shared_dirs beside the main folder.
func (a *App) addSharedDirs() {
	for _, d := range a.d.Cfg.Queries.SharedDirs {
		d = os.ExpandEnv(d)
		if strings.HasPrefix(d, "~/") {
			if h, err := os.UserHomeDir(); err == nil {
				d = filepath.Join(h, d[2:])
			}
		}
		a.d.Queries.AddDir(d)
	}
	board.SetSharedDirs(a.d.Queries.SharedDirs())
}

// maxSQLFile caps what open_file reads into an editor.
const maxSQLFile = 8 << 20

func (a *App) openFile() tea.Cmd {
	a.push(newForm("Open a SQL file", []formField{{Key: "path", Label: "File", Kind: fText}}, func(v map[string]string) tea.Cmd {
		return a.openSQLFile(homePath(strings.TrimSpace(v["path"])))
	}))
	return nil
}

func (a *App) openRecent() tea.Cmd {
	var items []pickItem
	for _, f := range a.d.State.RecentFiles() {
		if !filepath.IsAbs(f) { // the web only knows base names: opening one here would hit the working directory
			continue
		}
		items = append(items, pickItem{Label: filepath.Base(f), Detail: f, Value: f})
	}
	a.push(&pickerDlg{title: "Recent files", filter: true, items: items, empty: "no files opened yet", onPick: func(it pickItem, _ bool) tea.Cmd {
		return a.openSQLFile(it.Value.(string))
	}})
	return nil
}

// readSQL reads the file at path, off the UI loop, and hands its text and its bytes to use.
func (a *App) readSQL(path string, use func(text, raw string) tea.Cmd) tea.Cmd {
	var b []byte
	var text string
	return a.offLoop("", func() error {
		st, err := os.Stat(path)
		switch {
		case err != nil:
			return err
		case st.IsDir():
			return fmt.Errorf("%s is a folder", path)
		case st.Size() > maxSQLFile:
			return fmt.Errorf("%s is %d MB: files over %d MB are not opened", path, st.Size()>>20, maxSQLFile>>20)
		}
		if b, err = os.ReadFile(path); err != nil {
			return err
		}
		text, err = store.SQLText(path, b)
		return err
	}, func(err error) tea.Cmd {
		if err != nil {
			return a.fail(err)
		}
		return use(text, string(b))
	})
}

// openSQLFile reads path: inside a workspace into a new editor tab, on the welcome screen into the read-only viewer.
func (a *App) openSQLFile(path string) tea.Cmd {
	w := a.ws()
	return a.readSQL(path, func(text, raw string) tea.Cmd {
		var warn tea.Cmd
		if err := a.d.State.AddRecentFile(path, a.d.Cfg.General.RecentFiles); err != nil {
			warn = a.fail(fmt.Errorf("could not add %s to recent files: %w", filepath.Base(path), err))
		}
		switch {
		case w == nil:
			a.viewSQL(path, text)
			return warn
		case w.closed:
			return a.say("%s was not opened: its connection is closed", path)
		}
		cmd := tea.Batch(w.newQueryTab(text), warn)
		if t, ok := w.tab().(*queryTab); ok {
			t.name, t.file, t.fileText, t.fileEd = filepath.Base(path), path, t.ed.Text(), t.ed
			t.fileRaw.Store(&raw)
		}
		return cmd
	})
}

// viewSQL is the connectionless viewer: the file highlighted, read-only, scrollable.
// shortcut: an overlay rather than a tab (the welcome screen has no tabs); connect and open the file there to edit or run it.
func (a *App) viewSQL(path, text string) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	kinds := lexLines("postgres", lines)
	d := &paneDlg{title: "SQL viewer · " + filepath.Base(path) + " (read-only)", hint: "↑↓ PgUp/PgDn: scroll   c: copy   Esc: close"}
	d.lines = func(th Theme, W int) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = th.Dim.Render(padLeft(fmt.Sprint(i+1), 4)+" ") + highlight(th, l, kinds[i])
		}
		return out
	}
	d.keys = map[string]func() tea.Cmd{"c": func() tea.Cmd { return a.copyText(text, "the file") }}
	a.push(d)
}
