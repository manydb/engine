package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/store"
)

// fakeSession is an in-memory db.Session with one table, "customers".
type fakeSession struct {
	unordered  bool        // its table pages are db.Result.Unordered
	noSort     string      // a column its server refuses to sort by
	pageSort   string      // db.Result.PageSort of its sorted table pages
	failSelect error       // what "select * from customers" fails with
	moreCols   []db.Column // beside customerCols
	idxs       []db.Index
	fks        []db.ForeignKey

	from             *db.ObjRef // what Exec says it read (db.Result.From)
	mu               sync.Mutex
	rows             [][]any
	applied          [][]db.Statement
	empties          []string // of the statements of PlanAdmin
	noEstimate       bool
	execs            []string
	dialect          string
	failApply        error
	lastQuery        db.RowQuery
	lastOld, lastNew *db.TableDef
	document         bool
	objs             []db.Object            // overrides Objects when set
	tables           map[string][]db.Object // the objects of each schema, when set
	editor           string                 // overrides Caps.Editor ("redis")
	curDB            string
	schema           string
	failRows         error // Rows returns this error when there is a filter
	down             error // every read of a table and its structure fails with this
	downAfter        error // as down, from the next Apply on
	colCalls         atomic.Int64
	procs            []db.ProcessInfo
	killed           []string
	usersOn          bool // Caps().Users: the user-management tests
	ulist            []db.User
	pins             []*pinnedFake
	reorder          bool                        // Caps().ReorderColumns
	moveRebuilds     bool                        // Caps().MoveRebuilds
	noTx             bool                        // an engine without transactions
	plan             func(explain string) string // the answer to an EXPLAIN
	sharedKey        bool                        // Columns marks the primary key as not unique
	adminOpts        []map[string]string
	userChanges      []db.UserChange
	limit            int             // Caps().ObjectLimit
	hidden           []db.Object     // what Objects leaves out and FindObjects finds
	finds            []string        // the texts searched for
	found            db.FoundObjects // More and Partial of every answer
	failFind         error
	noSchemas        bool // an engine without schemas: Schemas is nil, the objects name none
}

func (f *fakeSession) Processes(context.Context) ([]db.ProcessInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]db.ProcessInfo(nil), f.procs...), nil
}

func (f *fakeSession) Kill(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, id)
	f.procs = nil
	return nil
}

var customerCols = []db.Column{{Name: "id", Type: "int", PK: true}, {Name: "name", Type: "text", Nullable: true}, {Name: "email", Type: "text", Nullable: true}}

func newFake() *fakeSession {
	return &fakeSession{dialect: "postgres", rows: [][]any{{int64(1), "Ann", "ann@x.io"}, {int64(2), "Bob", nil}, {int64(3), "Cy", "cy@x.io"}}}
}

func (f *fakeSession) Caps() db.Capabilities {
	return db.Capabilities{Schemas: !f.noSchemas, Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Functions: true, Transactions: !f.noTx, ProcessList: true, Editor: orStr(f.editor, "sql"), Dialect: f.dialect, DatabaseNoun: "database", Document: f.document, Users: f.usersOn, ReorderColumns: f.reorder, MoveRebuilds: f.moveRebuilds, ObjectLimit: f.limit}
}
func (f *fakeSession) ServerInfo() string         { return "Fake 1.0" }
func (f *fakeSession) Ping(context.Context) error { return nil }
func (f *fakeSession) Close() error               { return nil }
func (f *fakeSession) CurrentDatabase() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return orStr(f.curDB, "shop")
}
func (f *fakeSession) CurrentSchema() string {
	if f.noSchemas {
		return ""
	}
	return orStr(f.schema, "public")
}
func (f *fakeSession) SetSchema(_ context.Context, name string) error {
	f.schema = name
	return nil
}
func (f *fakeSession) UseDatabase(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name != f.curDB {
		f.curDB, f.schema = name, "" // as the engines do: a database opens on its own schema
	}
	return nil
}
func (f *fakeSession) Databases(context.Context) ([]string, error) {
	return []string{"shop", "other"}, nil
}
func (f *fakeSession) Schemas(context.Context) ([]string, error) {
	if f.noSchemas {
		return nil, nil
	}
	return []string{"public", "app"}, nil
}
func (f *fakeSession) SystemSchemas(context.Context) ([]string, error) {
	if f.noSchemas {
		return nil, nil
	}
	return []string{"information_schema", "pg_catalog"}, nil
}
func orStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func (f *fakeSession) ObjectTotal(context.Context) (int64, error) {
	return int64(len(f.objs) + len(f.hidden)), nil
}

