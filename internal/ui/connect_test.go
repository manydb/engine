package ui

import (
	"context"
	"path/filepath"
	"testing"

	"manydb/internal/config"
	_ "manydb/internal/db/sqlite"
)

func TestConnectIsGuardedAndCancellable(t *testing.T) {
	h := newHarness(t, nil)
	c := h.a.d.Conns[0]
	h.a.openConnection(c)
	if len(h.a.pending) != 1 {
		t.Fatal("the attempt is not tracked")
	}
	if cmd := h.a.openConnection(c); cmd == nil && len(h.a.pending) != 1 {
		t.Fatal("a second attempt must be ignored")
	}
	if h.a.cancelConnecting() != 1 {
		t.Fatal("cancel did not see the attempt")
	}
}

// The driver runs the bootstrap statements while it opens the connection. The terminal lists them in the console and does
// not run them again: an INSERT would insert twice and an ATTACH would fail.
func TestBootstrapRunsOnce(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.Bootstrap = []string{"SET search_path = app"} })
	h.press("enter")
	if len(h.fake.execs) != 0 {
		t.Fatalf("the terminal ran %v itself", h.fake.execs)
	}
	h.want("customers")
	if n := len(h.a.ws().console.Lines()); n != 1 {
		t.Fatalf("%d console lines, want the bootstrap statement", n)
	}
	h.a.Update(reconnectedMsg{ws: h.a.ws().id, o: &Opened{Sess: h.fake}, on: [2]string{"shop", "public"}})
	if len(h.fake.execs) != 0 || len(h.a.ws().console.Lines()) != 2 {
		t.Fatalf("after a reconnect: ran %v, %d console lines", h.fake.execs, len(h.a.ws().console.Lines()))
	}
}

// A real connection: one row per open, and a statement that works only once does not report a failure.
func TestBootstrapOnSQLite(t *testing.T) {
	dir := t.TempDir()
	c := config.Connection{Name: "lite", Driver: config.SQLite, Database: filepath.Join(dir, "a.db"), Bootstrap: []string{
		"CREATE TABLE IF NOT EXISTS boots (id INTEGER PRIMARY KEY)", "INSERT INTO boots DEFAULT VALUES", "ATTACH DATABASE '" + filepath.Join(dir, "b.db") + "' AS other"}}
	open := func() *harness {
		h := newHarness(t, func(conn *config.Connection, _ *config.Config) { *conn = c })
		o, err := DefaultConnect(context.Background(), c) // before the key press: the harness does not wait for a slow open
		h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return o, err }
		h.press("enter")
		return h
	}
	h := open()
	h.wantNot("failed")
	res, err := h.a.ws().sess.Exec(context.Background(), "SELECT count(*) FROM boots", 1)
	if err != nil || res.Rows[0][0] != int64(1) {
		t.Fatalf("rows %v, %v: the bootstrap must run once", res, err)
	}
	h.a.ws().o.Close()

	c.Bootstrap = []string{"NOT SQL"} // refused, and said once
	h = open()
	h.want("Connection failed")
	h.want("bootstrap (NOT SQL)")
	if h.a.ws() != nil {
		t.Fatal("a failing bootstrap statement must refuse the connection")
	}
}

// The first thing to read is what to check; the driver's text is below it. A test from the form says the same.
func TestFailedConnectionStartsWithAdvice(t *testing.T) {
	h := newHarness(t, nil)
	c := config.Connection{Name: "lite", Driver: config.SQLite, Database: t.TempDir()}
	_, err := DefaultConnect(context.Background(), c)
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return nil, err }
	h.press("enter")
	h.want("Connection failed")
	h.want("That path is a folder. Give the path of the SQLite file.")
	h.want("connect lite: ") // the driver's text, wrapped wherever the path ends
	h.press("esc")
	h.pump(h.a.welcome.testConn(c))
	h.want("Connection test failed: lite")
	h.want("That path is a folder.")
}

// What config.toml had out of range is on the start page, and still there once the first connection has said "connected".
func TestConfigWarningsAreSeen(t *testing.T) {
	const w = "config.toml: line 2: web.font_size = 5 is out of range (6 to 72, 0 = the default): using 6"
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Warnings = []string{w} })
	h.pump(h.a.init())
	h.want("web.font_size = 5 is out of range")
	h.press("enter")
	h.want("connected to shop")
	h.want("web.font_size = 5 is out of range")
	h.pump(h.a.say("next"))
	h.wantNot("font_size")
}
