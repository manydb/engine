package ui

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// wantPlace checks that every part of the workspace is on database and schema: the session, the sidebar and what it lists,
// the status line, the safe mode question, completion, and that no table tab of another place is left.
func (h *harness) wantPlace(database, schema string) {
	h.t.Helper()
	w := h.a.ws()
	at := dotted([2]string{database, schema})
	if got := dotted([2]string{w.sess.CurrentDatabase(), w.sess.CurrentSchema()}); got != at {
		h.t.Fatalf("the session is on %s, want %s\n%s", got, at, h.screen())
	}
	if w.shown != database || w.sb.schema != schema || w.here() != at {
		h.t.Fatalf("the workspace shows %s, the sidebar the schema %s, the status line %s, want %s\n%s", w.shown, w.sb.schema, w.here(), at, h.screen())
	}
	for _, o := range w.sb.objs {
		if o.Schema != schema {
			h.t.Fatalf("the sidebar lists %s.%s on the schema %s", o.Schema, o.Name, schema)
		}
	}
	if len(w.sb.objs) == 0 || w.sb.q.Value() != "" {
		h.t.Fatalf("the sidebar lists %d objects, searched for %q", len(w.sb.objs), w.sb.q.Value())
	}
	for _, t := range w.tabs {
		if tt, ok := t.(*tableTab); ok && tt.database != database {
			h.t.Fatalf("a table of %s is still open on %s", tt.database, database)
		}
	}
	q := newQueryTab(w, w.newID())
	if q.place() != w.where(schema) {
		h.t.Fatalf("a statement would go to %s", q.place())
	}
	if c := q.complete("custom"); len(c) == 0 || c[0].Text != "customers" || c[0].Insert != "" {
		h.t.Fatalf("completion offers %+v", c)
	}
}

func TestEveryPartFollowsToTheSamePlace(t *testing.T) {
	reconnect := func(h *harness) {
		h.a.d.Connect = func(_ context.Context, c config.Connection) (*Opened, error) {
			f := newFake()
			f.curDB = c.Database
			return &Opened{Sess: f}, nil
		}
		h.run("reconnect")
		h.press("enter")
	}
	for name, c := range map[string]struct {
		do               func(h *harness, w *Workspace)
		database, schema string
	}{
		"open database":                {func(h *harness, w *Workspace) { h.pump(w.openDatabase("other")) }, "other", "public"},
		"open database while filtered": {func(h *harness, w *Workspace) { w.sb.q.Set("ord"); h.pump(w.openDatabase("other")) }, "other", "public"},
		"open database, reload meanwhile": {func(h *harness, w *Workspace) {
			cmd := w.openDatabase("other")
			w.forget(nil)
			h.pump(cmd)
		}, "other", "public"},
		"the open database again": {func(h *harness, w *Workspace) { h.pump(w.openDatabase("shop")) }, "shop", "app"},
		"typed USE":               {func(h *harness, _ *Workspace) { h.typeSQL("USE other") }, "other", "public"},
		"typed USE and back":      {func(h *harness, _ *Workspace) { h.runScript("USE other; USE shop") }, "shop", "public"},
		"schema picker":           {func(h *harness, w *Workspace) { h.pump(w.useSchema("public")) }, "shop", "public"},
		"reconnect":               {func(h *harness, _ *Workspace) { reconnect(h) }, "shop", "app"},
		"reconnect elsewhere": {func(h *harness, w *Workspace) {
			h.pump(w.openDatabase("other"))
			h.pump(w.useSchema("app"))
			reconnect(h)
		}, "other", "app"},
		"schema picked while it reconnects": {func(h *harness, w *Workspace) {
			fresh := newFake()
			h.pump(w.useSchema("public"))
			h.a.Update(reconnectedMsg{ws: w.id, o: &Opened{Sess: fresh}, on: [2]string{"shop", "app"}})
			if w.sess == db.Session(fresh) {
				h.t.Fatal("the reconnect took the schema back")
			}
			h.want("the workspace moved from shop.app to shop.public meanwhile")
		}, "shop", "public"},
		"schema picked while the database is switched": {func(h *harness, w *Workspace) {
			cmd := w.openDatabase("other")
			h.pump(w.useSchema("app"))
			h.want("being switched")
			h.pump(cmd)
		}, "other", "public"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.connect()
			w := h.a.ws()
			h.wantPlace("shop", "public")
			h.pump(w.useSchema("app"))
			h.wantPlace("shop", "app")
			h.openCustomers()
			c.do(h, w)
			h.wantPlace(c.database, c.schema)
			if name == "the open database again" && tableTabs(w) != 1 {
				t.Fatal("choosing the database that is open closed its tabs")
			}
		})
	}
}

