// slow_test.go: every screen on a server whose every answer takes three seconds. The clock is the one of a synctest
// bubble: it stands still while anything computes and goes on only when everything waits, so a key that made the UI loop
// wait for the server took three seconds, and one that did not took none.

package ui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/keymap"
)

const serverTakes = 3 * time.Second

// slowSession is fakeSession behind a slow network. What the drivers answer from memory (Caps, ServerInfo,
// CurrentDatabase, CurrentSchema, InTx) stays quick.
type slowSession struct {
	*fakeSession
	in       db.Session   // the fakeSession, or what it pinned
	searches atomic.Int64 // answered FindObjects
}

func slow(f *fakeSession, in db.Session) *slowSession { return &slowSession{fakeSession: f, in: in} }

// slowly answers with f's result after serverTakes, or with ctx's error when that ends first.
func slowly[T any](ctx context.Context, f func() (T, error)) (T, error) {
	select {
	case <-time.After(serverTakes):
		return f()
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

func slowErr(ctx context.Context, f func() error) error {
	_, err := slowly(ctx, func() (struct{}, error) { return struct{}{}, f() })
	return err
}

func (s *slowSession) CurrentDatabase() string { return s.in.CurrentDatabase() }
func (s *slowSession) InTx() bool              { return false }

func (s *slowSession) Ping(ctx context.Context) error {
	return slowErr(ctx, func() error { return s.in.Ping(ctx) })
}
func (s *slowSession) Close() error { time.Sleep(serverTakes); return s.in.Close() }
func (s *slowSession) Databases(ctx context.Context) ([]string, error) {
	return slowly(ctx, func() ([]string, error) { return s.in.Databases(ctx) })
}
func (s *slowSession) UseDatabase(ctx context.Context, n string) error {
	return slowErr(ctx, func() error { return s.in.UseDatabase(ctx, n) })
}
func (s *slowSession) SetSchema(ctx context.Context, n string) error {
	return slowErr(ctx, func() error { return s.fakeSession.SetSchema(ctx, n) })
}
func (s *slowSession) Schemas(ctx context.Context) ([]string, error) {
	return slowly(ctx, func() ([]string, error) { return s.in.Schemas(ctx) })
}
func (s *slowSession) Objects(ctx context.Context, sc string) ([]db.Object, error) {
	return slowly(ctx, func() ([]db.Object, error) { return s.in.Objects(ctx, sc) })
}
func (s *slowSession) Columns(ctx context.Context, r db.ObjRef) ([]db.Column, error) {
	return slowly(ctx, func() ([]db.Column, error) { return s.in.Columns(ctx, r) })
}
func (s *slowSession) Indexes(ctx context.Context, r db.ObjRef) ([]db.Index, error) {
	return slowly(ctx, func() ([]db.Index, error) { return s.in.Indexes(ctx, r) })
}
func (s *slowSession) Triggers(ctx context.Context, r db.ObjRef) ([]db.Trigger, error) {
	return slowly(ctx, func() ([]db.Trigger, error) { return s.in.Triggers(ctx, r) })
}
func (s *slowSession) ForeignKeys(ctx context.Context, r db.ObjRef) ([]db.ForeignKey, error) {
	return slowly(ctx, func() ([]db.ForeignKey, error) { return s.in.ForeignKeys(ctx, r) })
}
func (s *slowSession) DDL(ctx context.Context, r db.ObjRef) (string, error) {
	return slowly(ctx, func() (string, error) { return s.in.DDL(ctx, r) })
}
func (s *slowSession) Script(ctx context.Context, k db.ScriptKind, r db.ObjRef) (string, error) {
	return slowly(ctx, func() (string, error) { return s.in.Script(ctx, k, r) })
}
func (s *slowSession) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	return slowly(ctx, func() (*db.Result, error) { return s.in.Rows(ctx, q) })
}
func (s *slowSession) Count(ctx context.Context, q db.RowQuery, est bool) (db.Count, error) {
	return slowly(ctx, func() (db.Count, error) { return s.in.Count(ctx, q, est) })
}
func (s *slowSession) Exec(ctx context.Context, st string, n int) (*db.Result, error) {
	return slowly(ctx, func() (*db.Result, error) { return s.in.Exec(ctx, st, n) })
}
func (s *slowSession) Plan(ch []db.Change) ([]db.Statement, error) {
	time.Sleep(serverTakes)
	return s.in.Plan(ch)
}
func (s *slowSession) PlanAdmin(op db.AdminOp, r db.ObjRef, o map[string]string) ([]db.Statement, error) {
	time.Sleep(serverTakes)
	return s.in.PlanAdmin(op, r, o)
}
func (s *slowSession) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	time.Sleep(serverTakes)
	return s.in.PlanTable(old, new)
}
func (s *slowSession) Apply(ctx context.Context, st []db.Statement) error {
	return slowErr(ctx, func() error { return s.in.Apply(ctx, st) })
}
func (s *slowSession) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	return slowly(ctx, func() ([]db.ProcessInfo, error) { return s.fakeSession.Processes(ctx) })
}
func (s *slowSession) Kill(ctx context.Context, id string) error {
	return slowErr(ctx, func() error { return s.fakeSession.Kill(ctx, id) })
}
func (s *slowSession) Users(ctx context.Context) ([]db.User, error) {
	return slowly(ctx, func() ([]db.User, error) { return s.fakeSession.Users(ctx) })
}
func (s *slowSession) PlanUser(c db.UserChange) ([]db.Statement, error) {
	time.Sleep(serverTakes)
	return s.fakeSession.PlanUser(c)
}
func (s *slowSession) OneTable(ctx context.Context, _ string) bool {
	return slowErr(ctx, func() error { return nil }) == nil
}
func (s *slowSession) ObjectTotal(ctx context.Context) (int64, error) {
	return slowly(ctx, func() (int64, error) { return s.fakeSession.ObjectTotal(ctx) })
}
func (s *slowSession) FindObjects(ctx context.Context, text string, limit int) (db.FoundObjects, error) {
	return slowly(ctx, func() (db.FoundObjects, error) { s.searches.Add(1); return s.fakeSession.FindObjects(ctx, text, limit) })
}
func (s *slowSession) Pin(ctx context.Context) (db.Session, error) {
	return slowly(ctx, func() (db.Session, error) {
		p, err := s.fakeSession.Pin(ctx)
		return slow(s.fakeSession, p), err
	})
}

