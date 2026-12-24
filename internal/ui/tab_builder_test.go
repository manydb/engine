package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/guard"
	"manydb/internal/menus"
	"manydb/internal/querybuild"
)

// builderHarness is the app on a real SQLite file: customers <- orders, and notes without keys.
func builderHarness(t *testing.T, mutate func(*config.Connection, *config.Config)) *harness {
	t.Helper()
	h := newHarness(t, mutate)
	c := config.Connection{Name: "shop", Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "shop.db"), Mask: []string{"email"}}
	drv, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := drv.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	for _, s := range []string{
		"CREATE TABLE customers (id integer PRIMARY KEY, name text, email text)",
		"CREATE TABLE orders (id integer PRIMARY KEY, customer_id integer REFERENCES customers (id), total numeric, status text)",
		"CREATE TABLE notes (body text)",
		"INSERT INTO customers VALUES (1, 'Ann', 'ann@x.io'), (2, 'Bob', 'bob@x.io'), (3, 'Cy', NULL)",
		"INSERT INTO orders VALUES (1, 1, 5, 'paid'), (2, 1, 100, 'new'), (3, 2, 9, 'paid')",
	} {
		if _, err := raw.Exec(context.Background(), s, 0); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := guard.Wrap(raw, c, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return &Opened{Sess: sess}, nil }
	h.connect()
	return h
}

func (h *harness) builder() *builderTab {
	h.t.Helper()
	b, ok := h.a.ws().tab().(*builderTab)
	if !ok {
		h.t.Fatalf("no builder:\n%s", h.screen())
	}
	return b
}

func (h *harness) wantSQL(want string) {
	h.t.Helper()
	if b := h.builder(); b.sql != want || b.err != "" {
		h.t.Fatalf("%s\n%s\nwant\n%s\n%s", b.sql, b.err, want, h.screen())
	}
}

func TestBuilderByKeyboard(t *testing.T) {
	h := builderHarness(t, nil)
	h.prefix("Q")
	h.want("add a table first")
	h.press("enter") // + Table…
	h.typeText("cust")
	h.press("enter")
	h.wantSQL("SELECT *\nFROM \"customers\"")
	h.press("enter")
	h.typeText("orders")
	h.press("enter")
	h.want("customer_id = customers.id")
	h.press("tab", "enter")
	h.pickLabel("left")
	b := h.builder()
	// columns: the name, then the sum of the totals
	b.focusOn("+c", 0)
	h.press("enter", "down", "space", "enter")
	b.focusOn("+c", 1)
	h.press("enter")
	h.typeText("orders.total")
	h.press("enter")
	h.pickLabel("sum")
	h.press("tab")
	h.typeText("spent")
	h.press("backspace")
	h.typeText("t")
	// filters: status = paid, or no order; sum above 9 as a group of its own
	b.focusOn("+f", 0)
	h.press("enter")
	h.typeText("orders.status")
	h.press("enter")
	h.typeText("new")
	h.press("alt+n")
	h.typeText("orders.total")
	h.press("enter")
	h.typeText("5")
	h.press("shift+tab", "shift+tab", "shift+tab", "enter") // and -> or
	b.focusOn("+f", 1)
	h.press("enter")
	h.typeText("orders.total")
	h.press("enter", "shift+tab", "enter")
	h.typeText(">")
	h.press("enter", "shift+tab", "enter")
	h.pickLabel("sum")
	h.press("tab", "tab")
	h.typeText("9")
	// sorting, limit
	b.focusOn("+s", 0)
	h.press("enter")
	h.typeText("customers.name")
	h.press("enter", "enter")
	b.focusOn("l", 1)
	h.typeText("1x0")
	h.wantSQL(`SELECT "customers"."name",
  SUM("orders"."total") AS "spent"
FROM "customers"
LEFT JOIN "orders" ON "orders"."customer_id" = "customers"."id"
WHERE ("orders"."status" = 'new' OR "orders"."total" = 5)
GROUP BY "customers"."name"
HAVING SUM("orders"."total") > 9
ORDER BY "customers"."name" DESC
LIMIT 10`)
	h.prefix("enter")
	h.want("105")
	if rv := b.curResult(); rv == nil || rv.rows != 1 || rv.isErr {
		t.Fatalf("%+v\n%s", rv, h.screen())
	}
	h.prefix("alt+j")
	if b.Context() != "results" {
		t.Errorf("focus_down did not reach the rows: %s", b.Context())
	}
	h.press("esc")
	if b.focusResults {
		t.Error("Esc did not go back to the builder")
	}
	// the limit can be emptied again, a row removed, and the SQL opened in an editor
	h.press("ctrl+u")
	b.focusOn("s0", 0)
	h.press("alt+d")
	if b.q.Limit != 0 || len(b.q.Sort) != 0 {
		t.Errorf("%+v", b.q)
	}
	h.press("alt+e")
	q, ok := h.a.ws().tab().(*queryTab)
	if !ok || q.ed.Text() != b.sql || len(h.a.ws().tabs) != 2 {
		t.Fatalf("not in an editor:\n%s", h.screen())
	}
}

