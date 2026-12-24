package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/safemode"
	"manydb/internal/store"
)

// elsewhere is another manydb on the same files.
type elsewhere struct {
	h    *harness
	list []config.Connection
	n    int
}

func (h *harness) otherProgram() *elsewhere {
	h.t.Helper()
	if err := h.a.saveConns(); err != nil {
		h.t.Fatal(err)
	}
	return &elsewhere{h: h, list: slices.Clone(h.a.d.Conns)}
}

// save stores the list as the other program does: the file, then what is kept per connection. log = false is an edit by hand.
func (e *elsewhere) save(log bool, list ...config.Connection) {
	t := e.h.t
	t.Helper()
	var b strings.Builder
	for _, c := range list {
		b.WriteString("[[connection]]\nname = \"" + c.Name + "\"\ndriver = \"" + c.Driver + "\"\nhost = \"" + c.Host + "\"\n")
		if c.SafeMode != "" {
			b.WriteString("safe_mode = \"" + c.SafeMode + "\"\n")
		}
		if c.ReadOnly {
			b.WriteString("read_only = true\n")
		}
		if len(c.Mask) > 0 {
			b.WriteString("mask = [\"" + strings.Join(c.Mask, `", "`) + "\"]\n")
		}
	}
	path := e.h.a.d.ConnPath
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	e.n++ // a time of its own for every save, in the past: nothing waits for connSettles
	at := time.Now().Add(-time.Hour + time.Duration(e.n)*time.Second)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	if log {
		st, err := store.LoadState(e.h.a.d.State.Path)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(path)
		if err := (store.Kept{State: st, Hist: &store.History{Dir: e.h.a.d.Hist.Dir}, Data: dir}).ListChanged(e.list, list); err != nil {
			t.Fatal(err)
		}
	}
	e.list = slices.Clone(list)
}

func (h *harness) history(conn string) (out []string) {
	l, err := h.a.d.Hist.List(conn, "", 0)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range l {
		out = append(out, e.SQL)
	}
	slices.Reverse(out)
	return out
}

// #863: what the open workspace stores goes on under the new name, whatever else changed since the terminal looked last.
func TestConnectionRenamedByAnotherProgram(t *testing.T) {
	shop := config.Connection{Name: "shop", Driver: config.Postgres, Host: "h"}
	named := func(n string) config.Connection { c := shop; c.Name = n; return c }
	for name, c := range map[string]struct {
		change func(e *elsewhere)
		want   string // the name now, "" = one of its own
		old    int    // entries of the name before
	}{
		"renamed": {func(e *elsewhere) { e.save(true, named("shop2")) }, "shop2", 0},
		"renamed twice": {func(e *elsewhere) {
			e.save(true, named("x"))
			e.save(true, named("shop2"))
		}, "shop2", 0},
		"renamed, and another connection added": {func(e *elsewhere) {
			e.save(true, named("shop2"))
			e.save(true, named("shop2"), named("new"))
		}, "shop2", 0},
		"renamed, and the old name taken": {func(e *elsewhere) {
			e.save(true, named("shop2"))
			e.save(true, named("shop2"), named("shop"))
		}, "shop2", 0},
		"renamed by hand": {func(e *elsewhere) { e.save(false, named("shop2")) }, "shop2", 1},
		"deleted":         {func(e *elsewhere) { e.save(true) }, "", 1},
		"deleted, and one like it added": {func(e *elsewhere) {
			e.save(true)
			e.save(true, named("shop"))
		}, "", 0},
		"deleted, and another added": {func(e *elsewhere) {
			o := named("other")
			o.Host = "h2"
			e.save(true)
			e.save(true, o)
		}, "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			e := h.otherProgram()
			h.connect()
			w := h.a.ws()
			h.typeSQL("select 'before'")
			c.change(e)
			h.typeSQL("select 'after'")
			now := w.conn.Name
			if c.want != "" && now != c.want || c.want == "" && (!strings.HasPrefix(now, "shop~") || w.saved != nil) {
				t.Fatalf("the workspace is called %s", now)
			}
			if got := h.history("shop"); len(got) != c.old || slices.Contains(got, "select 'after'") {
				t.Errorf("history of shop: %v", got)
			}
			if c.want != "" && c.old == 0 {
				if got := h.history(c.want); !slices.Equal(got, []string{"select 'before'", "select 'after'"}) {
					t.Errorf("history of %s: %v", c.want, got)
				}
			}
			h.a.quitNow()
			last := h.a.d.State.LastSession()
			if c.want == "" {
				if len(last) != 0 || len(h.a.d.State.OpenTabs("shop")) != 0 {
					t.Fatalf("stored for a name that is gone or taken: %v %v", last, h.a.d.State.OpenTabs("shop"))
				}
				return
			}
			if len(last) != 1 || last[0].Connection != c.want || len(h.a.d.State.OpenTabs(c.want)) != 1 || len(h.a.d.State.OpenTabs("shop")) != 0 {
				t.Fatalf("last session %v, tabs %v", last, h.a.d.State.OpenTabs(c.want))
			}
		})
	}
}

