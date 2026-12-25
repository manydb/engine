package web

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"manydb/internal/commitlog"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/menus"
	"manydb/internal/safemode"
	"manydb/internal/store"
	"manydb/internal/tools"
)

var dialects = []string{"postgres", "mysql", "clickhouse", "redis", "mongo", "sqlite", "duckdb", "mssql", "oracle", "snowflake", "bigquery", "cql", "partiql", "athena", "elasticsearch", "influxql", "influxsql"}

// ---- meta and connections ---------------------------------------------------------

func (s *Server) meta(r *http.Request) (any, error) {
	ops := map[string][]string{}
	for _, d := range dialects {
		ops[d] = db.Operators(d)
	}
	c := s.cfg()
	// The web UI runs the same prefix state machine as the terminal, so it gets the resolved bindings
	// (plugin shortcuts included), in keymap table order.
	km, conflicts, err := c.KeymapChecked(pluginBindings())
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"drivers": config.Drivers, "sslModes": config.SSLModes, "safeModes": safemode.All, "operators": ops,
		"config":             map[string]any{"general": section(c.General), "editor": section(c.Editor), "table": section(c.Table), "sidebar": section(c.Sidebar), "csv": c.CSV},
		"theme":              webTheme(c.Theme),
		"web":                map[string]any{"fontSize": c.Web.FontSize, "lineHeight": c.Web.LineHeight, "notifications": c.Web.Notifications, "autoHideScrollbars": c.Web.AutoHideScrollbars, "toolbar": nonNil(c.Web.Toolbar)},
		"security":           map[string]any{"passcode": c.Security.Passcode != "", "lockAfterMins": c.Security.LockAfterMins}, // never the hash
		"menus":              menus.All(),
		"themes":             nonNil(config.InstalledThemes()),
		"passwordCmdPresets": config.PasswordCmdPresets(),
		"version":            s.o.Version,
		"keymap":             map[string]any{"prefix": km.Prefix, "bindings": km.All()},
		"pluginConflicts":    nonNil(conflicts),          // plugin shortcuts that were skipped (a clash); never an error
		"configWarnings":     nonNil(c.Warnings),         // numbers of config.toml that were out of range and what is used instead
		"login":              s.o.Cfg.Web.Password != "", // the startup value: login and cookie auth use it too (a password change needs a restart)
		"secure":             s.o.Secure,                 // a token is required; with neither this nor login there is nothing to log out of
		"query_timeout_secs": c.General.QueryTimeoutSecs, // the client prompts keep waiting / cancel after this; /exec has no hard timeout
		"rowLimit":           c.General.RowLimit,         // /rows and /exec clamp every limit to this (a connection's override is in its session info)
		"export":             map[string]any{"filename": c.Export.Filename, "header": c.Export.Header},
	}
	for k, v := range s.metaExtra() {
		out[k] = v
	}
	return out, nil
}

func (s *Server) getConns(r *http.Request) (any, error) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if err := s.reloadConns(); err != nil { // not the old list as if nothing were wrong
		return nil, &apiErr{Code: http.StatusConflict, Msg: "connections.toml could not be read: " + err.Error()}
	}
	s.setStamp(r)
	type connOut struct {
		config.Connection
		LastConnected string `json:"lastConnected"` // RFC3339 or ""
	}
	var last map[string]time.Time
	if s.o.State != nil {
		last = s.o.State.LastConnected()
	}
	out := make([]connOut, 0, len(s.o.Conns))
	for _, c := range s.o.Conns {
		o := connOut{Connection: c}
		if t, ok := last[c.Name]; ok && !t.IsZero() {
			o.LastConnected = t.Format(time.RFC3339)
		}
		out = append(out, o)
	}
	return out, nil
}

// setStamp puts the connection files' version in the ETag header. shortcut: it is a header, not a body
// field, so the array body (and the current client) keep working; PUT checks If-Match only when sent.
func (s *Server) setStamp(r *http.Request) {
	if w := rw(r); w != nil {
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(s.stamp))))
	}
}

// putConns replaces the whole list, exactly like the TUI saves it.
func (s *Server) putConns(r *http.Request) (any, error) {
	var in *[]config.Connection
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in == nil { // empty body or null would otherwise wipe every saved connection
		return nil, bad("a JSON array of connections is required (send [] to clear)")
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	// GET publishes and PUT compares the same value: the stamp of the last successful (re)load
	if err := s.reloadConns(); err != nil {
		return nil, &apiErr{Code: http.StatusConflict, Msg: "connections.toml does not parse, so nothing can be saved until it is fixed: " + err.Error()}
	}
	if m := r.Header.Get("If-Match"); m != "" { // a tab that loaded the list before another one changed it must reload first
		cur := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(s.stamp)))
		if m != cur {
			return nil, &apiErr{Code: http.StatusConflict, Msg: "the connection list changed elsewhere; reload it and retry", Extra: map[string]any{"stamp": cur}}
		}
	}
	conns, fromSource, err := s.splitSources(*in)
	if err != nil {
		return nil, err
	}
	before := s.o.Conns
	names := map[string]bool{}
	old := map[string]config.Connection{}
	for _, c := range before {
		old[c.Name] = c
	}
	if from, to := store.Renamed(before, *in); to != "" { // the renamed entry is still that connection: what it had is compared with it
		old[to] = old[from]
	}
	for i, c := range conns {
		if names[c.Name] {
			return nil, bad("duplicate connection name %q", c.Name)
		}
		names[c.Name] = true
		// an entry that comes back as it is stored is kept and not checked: one this version cannot use (the driver of
		// a newer version, a typo made by hand) must not block a change to the others
		if o, ok := old[c.Name]; ok && config.SameSaved(c, o) {
			conns[i] = o
			continue
		}
		conns[i].Unusable = "" // the server's own note: a changed entry passes Validate, so it can be used
		if err := c.Validate(); err != nil {
			return nil, bad("%v", err)
		}
		// password_cmd and bootstrap run on the server: only the file may introduce them.
		// A copy of a stored connection introduces nothing.
		same := func(o config.Connection) bool {
			return c.PasswordCmd == o.PasswordCmd && slices.Equal(c.Bootstrap, o.Bootstrap)
		}
		if o, known := old[c.Name]; !same(o) && (known || !slices.ContainsFunc(before, same)) {
			return nil, bad("%q: password_cmd and bootstrap can only be edited in connections.toml", c.Name)
		}
		if err := checkTools(c, old[c.Name]); err != nil {
			return nil, err
		}
		if err := s.checkKeychain(c); err != nil {
			return nil, err
		}
		if err := config.LeavesKeychain(old[c.Name], c); err != nil {
			return nil, bad("%v", err)
		}
		// hex only, as the colour menu (setColor) and the terminal (lipgloss) take no CSS names;
		// only a changed colour is checked, so a hand-edited file does not block saving the rest of the list
		if c.Color != old[c.Name].Color && !colorRe.MatchString(c.Color) {
			return nil, bad("%q: Use a colour code like #7aa2f7.", c.Name)
		}
	}
	if err := config.StashSecrets(conns); err != nil {
		return nil, bad("%v", err)
	}
	if s.o.ConnPath != "" {
		if err := config.SaveConnections(s.o.ConnPath, conns); err != nil {
			return nil, err
		}
		s.stamp = s.connStamp()
	}
	s.o.Conns = append(conns, fromSource...)
	s.setStamp(r)
	return nil, s.listChanged(before, *in)
}