func (f *fakeSession) FindObjects(_ context.Context, text string, limit int) (db.FoundObjects, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finds = append(f.finds, text)
	out := f.found
	for _, o := range f.hidden {
		if t := strings.Trim(strings.ToLower(text), "^*"); strings.Contains(strings.ToLower(o.Name), t) && len(out.Objects) < limit {
			out.Objects = append(out.Objects, o)
		}
	}
	return out, f.failFind
}

func (f *fakeSession) Objects(_ context.Context, sc string) ([]db.Object, error) {
	if f.objs != nil {
		return f.objs, nil
	}
	if f.tables != nil {
		return f.tables[sc], nil
	}
	if !f.noSchemas {
		sc = orStr(sc, "public")
	}
	return []db.Object{
		{ObjRef: db.ObjRef{Schema: sc, Name: "customers", Kind: db.KindTable}, Detail: "3 rows"},
		{ObjRef: db.ObjRef{Schema: sc, Name: "orders", Kind: db.KindTable}},
		{ObjRef: db.ObjRef{Schema: sc, Name: "recent", Kind: db.KindView}},
		{ObjRef: db.ObjRef{Schema: sc, Name: "order_count", Kind: db.KindFunction}},
	}, nil
}
func (f *fakeSession) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	f.colCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down != nil {
		return nil, f.down
	}
	cols := append([]db.Column(nil), customerCols...)
	if f.sharedKey { // ClickHouse: the primary key is a sorting key, not a unique one
		cols[0].KeyNotUnique = true
	}
	return append(cols, f.moreCols...), nil
}
func (f *fakeSession) Indexes(context.Context, db.ObjRef) ([]db.Index, error) {
	return append([]db.Index{{Name: "customers_pkey", Columns: []string{"id"}, Unique: true, Primary: true}}, f.idxs...), nil
}
func (f *fakeSession) Triggers(context.Context, db.ObjRef) ([]db.Trigger, error) {
	return []db.Trigger{{Name: "audit", Timing: "AFTER", Event: "INSERT", Statement: "FOR EACH ROW EXECUTE FUNCTION log_order()"}}, nil
}
func (f *fakeSession) ForeignKeys(context.Context, db.ObjRef) ([]db.ForeignKey, error) {
	return f.fks, nil
}
func (f *fakeSession) DDL(_ context.Context, r db.ObjRef) (string, error) {
	if r.Kind == db.KindFunction {
		return "CREATE OR REPLACE FUNCTION " + r.Name + "() RETURNS int LANGUAGE sql AS $$ SELECT 1 $$", nil
	}
	return "CREATE TABLE " + r.Name + " (id int primary key);", nil
}
func (f *fakeSession) Script(_ context.Context, k db.ScriptKind, r db.ObjRef) (string, error) {
	return fmt.Sprintf("-- %s %s", k, r.Name), nil
}