func TestBuilderJoinsWarningsAndMasks(t *testing.T) {
	h := builderHarness(t, nil)
	w := h.a.ws()
	h.pump(w.openBuilder(&db.ObjRef{Schema: w.sb.objs[0].Schema, Name: "customers", Kind: db.KindTable}))
	b := h.builder()
	b.focusOn("+t", 0)
	h.press("enter")
	h.typeText("notes")
	h.press("enter")
	h.want("⚠ notes is not joined to another table")
	h.press("tab", "tab", "enter") // the join: no key to suggest
	if l := h.menuLabels(); !slices.Equal(l, []string{"Choose columns…", "Not joined (cross join)"}) {
		t.Errorf("%v", l)
	}
	h.press("up", "enter", "enter")
	h.typeText("customers.name")
	h.press("enter")
	h.wantNot("not joined")
	h.wantSQL("SELECT *\nFROM \"customers\"\nINNER JOIN \"notes\" ON \"notes\".\"body\" = \"customers\".\"name\"")
	h.press("alt+d")
	h.wantSQL("SELECT *\nFROM \"customers\"")
	// an alias, everywhere at once; an empty one is refused
	b.q.Columns = []querybuild.Column{{Table: "customers", Name: "email", As: "contact"}, {Table: "customers", Name: "email", Agg: "max"}, {Table: "customers", Name: "id"}}
	b.focusOn("t0", 0)
	h.press("enter", "ctrl+u", "enter")
	h.want("the alias cannot be empty")
	h.typeText("c")
	h.press("enter")
	h.wantSQL("SELECT \"c\".\"email\" AS \"contact\",\n  MAX(\"c\".\"email\") AS \"max_email\",\n  \"c\".\"id\"\nFROM \"customers\" AS \"c\"\nGROUP BY \"c\".\"email\", \"c\".\"id\"")
	b.focusOn("c2", 0)
	h.press("alt+up", "alt+up")
	if b.row = 0; b.q.Columns[0].Name != "id" {
		t.Errorf("not moved: %+v", b.q.Columns)
	}
	h.prefix("enter")
	h.want(db.Masked)
	h.wantNot("x.io")
}