// slowUI drives the app like Bubble Tea does: commands run beside the loop, and what they answer goes back in.
type slowUI struct {
	t     *testing.T
	h     *harness
	msgs  chan tea.Msg
	doing string // for the report
	seen  map[string]bool
}

func newSlowUI(t *testing.T) *slowUI {
	h := newHarness(t, nil)
	h.a.d.NoTimers = true
	h.fake.usersOn = true
	h.fake.procs = []db.ProcessInfo{{ID: "7", User: "ann", Query: "select 1"}}
	h.a.d.Connect = func(ctx context.Context, c config.Connection) (*Opened, error) {
		return slowly(ctx, func() (*Opened, error) { return &Opened{Sess: slow(h.fake, h.fake), Password: "pw"}, nil })
	}
	return &slowUI{t: t, h: h, msgs: make(chan tea.Msg, 4096), seen: map[string]bool{}}
}

func (u *slowUI) launch(c tea.Cmd) {
	if c == nil {
		return
	}
	go func() {
		m := c()
		if b, ok := m.(tea.BatchMsg); ok {
			for _, x := range b {
				u.launch(x)
			}
			return
		}
		if m != nil {
			u.msgs <- m
		}
	}()
}

// loop is one turn of the UI loop: it may not take any time.
func (u *slowUI) loop(what string, turn func() tea.Cmd) {
	u.t.Helper()
	start := time.Now()
	u.launch(turn())
	u.h.a.render()
	if d := time.Since(start); d > 0 && !u.seen[u.doing+what] {
		u.seen[u.doing+what] = true
		u.t.Errorf("%s: %s held the UI loop for %s", u.doing, what, d)
	}
}

func (u *slowUI) update(what string, m tea.Msg) {
	u.t.Helper()
	u.loop(what, func() tea.Cmd { _, c := u.h.a.Update(m); return c })
}

func (u *slowUI) key(keys ...string) {
	u.t.Helper()
	for _, k := range keys {
		u.update("key "+k, keyMsg(k))
	}
}

func (u *slowUI) run(action string) {
	u.t.Helper()
	u.loop("action "+action, func() tea.Cmd { return u.h.a.run(action) })
}

// answers hands the app what arrives within d.
func (u *slowUI) answers(d time.Duration) {
	u.t.Helper()
	for end := time.After(d); ; {
		select {
		case m := <-u.msgs:
			u.update(fmt.Sprintf("the answer %T", m), m)
		case <-end:
			return
		}
	}
}

// home closes the dialogs without saying yes to any.
func (u *slowUI) home() {
	u.t.Helper()
	for i := 0; i < 12 && len(u.h.a.overlays) > 0; i++ {
		u.key("esc")
	}
	u.h.a.overlays = nil
}