func (f *fakeSession) Rows(_ context.Context, q db.RowQuery) (*db.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastQuery = q
	if f.down != nil {
		return nil, f.down
	}
	if f.failRows != nil && len(q.Filters.Active()) > 0 {
		return nil, f.failRows
	}
	for _, s := range q.Sort {
		if s.Column == f.noSort {
			return nil, fmt.Errorf("cannot sort by %s", s.Column)
		}
		if !slices.ContainsFunc(customerCols, func(c db.Column) bool { return c.Name == s.Column }) {
			return nil, fmt.Errorf("column %q does not exist", s.Column)
		}
	}
	keep := func(name string) bool { // honour the visible-columns projection like a real driver
		if len(q.Columns) == 0 {
			return true
		}
		for _, c := range q.Columns {
			if c == name {
				return true
			}
		}
		return false
	}
	res := &db.Result{HasRows: true, Unordered: f.unordered}
	if len(q.Sort) > 0 {
		res.PageSort = f.pageSort
	}
	var idx []int
	for i, c := range customerCols {
		if keep(c.Name) {
			idx = append(idx, i)
			res.Columns = append(res.Columns, db.ResultColumn{Name: c.Name, Type: c.Type})
		}
	}
	for i, r := range f.rows {
		if i < q.Offset || (q.Limit > 0 && i >= q.Offset+q.Limit) {
			continue
		}
		row := make([]any, len(idx))
		for j, k := range idx {
			row[j] = r[k]
		}
		res.Rows = append(res.Rows, row)
		if f.document {
			res.Docs = append(res.Docs, fmt.Sprintf(`{"id":%v,"name":%q,"tags":["a","b"],"addr":{"city":"Oslo","zip":null}}`, r[0], r[1]))
		}
	}
	return res, nil
}
func (f *fakeSession) Count(_ context.Context, _ db.RowQuery, estimate bool) (db.Count, error) {
	if f.noEstimate && estimate {
		return db.Count{}, errors.New("no estimate")
	}
	return db.Count{N: int64(len(f.rows)), Exact: true}, nil
}

func (f *fakeSession) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	f.mu.Lock()
	f.execs = append(f.execs, stmt)
	f.mu.Unlock()
	if name, ok := db.UseTarget(stmt); ok {
		return &db.Result{Message: "Database changed"}, f.UseDatabase(ctx, name)
	}
	switch {
	case strings.HasPrefix(stmt, "EXPLAIN (FORMAT JSON"):
		plan := `[{"Plan":{"Node Type":"Hash Join","Total Cost":12.5,"Plan Rows":3,"Plans":[{"Node Type":"Seq Scan","Relation Name":"customers","Total Cost":1.5,"Plan Rows":3}]}}]`
		if f.plan != nil {
			plan = f.plan(stmt)
		}
		if plan == "" {
			return nil, errors.New("the plan was refused")
		}
		return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "QUERY PLAN", Type: "json"}}, Rows: [][]any{{plan}}}, nil
	case strings.Contains(stmt, "boom"):
		return nil, errors.New("syntax error near boom")
	case strings.Contains(stmt, "raise"):
		return &db.Result{Message: "NOTICE: first notice\nNOTICE: second notice"}, nil
	case strings.Contains(stmt, "sleep"):
		<-ctx.Done()
		return nil, ctx.Err()
	case strings.HasPrefix(strings.ToLower(stmt), "select * from customers"):
		if f.failSelect != nil {
			return nil, f.failSelect
		}
		res := &db.Result{HasRows: true, From: f.from}
		for _, c := range customerCols {
			res.Columns = append(res.Columns, db.ResultColumn{Name: c.Name, Type: c.Type})
		}
		for _, r := range f.rows {
			res.Rows = append(res.Rows, append([]any(nil), r...))
		}
		return res, nil
	case strings.HasPrefix(strings.ToLower(stmt), "select id, name from customers"):
		res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id", Type: "int"}, {Name: "name", Type: "text"}}}
		for _, r := range f.rows {
			res.Rows = append(res.Rows, append([]any(nil), r[:2]...))
		}
		return res, nil
	case strings.HasPrefix(strings.ToLower(stmt), "select"):
		return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "n", Type: "int"}}, Rows: [][]any{{int64(1)}, {int64(2)}}}, nil
	}
	return &db.Result{Affected: 1, Message: "1 row affected"}, nil
}