func TestDeletedElsewhereIsSaid(t *testing.T) {
	h := newHarness(t, nil)
	e := h.otherProgram()
	h.connect()
	e.save(true)
	h.press("j")
	h.want("shop was deleted")
}

// The other program writes the list first and the log of the rename after it.
func TestRenameIsNotTakenForADeletion(t *testing.T) {
	h := newHarness(t, nil)
	e := h.otherProgram()
	h.connect()
	before := e.list
	c := before[0]
	c.Name = "shop2"
	other := config.Connection{Name: "a", Driver: config.Postgres, Host: "h9"}
	e.save(false, other, c)
	now := time.Now()
	os.Chtimes(h.a.d.ConnPath, now, now)
	h.press("j")
	if w := h.a.ws(); w.conn.Name != "shop" || w.saved == nil {
		t.Fatalf("decided too early: %s", w.conn.Name)
	}
	st, _ := store.LoadState(h.a.d.State.Path)
	if err := (store.Kept{State: st, Hist: h.a.d.Hist}).ListChanged(before, []config.Connection{c}); err != nil {
		t.Fatal(err)
	}
	h.press("j")
	if w := h.a.ws(); w.conn.Name != "shop2" || w.saved == nil {
		t.Fatalf("after the log: %s", w.conn.Name)
	}
}

// #870: a workspace that is open never lowers what the connection guards, and takes over what is stricter there.
func TestStricterRulesOfAnotherProgram(t *testing.T) {
	open := func(t *testing.T, level string) (*harness, *elsewhere, *Workspace) {
		h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = level })
		e := h.otherProgram()
		h.connect()
		h.openCustomers()
		return h, e, h.a.ws()
	}
	shop := config.Connection{Name: "shop", Driver: config.Postgres, Host: "h"}
	t.Run("safe mode", func(t *testing.T) {
		h, e, w := open(t, "")
		c := shop
		c.SafeMode = "alert2"
		e.save(true, c)
		h.typeSQL("delete from customers")
		h.want("Alert Mode 2: send to the server?")
		if w.level != safemode.Alert2 || len(h.fake.execs) != 0 {
			t.Fatalf("level %s, sent %v", w.level, h.fake.execs)
		}
		h.press("esc")
		c.SafeMode = "silent"
		e.save(true, c)
		h.press("esc")
		if w.level != safemode.Alert2 {
			t.Fatal("the workspace went down with the connection")
		}
	})
	t.Run("lowered for this session, then something else changes", func(t *testing.T) {
		h, e, w := open(t, "alert2")
		w.level = safemode.Silent // as for a connection of a [[source]] file
		c := shop
		c.SafeMode = "alert2"
		e.save(true, c, config.Connection{Name: "new", Driver: config.Postgres, Host: "h3"})
		h.press("j")
		if w.level != safemode.Silent {
			t.Fatalf("level %s", w.level)
		}
	})
	t.Run("two that differ", func(t *testing.T) {
		h, e, w := open(t, "alert1")
		c := shop
		c.SafeMode = "safe2"
		e.save(true, c)
		h.press("j")
		if w.level != safemode.Safe1 {
			t.Fatalf("level %s", w.level)
		}
		h.want("Safe Mode 1 now")
	})
	t.Run("leads elsewhere", func(t *testing.T) {
		h, e, w := open(t, "alert1")
		c := shop
		c.Host, c.SafeMode = "h2", "alert2"
		e.save(true, c)
		w.a.run("safe_mode")
		h.press("j")
		h.pickLabel("Silent Mode")
		cs, err := config.LoadConnections(h.a.d.ConnPath)
		if err != nil || cs[0].SafeMode != "alert2" || w.level != safemode.Silent {
			t.Fatalf("stored %+v %v, workspace %s", cs, err, w.level)
		}
		if got := h.history("shop"); len(got) != 0 {
			t.Fatal(got)
		}
	})
	t.Run("read-only", func(t *testing.T) {
		h, e, w := open(t, "")
		c := shop
		c.ReadOnly = true
		e.save(true, c)
		h.typeSQL("delete from customers")
		h.want(db.ReadOnlyRefusal[:20])
		if _, err := w.sess.Exec(t.Context(), "delete from customers", 0); err == nil || len(h.fake.execs) != 0 {
			t.Fatalf("the session takes a write: %v, sent %v", err, h.fake.execs)
		}
		if w.conn.Name != "shop" {
			t.Fatalf("it left its connection: %s", w.conn.Name)
		}
	})
	t.Run("masks", func(t *testing.T) {
		h, e, _ := open(t, "")
		h.want("ann@x.io")
		c := shop
		c.Mask = []string{"email"}
		e.save(true, c)
		h.press("j")
		h.wantNot("ann@x.io")
		h.want("1 more mask for its columns")
		h.typeSQL("select * from customers")
		h.wantNot("ann@x.io")
	})
}