// slowScreens are the places keys and actions are tried in.
var slowScreens = map[string]func(u *slowUI){
	"welcome": func(u *slowUI) {},
	"sidebar": func(u *slowUI) { u.connect() },
	"table":   func(u *slowUI) { u.table() },
	"edited table": func(u *slowUI) {
		u.table()
		u.h.a.ws().tab().(*tableTab).grid.SetCell("changed")
	},
	"structure": func(u *slowUI) { u.table(); u.run("show_structure"); u.answers(30 * time.Second) },
	"filter bar": func(u *slowUI) {
		u.table()
		u.run("filters")
	},
	"editor": func(u *slowUI) { u.editor() },
	"results": func(u *slowUI) {
		u.editor()
		u.run("run_current")
		u.answers(30 * time.Second)
		u.run("focus_down")
	},
	"edited structure": func(u *slowUI) {
		u.table()
		u.run("show_structure")
		u.answers(30 * time.Second)
		u.run("add_row")
		u.answers(time.Second)
	},
	"preview":    func(u *slowUI) { u.table(); u.h.a.ws().tab().(*tableTab).grid.SetCell("changed"); u.open("preview") },
	"users":      func(u *slowUI) { u.h.fake.ulist = []db.User{{Name: "ann"}}; u.connect(); u.open("users") },
	"processes":  func(u *slowUI) { u.connect(); u.open("process_list") },
	"diagram":    func(u *slowUI) { u.connect(); u.open("diagram") },
	"builder":    func(u *slowUI) { u.connect(); u.open("query_builder") },
	"metrics":    func(u *slowUI) { u.connect(); u.open("metrics") },
	"backup":     func(u *slowUI) { u.connect(); u.open("backup") },
	"assistant":  func(u *slowUI) { u.connect(); u.open("assistant") },
	"quick look": func(u *slowUI) { u.table(); u.open("quick_look") },
	"vim": func(u *slowUI) {
		u.editor()
		u.run("vim_mode")
		u.key("esc", ":", "w")
	},
	"documents": func(u *slowUI) {
		u.h.fake.dialect, u.h.fake.document, u.h.fake.editor = "mongo", true, "mongo"
		u.table()
		u.open("show_json")
	},
	// a list that is cut: names are searched on the server while they are typed (finder). The search is on its way.
	"searching sidebar": func(u *slowUI) { u.cutList(); u.run("sidebar_search"); u.key("u", "s", "e"); u.answers(time.Second) },
	"found in sidebar":  func(u *slowUI) { u.cutList(); u.run("sidebar_search"); u.key("u", "s", "e"); u.found("user:900") },
	"searching anything": func(u *slowUI) {
		u.cutList()
		u.run("open_anything")
		u.key("u", "s", "e")
		u.answers(time.Second)
	},
	"found anything": func(u *slowUI) { u.cutList(); u.run("open_anything"); u.key("u", "s", "e"); u.found("user:900") },
	"completing a key": func(u *slowUI) {
		u.cutList()
		u.run("new_query_tab")
		u.key("G", "E", "T", "space", "u", "s", "e")
		u.found("user:900")
	},
	"running query": func(u *slowUI) { u.editor(); u.run("run_current"); u.answers(time.Second) },
	"saved queries": func(u *slowUI) {
		u.connect()
		u.loop("saved queries", func() tea.Cmd { return u.h.a.ws().sb.switchTab(1) })
		u.answers(time.Second)
		u.h.want("daily")
	},
	"history": func(u *slowUI) {
		u.connect()
		u.loop("history", func() tea.Cmd { return u.h.a.ws().sb.switchTab(2) })
		u.answers(time.Second)
	},
}

// keysOnly are screens where the actions do what they do on another one.
var keysOnly = []string{"vim", "builder", "metrics", "assistant", "saved queries", "history",
	"searching sidebar", "found in sidebar", "searching anything", "found anything", "completing a key"}

// open runs an action and waits for what it shows.
func (u *slowUI) open(action string) {
	u.t.Helper()
	u.run(action)
	u.answers(30 * time.Second)
}

// cutList connects to a Redis whose list of keys leaves some out.
func (u *slowUI) cutList() {
	u.t.Helper()
	f := u.h.fake
	f.editor, f.dialect, f.limit = "redis", "redis", 3
	f.objs, f.hidden = keys("counter", "user:1", "user:2"), keys("user:900")
	u.connect()
}

// found waits for the search that is on its way and wants what it brings on screen.
func (u *slowUI) found(name string) {
	u.t.Helper()
	u.answers(10 * time.Second)
	if u.h.a.ws().sess.(*slowSession).searches.Load() == 0 {
		u.t.Fatal("the server was not searched")
	}
	u.h.want(name)
}