func (f *fakeSession) Plan(ch []db.Change) ([]db.Statement, error) { return db.PlanSQL(db.PG, ch) }
func (f *fakeSession) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	f.adminOpts = append(f.adminOpts, opts)
	return []db.Statement{{Text: fmt.Sprintf("-- %s %s", op, ref.Name), Empties: f.empties}}, nil
}
func (f *fakeSession) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	f.lastOld, f.lastNew = old, new
	if old == nil && f.tables != nil {
		return []db.Statement{{Text: "CREATE TABLE " + new.Name}}, nil
	}
	return []db.Statement{{Text: "ALTER TABLE " + new.Name}}, nil
}
func (f *fakeSession) Apply(_ context.Context, st []db.Statement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failApply != nil {
		return f.failApply
	}
	f.applied, f.down = append(f.applied, st), f.downAfter
	for _, s := range st { // mimic the one UPDATE the tests make
		if strings.HasPrefix(s.Text, "UPDATE") && s.Check != nil {
			for _, r := range f.rows {
				if fmt.Sprint(r[0]) == fmt.Sprint(s.Check.Args[len(s.Check.Args)-1]) { // the key comes last there
					r[1] = s.Args[0]
				}
			}
		}
	}
	return nil
}

// ---- harness ----------------------------------------------------------------------------

type harness struct {
	connected []config.Connection // every connection Connect was called with
	t         testing.TB
	a         *App
	fake      *fakeSession
	wait      time.Duration // how long pump waits for a timer: not at all, unless the test is about one
	stuck     int           // how many commands of the next pumps never end, because the test holds them back
}

func init() { cancelSettles = 0 } // the fake server ends a query at once

func newHarness(t testing.TB, mutate func(*config.Connection, *config.Config)) *harness {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Defaults()
	conn := config.Connection{Name: "shop", Driver: config.Postgres, Host: "h", Password: "pw"}
	if mutate != nil {
		mutate(&conn, &cfg)
	}
	km, err := cfg.Keymap()
	if err != nil {
		t.Fatal(err)
	}
	state, _ := store.LoadState(filepath.Join(dir, "state.json"))
	fake := newFake()
	d := &Deps{Cfg: cfg, Keys: km, Conns: []config.Connection{conn}, ConnPath: filepath.Join(dir, "connections.toml"), State: state,
		Hist: &store.History{Dir: filepath.Join(dir, "h")}, Queries: &store.Queries{Root: filepath.Join(dir, "q")},
		Connect: func(context.Context, config.Connection) (*Opened, error) {
			return &Opened{Sess: fake, Password: conn.Password}, nil
		}}
	h := &harness{t: t, a: NewApp(d), fake: fake}
	d.Connect = func(_ context.Context, c config.Connection) (*Opened, error) {
		h.connected = append(h.connected, c)
		return &Opened{Sess: fake, Password: conn.Password}, nil
	}
	h.a.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	return h
}

// pump runs cmd like Bubble Tea does (batched commands concurrently) and feeds every resulting
// message back into the app on this goroutine. It returns once every command has ended, however long the machine takes:
// only timers, unless they end within h.wait, and the h.stuck commands that the test holds back are abandoned. The timers of
// the app are all longer than a test wants to wait (a toast stays for six seconds), and nearly every key starts one.
func (h *harness) pump(cmd tea.Cmd) {
	h.t.Helper()
	type done struct {
		msg   tea.Msg
		timer bool
	}
	ended := make(chan done, 256)
	work, timers := 0, 0
	launch := func(c tea.Cmd) {
		if c == nil {
			return
		}
		timer := isTimer(c)
		if timer {
			timers++
		} else {
			work++
		}
		go func() { ended <- done{c(), timer} }()
	}
	launch(cmd)
	for work+timers > 0 {
		patience := h.wait
		switch {
		case work > h.stuck:
			patience = time.Minute // only a command that hangs takes this long
		case work > 0:
			patience = max(h.wait, 60*time.Millisecond) // for what the commands beside the held ones still send
		case h.wait == 0:
			return
		}
		select {
		case d := <-ended:
			if d.timer {
				timers--
			} else {
				work--
			}
			switch m := d.msg.(type) {
			case nil:
			case tea.BatchMsg:
				for _, c := range m {
					launch(c)
				}
			default:
				_, next := h.a.Update(m)
				launch(next)
			}
		case <-time.After(patience):
			if work > h.stuck {
				h.t.Fatalf("%d commands have not ended after %s, %d of them were expected to (harness.stuck)\n%s", work, patience, work-h.stuck, h.screen())
			}
			return
		}
	}
}