// Typed SQL is not dirty, so a switch closed it without a word.
func TestSwitchingDatabaseNamesTheTypedSQL(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.prefix("e")
	h.typeText("select 'typed'")
	h.prefix("e") // an empty one has nothing to lose
	h.pump(w.openDatabase("other"))
	h.want("Switching database closes all tabs")
	h.want("The SQL typed in SQL 1 is lost")
	h.press("n")
	if len(w.tabs) != 2 || h.fake.CurrentDatabase() != "shop" {
		t.Fatalf("%d tabs, on %s after n", len(w.tabs), h.fake.CurrentDatabase())
	}
	h.pump(w.openDatabase("other"))
	h.press("y")
	if len(w.tabs) != 0 {
		t.Fatal("y did not switch")
	}
	h.wantPlace("other", "public")
	h.prefix("e")
	h.pump(w.openDatabase("shop"))
	h.wantPlace("shop", "public")
}

func TestNoSwitchWhileAChangeIsSent(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	w.applying = true
	h.pump(tea.Batch(w.openDatabase("other"), w.useSchema("app")))
	w.applying = false
	h.wantPlace("shop", "public")
}

// The rest of a script would go to the tables of the new schema.
func TestSchemaStaysWhileAStatementRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.prefix("e")
	h.queryTab().ed.SetText("select sleep")
	h.stuck = 1
	h.run("run_all")
	h.pump(w.useSchema("app"))
	h.want("something is still running on shop.public")
	if h.fake.CurrentSchema() != "public" {
		t.Fatal("the schema changed under the statement")
	}
	h.run("cancel_query")
}

// "select * from customers" read again on another schema would be another table's rows below (and edited as) the first one's.
func TestLoadMoreStaysOnItsTable(t *testing.T) {
	for name, c := range map[string]struct {
		sql, want string
		move      func(h *harness, w *Workspace)
	}{
		"schema, editable":     {"select * from customers", `select * from "public"."customers"`, func(h *harness, w *Workspace) { h.pump(w.useSchema("app")) }},
		"schema, not editable": {"select count(*) from customers", "", func(h *harness, w *Workspace) { h.pump(w.useSchema("app")) }},
		"database":             {"select * from customers", "", func(h *harness, w *Workspace) { h.typeSQL("USE other") }},
		"nothing moved":        {"select * from customers", "select * from customers", func(*harness, *Workspace) {}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.connect()
			q := h.runScript(c.sql)
			c.move(h, h.a.ws())
			rv := q.res[0]
			rv.trunc = true
			before := len(h.fake.execs)
			h.pump(q.loadMore(rv))
			got := strings.Join(h.fake.execs[before:], ";")
			if strings.ReplaceAll(got, `"`, "") != strings.ReplaceAll(c.want, `"`, "") {
				t.Fatalf("sent %q, want %q", got, c.want)
			}
			if c.want == "" {
				h.want("these rows were read on shop.public")
			}
		})
	}
}

// oneSchema is an engine that lists several schemas but looks bare names up in one of them only (DuckDB, SQL Server).
type oneSchema struct{ db.Session }

func TestSchemaThatTheSessionCannotFollow(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) {
		return &Opened{Sess: oneSchema{h.fake}}, nil
	}
	h.connect()
	w := h.a.ws()
	h.pump(w.useSchema("app"))
	h.want("SQL without a schema name still runs in public")
	if w.here() != "shop.app" {
		t.Fatalf("the sidebar lists app, the status line says %s", w.here())
	}
	h.prefix("e")
	if w.here() != "shop.public" {
		t.Fatalf("the editor runs in public, the status line says %s", w.here())
	}
	if c := h.queryTab().complete("custom"); !slices.ContainsFunc(c, func(c Candidate) bool { return c.Text == "customers" && c.Insert == "app.customers" }) {
		t.Fatalf("completion offers %+v", c)
	}
}