func (u *slowUI) connect() {
	u.t.Helper()
	writeTo(u.t, filepath.Join(u.h.a.d.Queries.Root, "daily.sql"), "-- name: daily\nselect 1", 0o600) // not with Save: two thousand synced writes
	u.key("enter")
	u.answers(30 * time.Second)
	if u.h.a.ws() == nil {
		u.t.Fatalf("not connected:\n%s", u.h.screen())
	}
}

func (u *slowUI) table() {
	u.t.Helper()
	u.connect()
	u.key("enter")
	u.answers(30 * time.Second)
	u.h.want("ann@x.io")
}

func (u *slowUI) editor() {
	u.t.Helper()
	u.connect()
	u.run("new_query_tab")
	u.answers(10 * time.Second)
	u.h.queryTab().ed.SetText("select * from customers")
}

// slowSteps is what is tried on a screen: every action there is, and every bare key.
func slowSteps() []string {
	var out []string
	for _, b := range keymap.DefaultBindings() {
		if s := "action " + b.Action; !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for r := '!'; r <= '~'; r++ {
		out = append(out, "key "+string(r))
	}
	for _, k := range []string{"enter", "space", "tab", "delete", "backspace", "down", "pgdown", "right", "ctrl+space", "ctrl+t", "alt+enter"} {
		out = append(out, "key "+k)
	}
	return out
}

func (u *slowUI) step(s string) {
	kind, what, _ := strings.Cut(s, " ")
	if kind == "action" {
		u.run(what)
	} else {
		u.key(what)
	}
}

// TestNoKeyWaitsForTheServer tries everything on every screen of a server that takes three seconds for each answer: the
// step, keys while its answer is on the way, the dialog that opens (each entry when it is a menu, Enter when it is not),
// and the way back.
func TestNoKeyWaitsForTheServer(t *testing.T) {
	if raceDetector {
		t.Skip("one goroutine at a time, and many times slower: CI runs it by itself")
	}
	t.Setenv("PATH", t.TempDir()) // no browser, clipboard, file manager or dump tool of this machine
	dir := t.TempDir()
	t.Chdir(dir) // where the export dialogs write
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	tried := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(slowScreens)) { // in order: what was tried on one screen is left out on the next
		open := slowScreens[name]
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var u *slowUI
				at := "" // the screen as it opened
				look := func() string { u.h.a.toast = ""; return u.h.screen() }
				fresh := func() {
					if u != nil {
						if look() == at { // the step left the screen as it was
							return
						}
						if u.home(); look() == at {
							return
						}
						u.leave()
					}
					was := map[string]bool{}
					if u != nil {
						was = u.seen
					}
					u = newSlowUI(t)
					u.seen, u.doing = was, name
					open(u)
					at = look()
				}
				for _, s := range slowSteps() {
					entries := 1
					for i := 0; i < entries; i++ {
						fresh()
						if strings.HasPrefix(s, "action ") && (len(u.h.a.overlays) > 0 || slices.Contains(keysOnly, name)) { // a dialog takes keys only
							break
						}
						u.doing = fmt.Sprintf("%s, %s", name, s)
						u.step(s)
						u.key("down", "up") // while the answer is on its way
						u.answers(10 * time.Second)
						if len(u.h.a.overlays) > 0 {
							if p, ok := u.h.a.overlays[len(u.h.a.overlays)-1].(*pickerDlg); ok && len(p.shown()) > 0 {
								its := p.shown()
								for i < len(its)-1 && tried[p.title+its[i].Label] { // the same entry was tried on another screen
									i++
								}
								entries, p.sel = len(its), min(i, len(its)-1)
								tried[p.title+its[p.sel].Label] = true
								u.doing += fmt.Sprintf(", entry %q", its[p.sel].Label)
							}
							u.key("enter")
							u.key("down")
							u.answers(10 * time.Second)
							u.key("enter")
							u.key("up")
							u.answers(10 * time.Second)
						}
					}
				}
				if u.h.a.ws() != nil {
					u.home()
					u.run("close_tab")
					u.key("enter")
					u.answers(time.Second)
				}
				u.leave()
			})
		})
	}
}

// leave ends the program and lets every goroutine of it end.
func (u *slowUI) leave() {
	u.t.Helper()
	if u.h.a.quit {
		return
	}
	u.h.a.overlays = nil
	u.loop("quit", u.h.a.quitNow)
	u.answers(5 * time.Minute)
}