// listChanged makes what is stored per connection, and the open sessions, follow a saved change of the list.
func (s *Server) listChanged(before, after []config.Connection) error {
	err := store.Kept{State: s.o.State, Hist: s.o.Hist, Chats: s.chats(), Config: s.configPath(), Data: config.DataDir()}.ListChanged(before, after)
	if from, to := store.Renamed(before, after); to != "" {
		if r, _ := s.schedules(); r != nil {
			r.Renamed(from, to)
		}
	}
	s.followConns(before, after)
	return err
}

// followConns gives the open sessions of a renamed connection its new name. One whose connection was deleted, or leads elsewhere
// now, goes on under a name no connection has (as a workspace of the terminal does): what it stores from here on is not for the
// connection that has its name now, or gets it later. A session that is still on the connection's place takes over a stricter safe
// mode and read_only at once, also when it counts as edited, because its driver session was opened without the read_only or masks.
func (s *Server) followConns(before, after []config.Connection) {
	from, to := store.Renamed(before, after)
	find := func(name string) *config.Connection {
		if i := slices.IndexFunc(after, func(c config.Connection) bool { return c.Name == name }); i >= 0 {
			return &after[i]
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.left.Load() != nil {
			continue
		}
		conn := ss.connection()
		name, seen := s.o.State.NameNow(conn.Name, ss.renames) // the log knows it also when more than one thing changed
		c := find(name)
		if t := find(to); c == nil && t != nil && name == from && config.SamePlace(conn, *t) { // by hand, in the file
			name, c = to, t
		}
		if ss.renames = seen; name != conn.Name {
			ss.named.Store(&name)
		}
		same := c != nil && config.OpensLike(conn, *c)
		if c != nil && config.SamePlace(conn, *c) {
			i := slices.IndexFunc(before, func(b config.Connection) bool { return b.Name == conn.Name })
			ss.tighten(*c, i < 0 || before[i].SafeMode != c.SafeMode)
		}
		if same {
			continue
		}
		how, aside := "deleted", name
		if c != nil {
			how = "edited"
		}
		if c != nil || name == conn.Name {
			aside = store.Aside(name)
		}
		ss.left.Store(&how)
		ss.named.Store(&aside)
	}
}

// tighten takes over the safe mode (when it changed: else it was lowered for this session only) and read_only of the saved
// connection where they are stricter than the session's.
func (ss *session) tighten(c config.Connection, level bool) {
	lvl, _ := safemode.Parse(cmp.Or(c.SafeMode, ss.srv.o.Cfg.General.DefaultSafeMode)) // an unknown one is Safe Mode 2
	if level {
		ss.mu.Lock()
		ss.level = safemode.Stricter(ss.level, lvl)
		ss.mu.Unlock()
	}
	if c.ReadOnly {
		ss.locked.Store(true)
	}
}

// readOnly: the connection is read-only, or was made so after the session was opened.
func (ss *session) readOnly() bool { return ss.conn.ReadOnly || ss.locked.Load() }

// checkKeychain (connMu held): a connection may ask for a new keychain entry or keep one a saved connection has, not name another.
func (s *Server) checkKeychain(c config.Connection) error {
	if c.Keychain == "" || c.Keychain == config.KeychainNew || slices.ContainsFunc(s.o.Conns, func(o config.Connection) bool { return o.Keychain == c.Keychain }) {
		return nil
	}
	return bad("%q: no saved connection has the keychain entry %q", c.Name, c.Keychain)
}

func (s *Server) testConn(r *http.Request) (any, error) {
	var req struct {
		config.Connection
		AskedPassword string `json:"askedPassword"` // the typed password for a password = "ask" connection
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	c := req.Connection
	if err := c.Validate(); err != nil {
		return nil, bad("%v", err)
	}
	// The body is a whole connection: it must not be able to run a program on the server.
	if c.PasswordCmd != "" || len(c.Bootstrap) > 0 {
		return nil, bad("password_cmd and bootstrap are not accepted in a test; save the connection and open it")
	}
	s.connMu.Lock()
	err := s.checkKeychain(c)
	s.connMu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := askPassword(&c, req.AskedPassword); err != nil {
		return nil, err
	}
	o, err := s.o.Connect(r.Context(), c)
	if err != nil {
		return nil, notOpened(err)
	}
	defer o.Close()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := o.Sess.Ping(ctx); err != nil {
		return nil, bad("%v", err)
	}
	return map[string]any{"ok": true, "serverInfo": o.Sess.ServerInfo()}, nil
}

// notOpened is the answer for a connection that did not open; advice is the sentence about what to check, when there is one.
func notOpened(err error) error {
	e := &apiErr{Code: http.StatusBadRequest, Msg: err.Error()}
	if s := db.AdviceOf(err); s != "" {
		e.Extra = map[string]any{"advice": s}
	}
	return e
}

// askPassword fills in the typed password of a password = "ask" connection, or asks the client for it.
func askPassword(c *config.Connection, pw string) error {
	if c.Password != config.PasswordAsk {
		return nil
	}
	if pw == "" {
		return &apiErr{Code: http.StatusUnprocessableEntity, Msg: "this connection asks for its password", Extra: map[string]any{"passwordRequired": true}}
	}
	c.Password = pw
	return nil
}

// parseConnURL turns a connection URL, or the path of a SQLite or DuckDB file on this machine, into a Connection. The error text never echoes the URL.
func (s *Server) parseConnURL(r *http.Request) (any, error) {
	var in struct{ URL string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if strings.Contains(in.URL, "://") {
		c, err := config.ParseURL(strings.TrimSpace(in.URL))
		if err != nil {
			return nil, bad("%s", redactURL(err.Error(), in.URL))
		}
		return c, nil
	}
	c, err := config.ParseTarget(strings.TrimSpace(in.URL)) // a path is named in its error
	if err != nil {
		return nil, bad("%v", err)
	}
	return c, nil
}

// formatConnURL is the inverse: Connection -> {"url"} (includes the password, like "Copy as URL").
func (s *Server) formatConnURL(r *http.Request) (any, error) {
	var c config.Connection
	if err := decode(r, &c); err != nil {
		return nil, err
	}
	return map[string]string{"url": c.FormatURL()}, nil
}

// redactURL drops the raw URL (which may hold a password) from a parser error message.
func redactURL(msg, raw string) string {
	if raw = strings.TrimSpace(raw); raw != "" {
		msg = strings.ReplaceAll(msg, raw, "<url>")
	}
	return msg
}

// ---- sessions ---------------------------------------------------------------------

func (ss *session) info() map[string]any {
	sess := ss.o.Sess
	_, setsSchema := sess.(db.SchemaSetter) // without it the sidebar shows another schema and the session stays in its own, as in the terminal
	return map[string]any{
		"id": ss.id, "name": ss.name(), "driver": ss.conn.Driver, "caps": capsFor(sess.Caps()), "refused": ss.refused(), "serverInfo": sess.ServerInfo(),
		"encoding": ss.conn.Encoding, "database": sess.CurrentDatabase(), "schema": sess.CurrentSchema(), "schemaFixed": sess.Caps().Schemas && !setsSchema,
		"level": ss.lvl(), "levelLabel": ss.lvl().Label(), "rowLimit": ss.rowLimit(),
		"color": ss.color(), "tag": ss.conn.Tag, "readOnly": ss.readOnly(), "open": ss.conn.Open, "pinnable": isPinner(sess),
		"host": ss.conn.Host, "port": ss.conn.EffectivePort(), "user": ss.conn.User, "sslMode": ss.conn.SSLMode, "ssh": ss.conn.SSH != nil && ss.conn.SSH.Host != "", "place": ss.conn.Place(),
	}
}

func (s *Server) openSession(r *http.Request) (any, error) {
	var req struct{ Name, Password string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	s.connMu.Lock()
	s.reloadConns()
	s.connMu.Unlock()
	c, ok := s.findConn(req.Name)
	if !ok {
		return nil, bad("no saved connection named %q", req.Name)
	}
	if err := c.CheckUsable(); err != nil {
		return nil, bad("%v", err)
	}
	if err := askPassword(&c, req.Password); err != nil {
		return nil, err
	}
	ss, err := s.newSession(r.Context(), c)
	if err != nil {
		return nil, notOpened(err)
	}
	if s.o.State != nil { // sort "recent" in both UIs
		_ = s.o.State.TouchConnected(c.Name)
	}
	if c.Open != nil { // a URL's open target applies to this connect only
		s.connMu.Lock()
		for i := range s.o.Conns {
			if s.o.Conns[i].Name == c.Name {
				s.o.Conns[i].Open = nil
			}
		}
		s.connMu.Unlock()
	}
	for _, st := range c.Bootstrap { // the driver ran them while it opened the connection; a failing one refused it
		ss.record(st, "bootstrap", 0, "")
	}
	return ss.info(), nil
}

// closeSession is not wrapped in withSession: close waits for in-flight handlers, which would include itself.
func (s *Server) closeSession(r *http.Request) (any, error) {
	s.mu.Lock()
	ss := s.sessions[r.PathValue("id")]
	delete(s.sessions, r.PathValue("id"))
	s.mu.Unlock()
	if ss == nil {
		return nil, &apiErr{Code: http.StatusNotFound, Msg: "no such session (it was closed or the server restarted)"}
	}
	ss.close()
	return nil, nil
}

func (s *Server) ping(ss *session, r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	return nil, ss.o.Sess.Ping(ctx)
}

func (s *Server) databases(ss *session, r *http.Request) (any, error) {
	ctx, cancel := ss.ctx(r)
	defer cancel()
	l, err := ss.o.Sess.Databases(ctx)
	return map[string]any{"databases": l, "current": ss.o.Sess.CurrentDatabase()}, err
}

func (s *Server) useDatabase(ss *session, r *http.Request) (any, error) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	unlock, err := ss.lockDatabase()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ss.o.Sess.UseDatabase(ctx, req.Name); err != nil {
		return nil, bad("%v", err)
	}
	ss.resetCaches()
	return ss.info(), nil
}

// useSchema makes req.Name the session's current schema (db.SchemaSetter), as the terminal's sidebar switch does:
// the editor, search, Open anything and completion then work in it, and info().schema survives a reload.
func (s *Server) useSchema(ss *session, r *http.Request) (any, error) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if !ss.o.Sess.Caps().Schemas || strings.TrimSpace(req.Name) == "" {
		return nil, bad("this connection has no schemas to switch to")
	}
	set, ok := ss.o.Sess.(db.SchemaSetter)
	if !ok {
		return nil, bad("%s cannot switch the current schema", ss.conn.Driver)
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	unlock, err := ss.lockDatabase() // the rest of a script that runs would go to the tables of the new schema
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := set.SetSchema(ctx, req.Name); err != nil {
		return nil, bad("%v", err)
	}
	return ss.info(), nil
}

func (s *Server) schemas(ss *session, r *http.Request) (any, error) {
	ctx, cancel := ss.ctx(r)
	defer cancel()
	l, err := ss.o.Sess.Schemas(ctx)
	out := map[string]any{"schemas": l, "current": ss.o.Sess.CurrentSchema()}
	if err == nil && s.cfg().Sidebar.LoadSystemSchemas { // apart from the others: only the sidebar shows the server's own
		out["system"], err = db.SystemSchemas(ctx, ss.o.Sess)
	}
	return out, err
}

func (s *Server) objects(ss *session, r *http.Request) (any, error) {
	ctx, cancel := ss.ctx(r)
	defer cancel()
	l, err := ss.o.Sess.Objects(ctx, r.URL.Query().Get("schema"))
	return l, err
}

// findMax bounds one answer of findObjects; the page asks for fewer.
const findMax = 1000

// findObjects searches the server's names for ?text=, for an engine whose object list can be cut (Caps.ObjectLimit).
// The page drops the request when the text changes, which ends the search.
func (s *Server) findObjects(ss *session, r *http.Request) (any, error) {
	f, ok := db.Finder(ss.o.Sess)
	if !ok {
		return nil, bad("%s lists all its objects", ss.conn.Driver)
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > findMax {
		limit = findMax
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	return f.FindObjects(ctx, r.URL.Query().Get("text"), limit)
}

// objectTotal is how many objects there are, for the same engines: the list says how many of them it shows.
func (s *Server) objectTotal(ss *session, r *http.Request) (any, error) {
	f, ok := db.Finder(ss.o.Sess)
	if !ok {
		return nil, bad("%s lists all its objects", ss.conn.Driver)
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	n, err := f.ObjectTotal(ctx)
	return map[string]int64{"total": n}, err
}

func refFrom(r *http.Request) db.ObjRef {
	q := r.URL.Query()
	return db.ObjRef{Schema: q.Get("schema"), Name: q.Get("name"), Kind: db.Kind(q.Get("kind")), Args: q.Get("args")}
}

// object serves per-object metadata: /object/{columns|indexes|triggers|fks|ddl|definition|trigger|script}?schema=&name=&kind=&args=
func (s *Server) object(ss *session, r *http.Request) (any, error) {
	ctx, cancel := ss.ctx(r)
	defer cancel()
	ref, sess := refFrom(r), ss.o.Sess
	if ref.Name == "" {
		return nil, bad("name is required")
	}
	switch what := r.PathValue("what"); what {
	case "columns": // opening or reloading a table: another client may have changed it, so the server is asked again
		ss.mu.Lock()
		delete(ss.colCache, ref)
		ss.mu.Unlock()
		return ss.columns(ctx, ref)
	case "indexes":
		return sess.Indexes(ctx, ref)
	case "triggers":
		return sess.Triggers(ctx, ref)
	case "fks":
		return sess.ForeignKeys(ctx, ref)
	case "ddl":
		t, err := sess.DDL(ctx, ref)
		return map[string]string{"text": t}, err
	case "definition": // the DDL as a script that replaces the object, for the editor
		t, err := sess.DDL(ctx, ref)
		if err != nil {
			return nil, err
		}
		return map[string]string{"text": db.EditableDDL(sess.Caps().Dialect, ref, t)}, nil
	case "trigger": // the script that replaces the table's trigger ?trigger=, or that creates one when it is empty
		dialect, name := sess.Caps().Dialect, r.URL.Query().Get("trigger")
		if name == "" {
			return map[string]string{"text": db.NewTriggerSQL(dialect, ref)}, nil
		}
		list, err := sess.Triggers(ctx, ref)
		if err != nil {
			return nil, err
		}
		for _, t := range list {
			if t.Name == name {
				return map[string]string{"text": db.TriggerSQL(dialect, ref, t)}, nil
			}
		}
		return nil, bad("no trigger %q on %s", name, ref.Name)
	case "script":
		t, err := sess.Script(ctx, db.ScriptKind(r.URL.Query().Get("script")), ref)
		return map[string]string{"text": t}, err
	default:
		return nil, bad("unknown object view %q", what)
	}
}

// ---- rows, count, exec -------------------------------------------------------------

type colJSON struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	PK       bool   `json:"pk,omitempty"`
	Auto     bool   `json:"auto,omitempty"`     // the server gives a new row its value (db.ServerFills)
	Computed bool   `json:"computed,omitempty"` // the server refuses a value for it (db.Column.Generated)
}

type resultJSON struct {
	ResultID   string      `json:"resultId,omitempty"`
	Columns    []colJSON   `json:"columns"`
	Cells      [][]*string `json:"cells"`
	Docs       []string    `json:"docs,omitempty"`
	Affected   int64       `json:"affected"`
	HasRows    bool        `json:"hasRows"`
	Message    string      `json:"message,omitempty"`
	DurationMs int64       `json:"durationMs"`
	Truncated  bool        `json:"truncated"`
	Editable   bool        `json:"editable"`
	Unordered  string      `json:"unordered,omitempty"` // a table page without a fixed order: what to tell the user
	PageSort   string      `json:"pageSort,omitempty"`  // a table page that is sorted only by itself: what to tell the user
	Table      *tableInfo  `json:"table,omitempty"`     // exec results: the table an editable SELECT reads (see editableResult)
	Next       string      `json:"next,omitempty"`      // a table page: rowsReq.At for the page after it
	Prev       string      `json:"prev,omitempty"`      // and for the one before it
	Walked     *db.Walked  `json:"walked,omitempty"`    // the page was found by its key: what is known of its place
	DocsLeft   bool        `json:"docsLeft,omitempty"`  // Docs was left out for its size: see rowsReq
	CutID      string      `json:"cutId,omitempty"`     // some cells are cut: the kept result that has them whole (see cut_cells.go)
	Shown      shownCells  `json:"shown,omitempty"`
	NotText    cellMarks   `json:"notText,omitempty"` // the cells whose text is not UTF-8
	IsText     cellMarks   `json:"isText,omitempty"`  // the cells that are a text which can read like binary data
	rows       [][]any     // in place of Cells: written cell by cell, see result_stream.go
}

// toJSON renders cells with sentText; SQL NULL stays JSON null.
func toJSON(res *db.Result, dialect string, meta []db.Column) resultJSON {
	pk, computed, filled := map[string]bool{}, map[string]bool{}, db.ServerFills(dialect, meta)
	for _, c := range meta {
		if c.PK {
			pk[c.Name] = true
		}
		computed[c.Name] = c.Generated()
	}
	out := resultJSON{
		Columns: make([]colJSON, len(res.Columns)), Cells: make([][]*string, len(res.Rows)), Docs: res.Docs,
		Affected: res.Affected, HasRows: res.HasRows, Message: res.Message,
		DurationMs: res.Duration.Milliseconds(), Truncated: res.Truncated,
	}
	for i, c := range res.Columns {
		out.Columns[i] = colJSON{Name: c.Name, Type: c.Type, PK: pk[c.Name], Auto: filled[c.Name], Computed: computed[c.Name]}
	}
	for i, row := range res.Rows {
		cells := make([]*string, len(row))
		for j, v := range row {
			if !db.IsNull(v) {
				t := sentText(v)
				cells[j] = &t
			}
		}
		out.Cells[i] = cells
	}
	out.Shown, out.NotText, out.IsText = shownOf(res), notTextOf(res.Rows), isTextOf(res.Rows)
	return out
}

// shownCells are the texts of the cells that do not read as they are sent: geometries (db.GeomText), by row and column.
type shownCells map[int]map[int]string

// largeShown: only the start of a longer text is sent, with … behind it. The grid shows no more, and it cannot be taken for the value.
const largeShown = 64 << 10

func shownOf(res *db.Result) shownCells {
	var out shownCells
	for i, row := range res.Rows {
		for j, v := range row {
			typ := ""
			if j < len(res.Columns) {
				typ = res.Columns[j].Type
			}
			s, ok := db.GeomText(v, typ)
			if !ok {
				continue
			}
			if len(s) > largeShown {
				s = s[:2000] + "…" // digits and brackets: no character is cut in two
			}
			if out == nil {
				out = shownCells{}
			}
			if out[i] == nil {
				out[i] = map[int]string{}
			}
			out[i][j] = s
		}
	}
	return out
}

// part is the cells of n rows from row from on, which is row 0 of it.
func (c shownCells) part(from, n int) shownCells {
	out := shownCells{}
	for i := range n {
		if row, ok := c[from+i]; ok {
			out[i] = row
		}
	}
	return out
}

// sentText is a cell as the browser gets it. JSON holds only Unicode: a text that is not UTF-8 goes as \x and hex digits, as binary data does.
func sentText(v any) string { return db.FormatValue(db.Unicode(v)) }

// cellMarks are the columns of some cells, by row.
type cellMarks map[int][]int

// notTextOf marks the texts that are not UTF-8: what the page has for them reads like binary data, or like a text that itself reads \x…
func notTextOf(rows [][]any) cellMarks {
	return marksOf(rows, func(s string) bool { return !utf8.ValidString(s) })
}

// isTextOf marks the other texts that can read like binary data: SQLite takes the text \x00ff in a BLOB column, and the page has the same for
// the bytes 00ff. One with more backslashes is marked too, because the page takes one of them away from what another program copied.
func isTextOf(rows [][]any) cellMarks {
	return marksOf(rows, func(s string) bool { return strings.HasPrefix(s, `\`) && utf8.ValidString(s) })
}

// marksOf marks the texts that is says yes to.
func marksOf(rows [][]any, is func(string) bool) cellMarks {
	var out cellMarks
	for i, row := range rows {
		for j, v := range row {
			if s, ok := v.(string); ok && is(s) {
				if out == nil {
					out = cellMarks{}
				}
				out[i] = append(out[i], j)
			}
		}
	}
	return out
}

// part is the marks of n rows from row from on, which is row 0 of it.
func (c cellMarks) part(from, n int) cellMarks {
	out := cellMarks{}
	for i := range n {
		if cols, ok := c[from+i]; ok {
			out[i] = cols
		}
	}
	return out
}

type rowsReq struct {
	Ref     db.ObjRef
	Filters db.FilterSet
	Sort    []db.Sort
	Columns []string
	Limit   int
	Offset  int
	At      string // Next or Prev of the answer for the page beside this one: finds the page by a key, and Offset only numbers its rows
	// The documents hold every value once more, for views that are rarely open. LeaveLargeDocs: answer docsLeft instead of
	// more than largeDocs of them. OnlyDocs: the documents of the page and nothing else, for that view.
	LeaveLargeDocs, OnlyDocs bool
	CutCells                 bool // send large binary values cut, see cut_cells.go
}

const largeDocs = 1 << 20

func (q rowsReq) query() db.RowQuery {
	return db.RowQuery{ObjRef: q.Ref, Filters: q.Filters, Sort: q.Sort, Columns: q.Columns, Limit: q.Limit, Offset: q.Offset, At: db.ParsePageKey(q.At), AsStored: true}
}

func (s *Server) rows(ss *session, r *http.Request) (any, error) {
	var req rowsReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Ref.Name == "" {
		return nil, bad("ref.name is required")
	}
	asked := req.Limit
	req.Limit = ss.clampLimit(req.Limit) // never above the configured limit
	ctx, cancel := ss.ctx(r)
	defer cancel()
	// columns first: Any-column filters and the PK flags need them
	cols, cerr := ss.columns(ctx, req.Ref)
	q := req.query()
	res, err := db.ReadPage(ctx, ss.o.Sess, q)
	if err != nil {
		return nil, bad("%v", err)
	}
	if req.OnlyDocs {
		return resultJSON{Columns: []colJSON{}, Docs: res.Docs, HasRows: res.HasRows, rows: [][]any{}}, nil
	}
	next, prev := res.Beside(false).Text(), res.Beside(true).Text()
	left := req.LeaveLargeDocs && valueBytes(nil, res.Docs) > largeDocs
	if left {
		res.Docs = nil
	}
	head := *res
	head.Rows = nil
	out := toJSON(&head, ss.o.Sess.Caps().Dialect, cols)
	out.rows, out.Shown, out.NotText, out.IsText, out.DocsLeft = nonNil(res.Rows), shownOf(res), notTextOf(res.Rows), isTextOf(res.Rows), left
	if out.Next, out.Prev = next, prev; res.Walked != nil {
		if out.Walked = res.Walked; res.Walked.Offset == 0 { // the first page is where the table begins, whatever is added before these rows
			q.Offset, q.At = 0, nil
		}
	}
	// the clamp cut the client's request short: a full page means the row limit hid the rest
	if req.Limit > 0 && (asked <= 0 || asked > req.Limit) && len(res.Rows) >= req.Limit {
		out.Truncated = true
	}
	// like the TUI: only plain tables with a primary key are editable (a key-less WHERE can hit many rows)
	if cerr == nil && !ss.readOnly() && !ss.o.Sess.Caps().NoEdit && res.HasRows && req.Ref.Kind == db.KindTable && !db.SystemTables(ss.o.Sess.Caps().Dialect, req.Ref.Schema) && hasPK(cols) {
		out.Editable = true
		out.ResultID = ss.put(&cached{ref: req.Ref, cols: cols, page: q, res: res})
	}
	if req.CutCells {
		key := make([]bool, len(out.Columns))
		for i, c := range out.Columns {
			key[i] = c.PK
		}
		var cut bool
		if out.rows, cut = cutCells(out.rows, key); cut {
			if out.CutID = out.ResultID; out.CutID == "" { // kept for its values only: without a ref it cannot be edited
				out.CutID = ss.put(&cached{res: &db.Result{Columns: res.Columns, Rows: res.Rows}})
			}
		}
	}
	if res.Unordered {
		out.Unordered = db.UnorderedNote
	}
	out.PageSort = res.PageSort
	if cerr != nil { // "no primary key" and "the column details failed" must not look the same
		out.Message = "column details could not be read (" + cerr.Error() + "), so rows cannot be edited here"
	}
	return out, nil
}

func hasPK(cols []db.Column) bool {
	for _, c := range cols {
		if c.PK {
			return true
		}
	}
	return false
}

func (s *Server) count(ss *session, r *http.Request) (any, error) {
	var req struct {
		Ref      db.ObjRef
		Filters  db.FilterSet
		Estimate bool
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Ref.Name == "" { // as /rows
		return nil, bad("ref.name is required")
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	n, err := ss.o.Sess.Count(ctx, db.RowQuery{ObjRef: req.Ref, Filters: req.Filters}, req.Estimate)
	if err != nil {
		return nil, bad("%v", err)
	}
	return map[string]any{"n": n.N, "exact": n.Exact}, nil
}

type execItem struct {
	Stmt     string `json:"stmt"`
	Label    string `json:"label,omitempty"` // from a leading "-- name:" (or label: / tab:) comment: the result tab's title
	Error    string `json:"error,omitempty"`
	Cursor   string `json:"cursor,omitempty"`   // a cut result that is still open: POST .../exec/page reads on in it
	NoticeID string `json:"noticeId,omitempty"` // GET .../notices/{id}: the server notices (PostgreSQL RAISE NOTICE)
	resultJSON
	more []execItem // the results after the first one of a statement that answers with several
	halt bool       // the statement that failed decides where the ones after it look for their tables
	note string     // what was done about a failure (db.DropFailedCopy)
}

// after ends statement i of n: it adds what the reader has to know, and answers whether the rest is left out.
func (it *execItem) after(ss *session, run execRun, i, n int) (stop bool) {
	if it.Error == "" {
		if note := db.LostSetting(ss.o.Sess.Caps().Dialect, []db.Stmt{{Text: it.Stmt}}); note != "" && i == n-1 && (run.pin == "" || run.auto) {
			it.Message = strings.TrimSpace(it.Message + "\n" + note)
		}
		return false
	}
	stop = it.halt && i < n-1
	if hint := ss.srv.paramsHint(ss.capsOf(cmp.Or(run.pin, run.tab)).Lexer(), it.Stmt, it.Error); hint != "" {
		it.Error += "\n" + hint
	}
	if stop {
		it.Error += "\n" + db.NotRun(ss.o.Sess.Caps().Dialect, it.Stmt, n-1-i)
	}
	if it.note != "" {
		it.Error += "\n" + it.note
	}
	return stop || ss.srv.o.Cfg.Editor.ReturnOnError // otherwise later statements still run, each with its own error tab
}

// writesOf are the statements of ran that wrote, so that the page can read the open tables again that they name: the beginning of
// each, which has the name of the table, and no more than a hundred different ones. undone: a rollback took back what was
// written before it, also by an earlier run.
func writesOf(caps db.Capabilities, ran []string) (out []string, undone bool) {
	const begin = 2000
	seen := map[string]bool{}
	out = []string{}
	for _, s := range ran {
		if db.TxVerb(caps.Dialect, s) < 0 && !db.IsCommit(caps.Lexer(), s) {
			out, undone, seen = []string{}, true, map[string]bool{}
			continue
		}
		if s = strings.TrimSpace(s); len(s) > begin {
			s = strings.ToValidUTF8(s[:begin], "")
		}
		if key := s[:min(len(s), 60)]; len(out) < 100 && !seen[key] && !db.IsReadOnly(caps.Lexer(), s) {
			seen[key], out = true, append(out, s)
		}
	}
	return out, undone
}

// execPrep decodes an exec request and does everything before the first statement runs:
// split, bind parameters, safe-mode gate, row limit. Shared by /exec and /exec/stream.
// execRun is how a prepared batch runs: on a pinned tab's connection (pin, "" = the pool), auto when BEGIN pinned it.
type execRun struct {
	tab    string // the query tab that may keep cursors open, "" = none
	pin    string
	auto   bool
	before string     // the statement of this run that was sent last
	secret bool       // the tab begins with "-- sensitive": the history does not keep its statements
	name   string     // of this run, from the page: it asks for the run's note under it
	late   *lateRun   // set by startRun
	once   db.Session // the connection of a request that names no tab, given back when the batch is over

	release func() // ends the use of the pinned connection; call it when the batch is over
}

// done reports the tab's pin and transaction state after ran (the statements that were sent) for the response.
func (x execRun) done(ss *session, ran []string) map[string]any {
	pinned, inTx := ss.afterRun(x.pin, x.auto, ran)
	// USE changes the session's database: the page learns it here
	out := map[string]any{"pinned": pinned, "inTx": inTx, "autoPinned": x.auto && pinned, "database": ss.o.Sess.CurrentDatabase(), "schema": ss.o.Sess.CurrentSchema()}
	out["objects"] = slices.ContainsFunc(ran, func(s string) bool { return db.ChangesObjects(ss.o.Sess.Caps().Dialect, s) }) // the page reads its lists again
	out["wrote"], out["undone"] = writesOf(ss.o.Sess.Caps(), ran)
	if x.once != nil && db.InTx(x.once, db.TxAfter(ss.o.Sess.Caps().Dialect, false, ran)) {
		out["rolledBack"] = true // release closes the connection, and no later request could have reached the transaction
	}
	ss.trouble(out)
	return out
}

// trouble adds to an answer that the history cannot be written, once until it can again.
func (ss *session) trouble(out map[string]any) {
	if h := ss.srv.o.Hist; h != nil {
		if m := h.Trouble(); m != "" {
			out["trouble"] = m
			ss.srv.con.add(ss.name(), "ERROR: "+m)
		}
	}
}

func (s *Server) execPrep(ss *session, r *http.Request) (stmts []db.Stmt, limit int, sess db.Session, run execRun, err error) {
	var req struct {
		Text        string
		Limit       int // 0 = the connection's row limit, <0 = no limit
		Current     bool
		Offset      int // cursor, with Current
		Confirmed   bool
		Password    string
		Vars        map[string]string       // query parameter values; nil = ask when the statements have any
		VarTypes    map[string]db.ValueType // "text" or "number" for the values that the dialog was told the type of
		ParamFormat string                  // overrides [editor] param_format for this run (the Variables dialog's picker)
		Pin         string                  // a query tab's id: its statements run on one dedicated connection (see session.pinned)
		Tab         string                  // the query tab's pin id even when it is not pinned: BEGIN pins it (session.autoPin), and its results may stay open
		Sensitive   bool                    // the tab begins with "-- sensitive": its statements are not written to the history
		Run         string                  // the page's own name for this run: after a cancel it asks for what became of it (execLate)
		Syntax      string                  // Mongo: "shell" | "command" | "" (either, told apart by a leading "{")
	}
	if err := decode(r, &req); err != nil {
		return nil, 0, nil, run, err
	}
	if err := ss.lostTx(req.Pin); err != nil { // before the gate: there is nothing to confirm
		return nil, 0, nil, run, err
	}
	dialect := ss.o.Sess.Caps().Dialect
	if err := checkSyntax(dialect, req.Syntax, req.Text); err != nil {
		return nil, 0, nil, run, err
	}
	caps := ss.capsOf(cmp.Or(req.Pin, req.Tab))
	stmts = db.Split(caps.Lexer(), req.Text)
	if req.Current {
		st, ok := db.StatementAt(stmts, req.Offset)
		if !ok {
			return nil, 0, nil, run, bad("no statement at the cursor")
		}
		stmts = []db.Stmt{st}
	}
	if len(stmts) == 0 {
		return nil, 0, nil, run, bad("nothing to run")
	}
	stmts = db.FinishRoutineSwap(dialect, stmts) // as the terminal: the edit script of a MySQL routine ends under its own name
	if stmts, err = ss.srv.bindParams(r.Context(), caps, ss.o.Sess, stmts, req.Vars, req.VarTypes, req.ParamFormat); err != nil {
		return nil, 0, nil, run, err
	}
	gated := make([]db.Statement, len(stmts))
	shown := make([]string, len(stmts))
	for i, st := range stmts {
		gated[i], shown[i] = db.Statement{Text: st.Text}, st.Text
	}
	if err := ss.readOnlyViolationAs(caps.Lexer(), gated); err != nil {
		return nil, 0, nil, run, err
	}
	g := ss.gateAs(caps.Lexer(), gated)
	if err := ss.check(g, req.Confirmed, req.Password); err != nil {
		if ae, ok := err.(*apiErr); ok {
			ae.Extra["statements"] = shown
			if req.Pin != "" { // a typed USE moves only the tab's own connection: the question names where that one is
				if sess, perr := ss.pinned(req.Pin); perr == nil {
					ae.Extra["on"] = map[string]string{"database": sess.CurrentDatabase(), "schema": sess.CurrentSchema()}
				}
			}
		}
		return nil, 0, nil, run, err
	}
	limit = ss.clampLimit(req.Limit)
	run.name, run.secret = req.Run, req.Sensitive
	if run.tab = req.Tab; run.tab != "" {
		ss.closeCursors(run.tab)
	}
	run.pin, run.auto = ss.autoPin(req.Tab, req.Pin, stmts)
	if sess, run.release, err = ss.usePin(run.pin); err != nil {
		return nil, 0, nil, run, err
	}
	if pn, ok := ss.o.Sess.(db.Pinner); ok && run.pin == "" && req.Tab == "" && db.OneConnection(dialect, stmts) {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		p, err := pn.Pin(ctx)
		if err != nil {
			return nil, 0, nil, run, bad("keep one connection for these statements: %v", err)
		}
		sess, run.once, run.release = p, p, func() { p.Close() }
	}
	return stmts, limit, sess, run, nil
}

// query sends one statement; the cursor is non-nil when tab may keep the cut result open.
func (ss *session) query(r *http.Request, sess db.Session, stmt string, limit int, tab string) (*db.Result, db.Cursor, error) {
	ctx, cancel := ss.ctxNoTimeout(r) // the client's keep-waiting/cancel prompt replaces the hard timeout
	defer cancel()
	if tab != "" && sess == ss.o.Sess {
		return db.ExecCursor(ctx, sess, stmt, limit)
	}
	res, err := sess.Exec(ctx, stmt, limit)
	return res, nil, err
}

// maxEditablePerBatch caps how many results one batch caches as editable: the cache holds maxCachedResults, and a long
// script of SELECTs must not evict the result a table tab's staged edits point at.
const maxEditablePerBatch = 10

// execOne runs one statement; editable says whether an editable SELECT may be cached for edits (false for a summary);
// run says which query tab it is for, and its connection.
func (ss *session) execOne(r *http.Request, sess db.Session, st db.Stmt, limit int, editable bool, run execRun) execItem {
	start := time.Now()
	on, dialect := ss.o.Sess.CurrentDatabase(), ss.o.Sess.Caps().Dialect
	var res *db.Result
	var cur db.Cursor
	var err error
	send := func() { res, cur, err = ss.query(r, sess, st.Text, limit, run.tab) }
	if sess == ss.o.Sess && db.SwitchesDatabase(dialect, st.Text) {
		if werr := ss.typedUse(r, send); werr != nil {
			err = werr
		}
	} else {
		send()
	}
	ss.noteLate(r, sess, run, st.Text, err)
	if ss.o.Sess.CurrentDatabase() != on { // USE: rows and plans of the database before must not be sent to this one
		ss.resetCaches()
	}
	item := execItem{Stmt: st.Text, Label: st.Label}
	if err != nil {
		item.Error, item.halt = err.Error(), db.HaltsRun(dialect, st.Text)
		item.note = db.DropFailedCopy(sess, run.before, st.Text)
		item.DurationMs = time.Since(start).Milliseconds() // a failed statement took time too (the summary adds it up)
		ss.srv.con.add(ss.name(), "ERROR: "+err.Error()+"\n"+st.Text)
		return item
	}
	if run.pin != "" && db.MovesNames(dialect, st.Text) {
		ss.moved(run.pin)
	}
	if run.pin != "" && ss.otherNames(run.pin, sess) {
		item.Stmt = db.NameWhatWasRead(st.Text, res, ss.o.Sess.Caps())
	}
	item.resultJSON = toJSON(res, "", nil)
	if cur != nil {
		item.Cursor = ss.keepCursor(run.tab, item.Stmt, cur, len(res.Rows))
	}
	if editable {
		ss.editableResult(r.Context(), sess, cmp.Or(run.pin, run.tab), item.Stmt, res, &item.resultJSON)
	}
	item.NoticeID = ss.putNotice(res.Message)
	for i, m := range res.More {
		next := execItem{Stmt: item.Stmt, resultJSON: toJSON(m, "", nil)}
		next.DurationMs = item.DurationMs
		if st.Label != "" {
			next.Label = fmt.Sprintf("%s (%d)", st.Label, i+2)
		}
		item.more = append(item.more, next)
	}
	if !db.IsReadOnly(ss.o.Sess.Caps().Dialect, st.Text) {
		ss.clearColCache() // DDL may have changed table structure
	}
	ss.recordRun(sess, st.Text, time.Since(start), run.secret)
	return item
}

func (s *Server) exec(ss *session, r *http.Request) (any, error) {
	stmts, limit, sess, run, err := s.execPrep(ss, r)
	if err != nil {
		return nil, err
	}
	defer run.release()
	defer ss.startRun(r, &run)()
	var out []execItem
	var ran []string
	if len(stmts) > summarizeOver {
		it, n := ss.runSummary(r, sess, stmts, limit, run)
		out = []execItem{it}
		for _, st := range stmts[:n] { // only what ran decides the pin and transaction state
			ran = append(ran, st.Text)
		}
	} else {
		for i, st := range stmts {
			item := ss.execOne(r, sess, st, limit, i < maxEditablePerBatch, run)
			stop := item.after(ss, run, i, len(stmts))
			out, ran = append(append(out, item), item.more...), append(ran, st.Text)
			run.before = st.Text
			if stop {
				break
			}
		}
	}
	res := run.done(ss, ran)
	res["results"] = out
	return res, nil
}

func (ss *session) record(sql, source string, dur time.Duration, orig string) {
	ss.recordOn(ss.o.Sess, sql, source, dur, orig, "")
}

// recordOn is record for a statement that ran on sess: a tab's own connection may be on another database. commit is the
// id of a commit whose rows were logged.
func (ss *session) recordOn(sess db.Session, sql, source string, dur time.Duration, orig, commit string) {
	ss.srv.con.add(ss.name(), sql)
	ss.addHistory(store.HistoryEntry{Database: sess.CurrentDatabase(), SQL: sql, Duration: dur, Source: source, Original: orig, Commit: commit})
}

// recordRun records a statement of an editor; one of a sensitive tab is only shown in the console.
func (ss *session) recordRun(sess db.Session, sql string, dur time.Duration, secret bool) {
	if secret {
		ss.srv.con.add(ss.name(), sql)
		return
	}
	ss.recordOn(sess, sql, "editor", dur, "", "")
}

func (ss *session) addHistory(e store.HistoryEntry) {
	if h := ss.srv.o.Hist; h != nil {
		h.Append(ss.storesAs(), e)
	}
}

func (s *Server) dropResult(ss *session, r *http.Request) (any, error) {
	ss.dropResult(r.PathValue("rid"))
	return nil, nil
}

func (ss *session) dropResult(rid string) {
	ss.mu.Lock()
	delete(ss.results, rid)
	for i, id := range ss.order {
		if id == rid {
			ss.order = append(ss.order[:i], ss.order[i+1:]...)
			break
		}
	}
	ss.mu.Unlock()
}

// ---- plan and apply -----------------------------------------------------------------

// dropPlan gives a preview back whose dialog was closed. One that is being sent is not touched.
func (s *Server) dropPlan(ss *session, r *http.Request) (any, error) {
	ss.mu.Lock()
	ss.forgetPlan(r.PathValue("pid"))
	ss.mu.Unlock()
	return nil, nil
}

type stmtJSON struct {
	Display  string `json:"display"`
	ReadOnly bool   `json:"readOnly"`
}

func (ss *session) storePlan(stmts []db.Statement, resultID string, changes []db.Change) (any, error) {
	return ss.storePlanOf(nil, stmts, resultID, changes)
}

// storePlanOf is storePlan for changes of the cached result from. The caller hands it over because the cache may have dropped it by
// now, and without its tab the change would be sent on another connection than the one it was made on.
func (ss *session) storePlanOf(from *cached, stmts []db.Statement, resultID string, changes []db.Change) (any, error) {
	if err := ss.readOnlyViolation(stmts); err != nil {
		return nil, err
	}
	id := randID(6)
	ss.mu.Lock()
	p := &plan{stmts: stmts, src: resultID, size: planBytes(stmts)}
	for old, q := range ss.plans { // the page plans the changes of a result again when the earlier preview is closed
		if resultID != "" && q.src == resultID {
			ss.forgetPlan(old)
		}
	}
	if from != nil {
		p.tab, p.ref = from.tab, from.ref
	}
	if ss.srv.o.Cfg.General.LogOriginalValues {
		p.rows = changes
	}
	ss.keepPlan(id, p)
	ss.mu.Unlock()
	list := make([]stmtJSON, len(stmts))
	for i, st := range stmts {
		list[i] = stmtJSON{Display: st.Shown(), ReadOnly: st.ReadOnly}
	}
	return map[string]any{
		"planId": id, "statements": list, "gate": ss.gate(stmts),
		"transactions": ss.o.Sess.Caps().Transactions, "levelLabel": ss.lvl().Label(),
	}, nil
}

func (s *Server) plan(ss *session, r *http.Request) (any, error) {
	var req editReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	c, err := ss.result(req.ResultID)
	if err != nil {
		return nil, err
	}
	if err := ss.wholeRows(r, c, &req); err != nil {
		return nil, err
	}
	req.dialect = ss.o.Sess.Caps().Dialect
	changes, err := buildChanges(c, req)
	if err != nil {
		return nil, err
	}
	if err := db.CheckKeys(ss.o.Sess.Caps().Dialect, c.cols, changes); err != nil {
		return nil, bad("%v", err)
	}
	changes = db.CheckChanged(ss.o.Sess.Caps().Dialect, s.o.Cfg.Table.CheckChanged, changes, c.cols)
	sess, release, err := ss.saveOn(c.tab, c.ref) // it may read the rows, which only the tab's transaction sees
	if err != nil {
		return nil, err
	}
	defer release()
	stmts, err := sess.Plan(changes)
	if err != nil {
		return nil, &apiErr{Code: http.StatusBadRequest, Msg: err.Error(), Extra: staleExtra(err, map[string]any{})}
	}
	out, err := ss.storePlanOf(c, stmts, req.ResultID, changes)
	if err != nil {
		return nil, err
	}
	if !ss.atomic(sess) {
		out.(map[string]any)["transactions"] = false
	}
	return out, nil
}

// planUndo plans the reverse of a commit from the history ({historyId}). Like every plan it is only sent by apply,
// after the preview and the safe-mode gate. warnings say what undoing it will overwrite or leave out.
func (s *Server) planUndo(ss *session, r *http.Request) (any, error) {
	var req struct{ HistoryID string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if s.o.Hist == nil || req.HistoryID == "" {
		return nil, bad("historyId is required")
	}
	e, err := s.o.Hist.CommitOf(ss.name(), req.HistoryID)
	if err != nil {
		return nil, bad("%v", err)
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	changes, warnings, err := commitlog.Undo(ctx, ss.o.Sess, e)
	if err != nil {
		return nil, bad("%v", err)
	}
	stmts, err := ss.o.Sess.Plan(changes)
	if err != nil {
		return nil, bad("%v", err)
	}
	plan, err := ss.storePlan(stmts, "", changes)
	if err != nil {
		return nil, err
	}
	out := plan.(map[string]any)
	out["warnings"], out["ask"], out["done"], out["tables"] = warnings, tools.Confirm(changes, len(stmts), true), commitlog.Done(tools.Did(changes), warnings), tools.Tables(changes)
	return out, nil
}

func (s *Server) planAdmin(ss *session, r *http.Request) (any, error) {
	var req struct {
		Op   db.AdminOp
		Ref  db.ObjRef
		Refs []db.ObjRef // marked sidebar items: one plan holds the statements for every one of them
		Opts map[string]string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	refs := req.Refs
	if len(refs) == 0 {
		refs = []db.ObjRef{req.Ref}
	}
	var stmts []db.Statement
	for _, ref := range refs {
		if a := ref.Args; a != "" && (a[0] != '(' || a[len(a)-1] != ')' || sqlFragment(ss.o.Sess.Caps().Dialect, "the arguments", a) != nil) {
			return nil, bad("the arguments of %s must be a list in brackets", ref.Name)
		}
		one, err := ss.o.Sess.PlanAdmin(req.Op, ref, req.Opts)
		if err != nil {
			return nil, bad("%v", err)
		}
		stmts = append(stmts, one...)
	}
	return ss.storePlan(stmts, "", nil)
}

// apply runs a stored plan after re-checking the gate. Only statements the server planned
// can run through here; ad-hoc SQL goes through exec, which is gated the same way.
func (s *Server) apply(ss *session, r *http.Request) (any, error) {
	var req struct {
		PlanID    string
		Confirmed bool
		Password  string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	// lookup, the applying guard and consuming the plan are one critical section (a concurrent
	// apply of the same plan must not slip in between); a failed gate puts the plan back.
	ss.mu.Lock()
	p, ok := ss.plans[req.PlanID]
	if !ok {
		ss.mu.Unlock()
		return nil, bad("this preview is no longer kept: it was sent already, or newer previews took its place; nothing was sent now, preview the change again")
	}
	if ss.applying {
		ss.mu.Unlock()
		return nil, &apiErr{Code: http.StatusConflict, Msg: "a change is still being sent; wait for it to finish"}
	}
	// a commit must never be cut off half way by a client disconnect: detach from the request's cancellation, but bound it
	// so a lock wait cannot wedge the session forever. Only applyCancel and closing the session stop it.
	actx, acancel := context.WithTimeout(context.WithoutCancel(r.Context()), applyTimeout)
	defer acancel()
	run := &applyRun{plan: req.PlanID, cancel: acancel}
	ss.applying, ss.apply = true, run
	ss.forgetPlan(req.PlanID)
	ss.mu.Unlock()
	defer func() { ss.mu.Lock(); ss.applying, ss.apply = false, nil; ss.mu.Unlock() }()
	stmts := p.stmts
	restore := func() { ss.mu.Lock(); ss.keepPlan(req.PlanID, p); ss.mu.Unlock() }
	sess, release, err := ss.saveOn(p.tab, p.ref) // before the gate: with the transaction lost there is nothing to confirm
	if err != nil {
		return nil, err
	}
	defer release()
	err = ss.readOnlyViolation(stmts)
	if err == nil {
		err = ss.check(ss.gate(stmts), req.Confirmed, req.Password)
	}
	if err != nil {
		restore()
		return nil, err
	}

	ss.mu.Lock()
	run.atomic = ss.atomic(sess) && db.Atomic(sess, stmts)
	ss.mu.Unlock()
	go func() { // closing the session cancels the commit (the driver rolls it back) before the pool goes away under it
		select {
		case <-ss.stop:
			acancel()
		case <-actx.Done():
		}
	}()
	// like the terminal: a tab's own connection counts as inside a transaction unless its driver can say that none is open
	rows := commitlog.Before(actx, sess, p.rows, db.InTx(sess, sess != ss.o.Sess))
	start := time.Now()
	err = sess.Apply(actx, stmts)
	ss.mu.Lock()
	ss.apply = nil // nothing is left to stop
	stopped := run.stopped
	ss.mu.Unlock()
	dur := time.Since(start)
	for _, e := range commitlog.History(context.WithoutCancel(actx), sess, stmts, dur, rows, err) { // a cancel that came too late must not cost the record
		ss.addHistory(e)
	}
	if err != nil {
		saved := db.SavedChanges(stmts, err)
		done := db.Done(err)
		for i, st := range stmts {
			if done[i] {
				ss.srv.con.add(ss.name(), st.Shown())
			}
		}
		partial, unknown := saved != nil || db.MayBePartial(sess, stmts, err), db.OutcomeUnknown(err)
		if unknown { // neither done nor failed: the plan must not be sent again before someone has looked
			for i, st := range stmts {
				if !done[i] {
					ss.srv.con.add(ss.name(), "NOT CONFIRMED, may or may not be saved: "+st.Shown())
				}
			}
			ss.clearColCache()
			if p.src != "" {
				ss.dropResult(p.src)
			}
		} else if !partial { // rolled back as a whole: the same plan can be sent again
			restore()
		}
		extra := map[string]any{"partial": partial, "unknown": unknown, "cancelled": stopped}
		if saved != nil { // the browser takes their marks off: sent again they would be stored twice
			var at []int
			for i, ok := range saved {
				if ok {
					at = append(at, i)
				}
			}
			extra["saved"], extra["changes"] = at, len(saved) // places in the order of the request: deletes, updates, inserts
		}
		if sess != ss.o.Sess { // the error may have ended the tab's transaction: the browser has to know
			extra["pinned"], extra["inTx"] = ss.afterRun(p.tab, false, nil)
		}
		return nil, &apiErr{Code: http.StatusBadRequest, Msg: err.Error(), Extra: staleExtra(err, extra)}
	}
	for _, st := range stmts {
		ss.srv.con.add(ss.name(), st.Shown())
	}
	ss.clearColCache() // structure may have changed
	if p.src != "" {   // the snapshot is stale now; a retry must reload instead of re-planning old rows
		ss.dropResult(p.src)
	}
	out := map[string]any{"ok": true, "durationMs": dur.Milliseconds(), "statements": len(stmts)}
	ss.trouble(out)
	return out, nil
}

// staleExtra adds to extra which change was refused because someone else had changed its row (db.StaleError): the page offers to read
// the rows again.
func staleExtra(err error, extra map[string]any) map[string]any {
	if st := db.Stale(err); st != nil {
		extra["stale"] = map[string]any{"change": st.Change, "columns": st.Columns, "message": st.Error()}
	}
	return extra
}

const applyTimeout = 5 * time.Minute

// applyRun is the plan that apply is sending (guarded by session.mu).
type applyRun struct {
	plan    string
	cancel  context.CancelFunc
	atomic  bool // a cancel leaves nothing behind
	stopped bool // the user cancelled it
}

// applyCancel stops the plan that is being sent, like the terminal's cancelSend: a batch that is not atomic is cut off half way,
// so that has to be confirmed. What became of the change is the answer of /apply, not this one: it may go through all the same.
func (s *Server) applyCancel(ss *session, r *http.Request) (any, error) {
	var req struct {
		PlanID    string
		Confirmed bool
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	run := ss.apply
	if run == nil || run.plan != req.PlanID {
		return nil, &apiErr{Code: http.StatusConflict, Msg: "the change had already been sent"}
	}
	if !run.atomic && !req.Confirmed {
		return nil, &apiErr{Code: http.StatusConflict, Msg: "What the server has already done of it stays.", Extra: map[string]any{"partial": true}}
	}
	run.stopped = true
	run.cancel()
	return nil, nil
}

func atoi(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}
