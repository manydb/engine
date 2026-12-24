package ui

import (
	"context"
	"errors"
	"slices"
	"testing"

	"manydb/internal/config"
)

func (h *harness) cursorOn(name string) {
	h.t.Helper()
	if r, ok := h.a.welcome.current(); !ok || r.conn.Name != name {
		h.t.Fatalf("the cursor is on %q, want %q\n%s", r.conn.Name, name, h.screen())
	}
}

// After a save the cursor is on the connection that was saved, so Enter opens it and d is about it, in every order.
func TestWelcomeCursorIsOnTheSavedConnection(t *testing.T) {
	for _, by := range []string{"name", "tag", "driver", "recent"} {
		for _, name := range []string{"aa", "zz"} { // before and behind the cursor
			start := func() *harness {
				h := threeConns(t)
				h.a.d.Conns[0].Group = "Ops"
				h.a.d.State.SetConnectionSort(by)
				h.selectConn("b")
				return h
			}
			h := start()
			h.press("n")
			setField(t, h, "name", name)
			h.press("enter")
			h.want("saved " + name)
			h.cursorOn(name)
			h.press("d")
			h.want("Delete connection " + name + "?")

			h = start() // renamed
			h.press("e")
			setField(t, h, "name", name)
			h.press("enter")
			h.cursorOn(name)

			h = start() // moved to a group, and out of the group's place
			h.press("e")
			setField(t, h, "group", "Ops")
			h.press("enter")
			h.cursorOn("b")
			h.press("c")
			h.want("duplicated b as b copy")
			h.cursorOn("b copy")
		}
	}
}

func TestWelcomeCursorFollowsItsConnection(t *testing.T) {
	h := threeConns(t)
	h.selectConn("b")
	h.a.d.Conns = append(h.a.d.Conns, config.Connection{Name: "a2", Driver: config.MySQL, Host: "h"}) // another window's
	h.cursorOn("b")
	h.a.d.State.SetConnectionSort("driver")
	h.cursorOn("b")
	h.press("down")
	h.cursorOn("c")

	h = threeConns(t) // an engine tile that hides the new connection: the cursor stays
	h.a.welcome.pick(1 + slices.Index(config.Drivers, config.Postgres))
	h.selectConn("b")
	h.a.welcome.form(config.Connection{Name: "a0", Driver: config.MySQL, Host: "h"}, -1)
	h.press("enter")
	h.want("saved a0")
	h.cursorOn("b")

	h = threeConns(t) // moved on while a slow save was on its way: it stays there
	h.selectConn("a")
	h.a.welcome.form(config.Connection{Name: "zz", Driver: config.MySQL, Host: "h"}, -1)
	_, c := h.a.Update(keyMsg("enter"))
	l := h.later(c)
	h.press("down")
	l.land()
	h.want("saved zz")
	h.cursorOn("b")

	h = threeConns(t) // deleted: on what took its place, the last one included
	for _, next := range []string{"c", "a"} {
		if next == "c" {
			h.selectConn("b")
		}
		h.press("d", "y")
		h.cursorOn(next)
	}
}

// After a connection from the command line failed, Enter and e are about it and not about the first of the list.
func TestCursorIsOnTheConnectionOfTheCommandLine(t *testing.T) {
	h := threeConns(t)
	typed := config.Connection{Name: "typed", Driver: config.Postgres, Host: "nowhere"}
	h.a.d.Conns = append(h.a.d.Conns, typed)
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return nil, errors.New("no answer") }
	h.a.StartWith(typed)
	h.stuck = 1 // Init listens for the MCP server
	h.pump(h.a.Init())
	h.want("no answer")
	h.press("esc")
	h.cursorOn("typed")
}