// clickedDialogs are the dialogs that take clicks, over a table of the slow server.
var clickedDialogs = map[string]func(u *slowUI){
	"menu":     func(u *slowUI) { u.loop("menu", u.h.a.ws().tab().(*tableTab).gridMenu) },
	"anything": func(u *slowUI) { u.open("open_anything"); u.key("c", "u", "s") },
	"form":     func(u *slowUI) { u.loop("form", u.h.a.ws().newTableDialog) },
	"truncate": func(u *slowUI) {
		sb := u.h.a.ws().sb
		u.loop("truncate", func() tea.Cmd { return sb.objectAction("truncate", sb.rows()[1]) })
		u.answers(30 * time.Second)
	},
	"checklist": func(u *slowUI) { u.open("columns") },
	"users":     func(u *slowUI) { u.open("users") },
	"processes": func(u *slowUI) { u.open("process_list") },
	"diagram":   func(u *slowUI) { u.open("diagram") },
	"metrics":   func(u *slowUI) { u.open("metrics") },
	"settings":  func(u *slowUI) { u.open("settings") },
	"help":      func(u *slowUI) { u.open("help") },
	"look":      func(u *slowUI) { u.open("quick_look") },
	"jobs": func(u *slowUI) {
		w := u.h.a.ws()
		w.jobs = []*jobEntry{{kind: "export", title: "a.csv", done: true}, {kind: "restore", title: "b.sql", done: true, err: errors.New("exit status 1")}}
		u.open("jobs")
	},
	"preview": func(u *slowUI) {
		u.h.a.ws().tab().(*tableTab).grid.SetCell("changed")
		u.open("preview")
	},
}

// All over every dialog, and the start page: as TestNoClickWaitsForTheServer, for what a click reaches there.
func TestNoClickInADialogWaitsForTheServer(t *testing.T) {
	if raceDetector {
		t.Skip("as TestNoKeyWaitsForTheServer")
	}
	t.Setenv("PATH", t.TempDir())
	left := func(u *slowUI, what string, x, y int) {
		u.update(what, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	}
	for name, open := range clickedDialogs {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				u := newSlowUI(t)
				u.h.fake.ulist = []db.User{{Name: "ann"}}
				u.doing = name
				u.table()
				open(u)
				if len(u.h.a.overlays) == 0 {
					t.Fatal("no dialog")
				}
				d := u.h.a.term.drawn
				for y := 0; y < len(d.from); y += 1 + len(d.from)/25 {
					for _, x := range []int{4, 8, d.w - 5} {
						if len(u.h.a.overlays) != 1 {
							u.home()
							open(u)
						}
						d := u.h.a.term.drawn
						at := fmt.Sprintf(" at %d,%d", x, y)
						left(u, "click"+at, d.x+x, d.y+y)
						left(u, "double click"+at, d.x+x, d.y+y)
						u.update("right click"+at, tea.MouseClickMsg{X: d.x + x, Y: d.y + y, Button: tea.MouseRight})
						u.answers(10 * time.Second)
					}
				}
				u.leave()
			})
		})
	}
	t.Run("start page", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			u := newSlowUI(t)
			u.doing = "start page"
			for y := range u.h.a.h {
				for x := 2; x < u.h.a.w; x += 31 {
					at := fmt.Sprintf(" at %d,%d", x, y)
					left(u, "click"+at, x, y)
					u.update("right click"+at, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
					u.home()
					left(u, "click"+at, x, y)
					left(u, "double click"+at, x, y)
					u.answers(30 * time.Second)
					u.h.a.inWS = false
				}
			}
			u.leave()
		})
	})
}

// TestNoClickWaitsForTheServer: a double click, a right click and the wheel all over the screens that take the mouse. What
// they open is opened by a key too, so TestNoKeyWaitsForTheServer goes on from there.
func TestNoClickWaitsForTheServer(t *testing.T) {
	if raceDetector {
		t.Skip("as TestNoKeyWaitsForTheServer")
	}
	t.Setenv("PATH", t.TempDir())
	for _, name := range []string{"table", "structure", "filter bar", "results", "documents"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				u := newSlowUI(t)
				u.doing = name
				slowScreens[name](u)
				for y := 1; y < u.h.a.h; y += 2 {
					for x := 2 + y%9; x < u.h.a.w; x += 18 {
						at := fmt.Sprintf(" at %d,%d", x, y)
						u.update("click"+at, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
						u.update("double click"+at, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
						u.update("release"+at, tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft})
						u.home()
						u.update("right click"+at, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
						u.home()
						u.update("wheel"+at, tea.MouseWheelMsg{X: x, Y: y, Button: tea.MouseWheelDown})
						u.answers(10 * time.Second)
						u.home()
					}
				}
				u.leave()
			})
		})
	}
}