// isTimer reports whether c comes from tea.Tick: the function it returns is named after it, also where Tick is inlined.
func isTimer(c tea.Cmd) bool {
	return strings.Contains(runtime.FuncForPC(reflect.ValueOf(c).Pointer()).Name(), ".Tick.")
}

func keyMsg(s string) tea.KeyPressMsg {
	k := tea.Key{}
	for strings.Contains(s, "+") && len(s) > 1 {
		i := strings.Index(s, "+")
		switch s[:i] {
		case "ctrl":
			k.Mod |= tea.ModCtrl
		case "alt":
			k.Mod |= tea.ModAlt
		case "shift":
			k.Mod |= tea.ModShift
		}
		s = s[i+1:]
	}
	if s == "space" {
		return tea.KeyPressMsg{Code: ' ', Text: " "}
	}
	named := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "backspace": tea.KeyBackspace, "down": tea.KeyDown,
		"up": tea.KeyUp, "left": tea.KeyLeft, "right": tea.KeyRight, "delete": tea.KeyDelete, "pgdown": tea.KeyPgDown, "pgup": tea.KeyPgUp}
	if r, ok := named[s]; ok {
		k.Code = r
		return tea.KeyPressMsg(k)
	}
	r := []rune(s)[0]
	k.Code = r
	if r >= 'A' && r <= 'Z' { // as the decoder reports a capital letter
		k.Code, k.ShiftedCode = r+'a'-'A', r
		k.Mod |= tea.ModShift
	}
	if k.Mod&(tea.ModCtrl|tea.ModAlt) == 0 {
		k.Text = s
	}
	return tea.KeyPressMsg(k)
}

// press sends keys like "ctrl+d", "s", "enter" and pumps the resulting commands.
func (h *harness) press(keys ...string) {
	h.t.Helper()
	for _, k := range keys {
		_, cmd := h.a.Update(keyMsg(k))
		h.pump(cmd)
	}
}

func (h *harness) typeText(s string) {
	for _, r := range s {
		h.press(string(r))
	}
}

func (h *harness) prefix(keys ...string) { h.press(append([]string{"ctrl+d"}, keys...)...) }

func (h *harness) screen() string { return stripANSI(h.a.render()) }

func (h *harness) want(substr string) {
	h.t.Helper()
	if s := h.screen(); !strings.Contains(s, substr) {
		h.t.Fatalf("screen does not contain %q:\n%s", substr, s)
	}
}

func (h *harness) wantNot(substr string) {
	h.t.Helper()
	if s := h.screen(); strings.Contains(s, substr) {
		h.t.Fatalf("screen unexpectedly contains %q:\n%s", substr, s)
	}
}

// connect opens the first connection and waits for the sidebar to load.
func (h *harness) connect() {
	h.t.Helper()
	h.press("enter")
	if h.a.ws() == nil {
		h.t.Fatalf("no workspace after connecting:\n%s", h.screen())
	}
	h.want("customers")
}

// openCustomers opens the customers table and lands on the grid.
func (h *harness) openCustomers() {
	h.t.Helper()
	h.press("enter") // sidebar selection snaps to the first object
	h.want("ann@x.io")
}

func (f *fakeSession) Users(context.Context) ([]db.User, error) { return f.ulist, nil }