// A URL of the command line is in the list of the program only, not in the file.
func TestURLOfTheCommandLineIsNotDeleted(t *testing.T) {
	h := newHarness(t, nil)
	e := h.otherProgram()
	typed := config.Connection{Name: "x.db", Driver: config.SQLite, Database: "/x.db"}
	h.a.d.Conns, h.a.d.Typed = append(h.a.d.Conns, typed), typed.Name
	h.pump(h.a.openConnection(typed))
	w := h.a.ws()
	if w == nil {
		t.Fatal("not open")
	}
	h.press("j")
	c := e.list[0]
	c.Name = "shop2"
	e.save(true, c)
	h.press("j")
	if _, ok := h.a.connByName("shop2"); !ok || w.saved == nil || w.conn.Name != "x.db" || len(h.a.d.Conns) != 2 {
		t.Fatalf("the workspace is called %s, the list %+v", w.conn.Name, h.a.d.Conns)
	}
}

// #870: a connection that another program deleted came back, with its password, as soon as the workspace that was still open
// changed something of it. Neither the open workspace nor a form of the list may write it.
func TestDeletedElsewhereStaysDeleted(t *testing.T) {
	for name, change := range map[string]func(h *harness, w *Workspace){
		"safe mode": func(h *harness, w *Workspace) { h.pump(w.pickSafeMode()); h.pickLabel("Alert Mode 2") },
		"colour":    func(h *harness, w *Workspace) { h.pump(w.pickColour()); h.press("down", "enter") },
		"tool paths": func(h *harness, w *Workspace) {
			_, err := w.setSaved(func(c *config.Connection) { c.Tools = map[string]string{"psql": "/x"} })
			if err != nil {
				h.t.Fatal(err)
			}
		},
		"edited in the list": func(h *harness, _ *Workspace) {
			setField(h.t.(*testing.T), h, "host", "h2")
			h.press("enter")
			h.want("not in the list any more")
		},
		"renamed in the list": func(h *harness, _ *Workspace) {
			setField(h.t.(*testing.T), h, "name", "again")
			h.press("enter")
			h.want("not in the list any more")
		},
		"its group renamed": func(h *harness, _ *Workspace) {
			h.a.d.Conns[0].Group = "G"
			if err := h.a.saveConns(); err != nil {
				h.t.Fatal(err)
			}
		},
	} {
		for _, noticed := range []bool{true, false} { // by the look before the key, or only by the save
			t.Run(name+map[bool]string{true: ", noticed", false: ""}[noticed], func(t *testing.T) {
				h := newHarness(t, nil)
				e := h.otherProgram()
				h.connect()
				w := h.a.ws()
				if form := strings.HasSuffix(name, "in the list"); form && noticed {
					t.Skip("a form that is open keeps the list as it is")
				} else if form {
					h.a.inWS = false
					h.press("e")
				}
				e.save(true, config.Connection{Name: "other", Driver: config.Postgres, Host: "h9"}, config.Connection{Name: "third", Driver: config.Postgres, Host: "h8"})
				if !noticed { // it was deleted this very moment, and the log of renames may still come
					defer func(d time.Duration) { connSettles = d }(connSettles)
					connSettles = 24 * time.Hour
				} else if h.press("j"); name == "its group renamed" {
					t.Skip("the entry is not in the list any more")
				}
				change(h, w)
				b, err := os.ReadFile(h.a.d.ConnPath)
				if err != nil {
					t.Fatal(err)
				}
				if s := string(b); strings.Contains(s, `"shop"`) || strings.Contains(s, "again") || strings.Contains(s, "pw") || !strings.Contains(s, `"other"`) {
					t.Fatalf("the file:\n%s", s)
				}
				if name == "safe mode" {
					if !strings.Contains(h.a.toast, "its connection was deleted or leads elsewhere now, so nothing was saved") || w.level != safemode.Alert2 {
						t.Fatalf("the workspace is on %s and says %q", w.level, h.a.toast)
					}
				}
			})
		}
	}
}