func TestBuilderMouseAndSizes(t *testing.T) {
	h := builderHarness(t, nil)
	w := h.a.ws()
	h.pump(w.openBuilder(&db.ObjRef{Schema: w.sb.objs[0].Schema, Name: "customers", Kind: db.KindTable}))
	b := h.builder()
	click := func(s string) {
		x, y := h.at(s)
		_, cmd := h.a.Update(tea.MouseClickMsg{X: x + 1, Y: y, Button: tea.MouseLeft})
		h.pump(cmd)
	}
	click("+ Sorting…")
	h.typeText("name")
	h.press("enter")
	click("ascending")
	h.wantSQL("SELECT *\nFROM \"customers\"\nORDER BY \"name\" DESC")
	for _, size := range [][2]int{{80, 24}, {60, 15}, {120, 36}, {200, 60}} {
		h.a.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		lines := strings.Split(h.screen(), "\n")
		if len(lines) != size[1] {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, l := range lines {
			if width(l) > size[0] {
				t.Errorf("%v: a line of %d", size, width(l))
			}
		}
		h.want("SELECT *")
		h.want("[descending]") // the focused control stays on screen
	}
	h.prefix("enter")
	click("Ann")
	if !b.focusResults || b.curResult().grid.col != 1 {
		t.Errorf("a click on a cell:\n%s", h.screen())
	}
	click("+ Filter…")
	if b.focusResults || len(h.a.overlays) != 1 {
		t.Errorf("a click on a control:\n%s", h.screen())
	}
}

func TestBuilderErrorsStayInTheTab(t *testing.T) {
	h := builderHarness(t, nil)
	w := h.a.ws()
	h.pump(w.openBuilder(&db.ObjRef{Name: "missing", Kind: db.KindTable}))
	b := h.builder()
	if len(b.q.Tables) > 1 {
		t.Errorf("%+v", b.q)
	}
	b.q = querybuild.Query{}
	b.changed()
	h.prefix("enter")
	if b.running || len(b.res) != 0 {
		t.Error("an empty query ran")
	}
	h.want("add a table first")
	// closing while it runs, and a result that arrives late, do no harm
	h.pump(b.addTable(db.ObjRef{Name: "orders", Kind: db.KindTable}))
	cmd := b.run()
	w.closeTab(w.cur)
	h.pump(cmd)
}

func TestBuilderNotOfferedWithoutJoins(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.dialect = "cql"
	h.connect()
	h.run("query_builder")
	if len(h.a.ws().tabs) != 0 {
		t.Error("a builder for CQL")
	}
	w := h.a.ws()
	if menuHas := fmt.Sprint(menuRows(menus.SidebarObject, w.sb.objectEnv(sbRow{kind: sbObject, obj: w.sb.objs[0]}))); strings.Contains(menuHas, "Build a query") {
		t.Error("the table menu offers it")
	}
	h.run("open_anything")
	h.typeText("query builder")
	h.want("no matches")
}

// Thousands of tables: the list is searched, not shown.
func TestBuilderLargeSchema(t *testing.T) {
	h := builderHarness(t, nil)
	w := h.a.ws()
	for i := range 5000 {
		w.sb.objs = append(w.sb.objs, db.Object{ObjRef: db.ObjRef{Name: fmt.Sprintf("table_%04d", i), Kind: db.KindTable}})
	}
	h.run("query_builder")
	h.press("enter")
	h.want("more")
	h.typeText("orders")
	h.press("enter")
	h.wantSQL("SELECT *\nFROM \"orders\"")
}

// Long names are shortened, so every control of a row is on screen at 80x24: a value must not be typed unseen.
func TestBuilderLongNamesNarrow(t *testing.T) {
	h := builderHarness(t, nil)
	const long = "customer_relationship_management_contacts"
	if _, err := h.a.ws().sess.Exec(context.Background(), "CREATE TABLE "+long+" (id integer PRIMARY KEY, order_id integer REFERENCES orders (id), correspondence_address_for_invoices text, correspondence_address_for_reminders text)", 0); err != nil {
		t.Fatal(err)
	}
	h.size(80, 24)
	h.prefix("Q")
	h.pump(h.builder().addTable(db.ObjRef{Schema: "main", Name: "orders", Kind: db.KindTable}))
	h.pump(h.builder().addTable(db.ObjRef{Schema: "main", Name: long, Kind: db.KindTable}))
	b := h.builder()
	b.focusOn("+c", 0)
	h.press("enter")
	h.want("for_invoices")
	h.want("for_reminders")
	h.press("esc")
	b.focusOn("+f", 0)
	h.press("enter")
	h.typeText("reminders")
	h.press("enter")
	h.typeText("x7")
	h.want("= ▾  x7")
	b.focusOn("+s", 0)
	h.press("enter")
	h.typeText("invoices")
	h.press("enter")
	h.want("[ascending]")
	for i, r := range b.rows() { // the join as well
		b.row = i
		h.screen()
		for ci := range r.cells {
			if !slices.ContainsFunc(b.hits, func(x bHit) bool { return x.row == i && x.cell == ci && x.x1 <= 80-24-3 }) {
				t.Fatalf("row %s, control %d is past the edge:\n%s", r.id, ci, h.screen())
			}
		}
	}
}