func (f *fakeSession) PlanUser(c db.UserChange) ([]db.Statement, error) {
	f.userChanges = append(f.userChanges, c)
	if c.Kind == "create" {
		return []db.Statement{{Text: "CREATE ROLE " + c.User.Name + " PASSWORD '" + c.Password + "'", Display: "CREATE ROLE " + c.User.Name + " PASSWORD '********'"}}, nil
	}
	return []db.Statement{{Text: strings.ToUpper(c.Kind) + " " + c.User.Name}}, nil
}

// pinnedFake is the dedicated connection fakeSession.Pin lends: it records what ran on it.
type pinnedFake struct {
	*fakeSession
	owner  *fakeSession
	closed atomic.Bool
	stuck  chan struct{} // Close waits for it, as it does for a statement that waits for a lock
	execs  []string
	name   string // the database a USE on this connection went to
}

func (p *pinnedFake) CurrentDatabase() string {
	p.owner.mu.Lock()
	defer p.owner.mu.Unlock()
	return orStr(p.name, orStr(p.owner.curDB, "shop"))
}

func (p *pinnedFake) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	p.execs = append(p.execs, stmt)
	if name, ok := db.UseTarget(stmt); ok {
		p.owner.mu.Lock()
		defer p.owner.mu.Unlock()
		p.name = name
		return &db.Result{Message: "Database changed"}, nil
	}
	return p.fakeSession.Exec(ctx, stmt, limit)
}
func (p *pinnedFake) Close() error {
	if p.stuck != nil {
		<-p.stuck
	}
	p.closed.Store(true)
	return nil
}

func (f *fakeSession) Pin(context.Context) (db.Session, error) {
	p := &pinnedFake{fakeSession: f, owner: f}
	f.mu.Lock()
	f.pins = append(f.pins, p)
	f.mu.Unlock()
	return p, nil
}

// cursorFake is a fakeSession that keeps a cut "select * from customers" open.
type cursorFake struct {
	*fakeSession
	curs []*fakeCursor
}

type fakeCursor struct {
	rows   [][]any
	pages  []int // the limit of every page read
	gone   string
	closed atomic.Bool
}

func (c *fakeCursor) Close() error { c.closed.Store(true); return nil }
func (c *fakeCursor) Next(_ context.Context, limit int) (*db.Result, error) {
	if c.gone != "" {
		return nil, &db.CursorGone{Why: c.gone}
	}
	c.pages = append(c.pages, limit)
	n := min(limit, len(c.rows))
	res := &db.Result{HasRows: true, Rows: c.rows[:n], Truncated: n < len(c.rows)}
	c.rows = c.rows[n:]
	return res, nil
}

func (f *cursorFake) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	res, err := f.Exec(ctx, stmt, limit)
	if err != nil || limit <= 0 || len(res.Rows) <= limit {
		return res, nil, err
	}
	c := &fakeCursor{rows: res.Rows[limit:]}
	res.Rows, res.Truncated = res.Rows[:limit], true
	f.curs = append(f.curs, c)
	return res, c, nil
}

// cursorHarness is connected to a cursorFake with n customers and shows the first two of them in a query tab.
func cursorHarness(t *testing.T, n int) (*harness, *cursorFake) {
	h := newHarness(t, nil)
	cf := &cursorFake{fakeSession: h.fake}
	for i := len(h.fake.rows); i < n; i++ {
		h.fake.rows = append(h.fake.rows, []any{int64(i + 1), fmt.Sprintf("c%d", i+1), nil})
	}
	h.a.d.Connect = func(context.Context, config.Connection) (*Opened, error) { return &Opened{Sess: cf}, nil }
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	q.limit = 2
	q.ed.SetText("select * from customers")
	h.run("run_current")
	q.focusResults = true
	return h, cf
}

func (h *harness) wantClosed(c *fakeCursor) { h.t.Helper(); h.waitClosed(&c.closed) }

func (h *harness) waitClosed(closed *atomic.Bool) {
	h.t.Helper()
	for i := 0; !closed.Load(); i++ { // closed off the UI loop
		if i > 200 {
			h.t.Fatal("still open")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
