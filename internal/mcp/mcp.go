// Package mcp exposes the configured connections to MCP clients (stdio or streamable HTTP).
package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/crashlog"
	"manydb/internal/db"
	"manydb/internal/guard"
	"manydb/internal/store"
)

const (
	logSize = 200

	sessionTimeout      = 30 * time.Minute // idle HTTP sessions are closed after this
	maxSessionsPerToken = 20
)

// readOnlyBegin starts a server-enforced read-only transaction, for the dialects that have one.
var readOnlyBegin = map[string]string{"postgres": "BEGIN READ ONLY", "mysql": "START TRANSACTION READ ONLY", "mariadb": "START TRANSACTION READ ONLY",
	"sqlite": "PRAGMA query_only = ON"}

// readOnlyEnd undoes readOnlyBegin where that is not ROLLBACK: SQLite's switch belongs to the connection.
var readOnlyEnd = map[string]string{"sqlite": "PRAGMA query_only = OFF"}

// serverReadOnly are the dialects whose driver refuses writes on a read_only connection at the server (SQLite opens the file read-only). Others
// (ClickHouse, ...) only have a keyword filter, which cannot stop file()/url() table functions.
var serverReadOnly = map[string]bool{"postgres": true, "mysql": true, "mariadb": true, "sqlite": true}

type Entry struct {
	Time       time.Time
	Token      string
	Tool       string
	Connection string
	SQL        string
	Err        string
}

type open struct {
	sess   db.Session
	closer func()
	use    sync.RWMutex // held shared while a tool runs on sess; disconnect takes it exclusively before closing
	closed bool         // set under use.Lock once disconnected; a call that took RLock afterwards must not use sess
}

type Server struct {
	cfg   config.Config
	conns []config.Connection
	// connect is replaced in tests.
	connect func(ctx context.Context, c config.Connection) (db.Session, func(), error)
	audit   *guard.Log // nil = [security] audit is off

	mu   sync.Mutex
	open map[string]*open
	logs []Entry

	// Approver is the UI's approval sheet for non-read-only statements when approval_for_unsafe is on.
	// It blocks until the user answers; nil means every unsafe statement is refused.
	Approver func(ctx context.Context, a Approval) (bool, error)

	// Optional data sources for the saved-query, history and board tools; unset = the tool says "not configured".
	Queries *store.Queries
	Hist    *store.History
	Boards  bool
}

// Approval is one unsafe statement waiting for the user.
type Approval struct {
	Token, Connection, SQL string
}

func New(cfg config.Config, conns []config.Connection) *Server {
	s := &Server{cfg: cfg, conns: conns, connect: dial, open: map[string]*open{}}
	if cfg.Security.Audit {
		s.audit = guard.Open(cfg.Security.AuditFile)
	}
	return s
}

// guarded opens a connection through s.connect and wraps the session with the connection's mask rules and the
// audit log: an agent sees masked columns masked, and its statements are logged like anyone else's.
func (s *Server) guarded(ctx context.Context, c config.Connection) (db.Session, func(), error) {
	if err := s.audit.ReadyFor(c); err != nil {
		return nil, nil, err
	}
	sess, closer, err := s.connect(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	g, err := guard.Wrap(sess, c, guard.Options{Audit: s.audit, UI: "mcp"})
	if err != nil {
		sess.Close()
		closer()
		return nil, nil, err
	}
	return g, closer, nil
}

// dial mirrors ui.DefaultConnect (which this package cannot import: the UIs import us).
func dial(ctx context.Context, c config.Connection) (db.Session, func(), error) {
	if err := c.CheckUsable(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pw, err := c.ResolvePassword(ctx)
	if err != nil {
		return nil, nil, err
	}
	c.Password = pw
	drv, err := db.Lookup(c.Driver)
	if err != nil {
		return nil, nil, err
	}
	d, closer, err := db.DialFor(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	s, err := drv.Open(ctx, c, d)
	if err != nil {
		closer()
		return nil, nil, fmt.Errorf("connect %s: %w", c.Name, err)
	}
	return s, closer, nil
}

// Log returns the last 200 tool calls, oldest first.
func (s *Server) Log() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.logs)
}

func (s *Server) record(e Entry) {
	e.Time = time.Now()
	e.Connection, e.SQL, e.Err = sizedText(e.Connection, maxLogged), sizedText(e.SQL, maxLogged), sizedText(e.Err, maxLogged)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logs = append(s.logs, e); len(s.logs) > logSize {
		s.logs = s.logs[1:]
	}
}

// ServeStdio serves the first configured token's scope (no auth when none: stdio is the local user).
func (s *Server) ServeStdio(ctx context.Context) error {
	var tok *config.MCPToken
	if len(s.cfg.MCP.Tokens) > 0 {
		tok = &s.cfg.MCP.Tokens[0]
	}
	defer s.closeAll()
	srv := s.build(tok)
	endCallsWith(ctx, srv)
	err := srv.Run(ctx, stdioTransport{in: os.Stdin, out: os.Stdout})
	if ctx.Err() != nil { // told to stop: not a failure
		return nil
	}
	return err
}

// closeAll closes the open connections. It gives the calls still running a moment to cancel their statement on the
// server, which would run on there if the process just ended.
func (s *Server) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for name, o := range s.open {
		for !o.use.TryLock() {
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		o.closed = true
		o.sess.Close()
		o.closer()
		o.use.Unlock()
		delete(s.open, name)
	}
}

// Handler serves streamable HTTP; the Bearer token picks the scope. The verifier returns the token
// name as UserID so the SDK binds each session to the token that created it.
func (s *Server) Handler() http.Handler {
	type sessionKey struct{}
	sessions := &httpSessions{s: s, live: map[string][]*httpSession{}}
	other := sdk.NewServer(&sdk.Implementation{Name: "manydb", Version: Version}, nil) // the SDK asks it for its protocol versions only
	h := sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		if x, _ := r.Context().Value(sessionKey{}).(*httpSession); x != nil {
			return x.srv
		}
		return other
	}, &sdk.StreamableHTTPOptions{SessionTimeout: sessionTimeout})
	verify := func(_ context.Context, _ string, r *http.Request) (*auth.TokenInfo, error) {
		t := s.auth(r)
		if t == nil {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: t.Name, Expiration: time.Now().Add(time.Hour), Extra: map[string]any{requestKey: r.Context()}}, nil
	}
	guarded := auth.RequireBearerToken(verify, nil)(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.cfg.MCP.Tokens) == 0 { // HTTP always needs a token: say why every request fails instead of a bare 401
			http.Error(w, "this MCP server has no [[mcp.token]] in config.toml; add one and send it as a Bearer token", http.StatusUnauthorized)
			return
		}
		if t := s.auth(r); t != nil {
			x, leave, err := sessions.enter(r, t)
			defer leave()
			if err != nil {
				s.record(Entry{Token: t.Name, Tool: "initialize", Err: err.Error()})
				http.Error(w, err.Error(), http.StatusTooManyRequests)
				return
			}
			if x != nil && r.Method == http.MethodDelete { // the SDK waits for the calls that run before it answers
				x.end(errSessionEnded)
				if ss := x.session(""); ss != nil {
					defer ss.Close() // the SDK can refuse r for another header, which would leave half a session
				}
			}
			r = r.WithContext(context.WithValue(r.Context(), sessionKey{}, x))
		}
		guarded.ServeHTTP(w, r)
	})
}

func (s *Server) auth(r *http.Request) *config.MCPToken {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || got == "" {
		return nil
	}
	for i := range s.cfg.MCP.Tokens {
		t := &s.cfg.MCP.Tokens[i]
		if t.Value != "" && subtle.ConstantTimeCompare([]byte(got), []byte(t.Value)) == 1 {
			return t
		}
	}
	return nil
}

type none struct{}

type connIn struct {
	Connection string `json:"connection" jsonschema:"saved connection name"`
}

type sqlIn struct {
	Connection string `json:"connection" jsonschema:"name of an open connection"`
	SQL        string `json:"sql" jsonschema:"the statement(s) to run"`
}

// Version is the program's, as the client sees it; main sets it.
var Version = "dev"

// tool describes a tool. Without hints a client has to take each of them for one that can destroy data. They bind
// nobody: what a tool may do is checked when it runs.
func tool(name, description string, hints *sdk.ToolAnnotations) *sdk.Tool {
	return &sdk.Tool{Name: name, Description: description, Annotations: hints}
}

// noted is an answer that has no field for a notice, such as a list: the notice follows it as a text of its own.
type noted struct {
	v      any
	notice string
}

var (
	yes, no = true, false
	reads   = &sdk.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &no}
)

func (s *Server) build(tok *config.MCPToken) *sdk.Server {
	srv := sdk.NewServer(&sdk.Implementation{Name: "manydb", Version: Version}, nil)
	name, scope := "", "full"
	if tok != nil {
		name, scope = tok.Name, tok.Scope
	}
	// run logs the call and wraps its text/error result. The tools' output type is any and stays nil: a struct type
	// would publish an output schema and send structuredContent, which a client may read instead of the text.
	run := func(ctx context.Context, tool, conn, sql string, f func() (any, error)) (*sdk.CallToolResult, any, error) {
		v, err := caught(f)
		n, _ := v.(noted)
		if n.v != nil {
			v = n.v
		}
		var b []byte
		if err == nil {
			b, err = json.Marshal(v)
		}
		err = guard.Because(ctx, err)
		e := Entry{Token: name, Tool: tool, Connection: conn, SQL: redact(sql)}
		var half *halfWay
		if errors.As(err, &half) {
			e.Err = redact(guard.Because(ctx, errors.New(half.text(false, 0))).Error())
		} else if err != nil {
			e.Err = redact(err.Error())
		}
		s.record(e)
		if half != nil { // an error with fields: they say all that the text says, for a client that reads only them
			text := guard.Because(ctx, errors.New(half.text(true, maxValue/2))).Error()
			return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: text}}, StructuredContent: half.fields(maxValue / 2)}, nil, nil
		}
		if err != nil {
			return nil, nil, sizedError(err, maxValue) // after redact, which needs both quotes
		}
		out := &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}}
		if n.notice != "" {
			out.Content = append(out.Content, &sdk.TextContent{Text: n.notice})
		}
		return out, nil, nil
	}

	sdk.AddTool(srv, tool("list_connections", "List the saved connections (name and driver).", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, _ none) (*sdk.CallToolResult, any, error) {
			return run(ctx, "list_connections", "", "", func() (any, error) {
				out := []map[string]string{}
				for _, c := range s.conns {
					if allowed(tok, c.Name) {
						out = append(out, map[string]string{"name": c.Name, "driver": c.Driver})
					}
				}
				return out, nil
			})
		})
	sdk.AddTool(srv, tool("list_open_connections", "List the connections currently open.", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, _ none) (*sdk.CallToolResult, any, error) {
			return run(ctx, "list_open_connections", "", "", func() (any, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				out := []string{}
				for n := range s.open {
					if allowed(tok, n) {
						out = append(out, n)
					}
				}
				slices.Sort(out)
				return out, nil
			})
		})
	sdk.AddTool(srv, tool("open_connection", "Open a saved connection by name.", &sdk.ToolAnnotations{DestructiveHint: &no, IdempotentHint: true}),
		func(ctx context.Context, _ *sdk.CallToolRequest, in connIn) (*sdk.CallToolResult, any, error) {
			return run(ctx, "open_connection", in.Connection, "", func() (any, error) {
				if !allowed(tok, in.Connection) {
					return nil, fmt.Errorf("token %q may not open %q", name, in.Connection)
				}
				i := slices.IndexFunc(s.conns, func(c config.Connection) bool { return c.Name == in.Connection })
				if i < 0 {
					return nil, fmt.Errorf("no saved connection named %q", in.Connection)
				}
				s.mu.Lock()
				_, have := s.open[in.Connection]
				s.mu.Unlock()
				if have {
					return "already open", nil
				}
				sess, closer, err := s.guarded(ctx, s.conns[i])
				if err != nil {
					return nil, err
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				if _, dup := s.open[in.Connection]; dup { // lost a race: keep the first
					sess.Close()
					closer()
					return "already open", nil
				}
				s.open[in.Connection] = &open{sess: sess, closer: closer}
				return "opened " + sess.ServerInfo(), nil
			})
		})
	sdk.AddTool(srv, tool("disconnect", "Close an open connection.", &sdk.ToolAnnotations{DestructiveHint: &no}),
		func(ctx context.Context, _ *sdk.CallToolRequest, in connIn) (*sdk.CallToolResult, any, error) {
			return run(ctx, "disconnect", in.Connection, "", func() (any, error) {
				if scope == "read-only" {
					return nil, fmt.Errorf("token %q is read-only", name)
				}
				if !allowed(tok, in.Connection) {
					return nil, fmt.Errorf("token %q may not use %q", name, in.Connection)
				}
				s.mu.Lock()
				o := s.open[in.Connection]
				delete(s.open, in.Connection)
				s.mu.Unlock()
				if o == nil {
					return nil, fmt.Errorf("%q is not open", in.Connection)
				}
				o.use.Lock() // waits for tools still running on it
				defer o.use.Unlock()
				o.closed = true
				o.sess.Close()
				o.closer()
				return "closed", nil
			})
		})
	exec := func(tool string, write bool) func(context.Context, *sdk.CallToolRequest, sqlIn) (*sdk.CallToolResult, any, error) {
		return func(ctx context.Context, _ *sdk.CallToolRequest, in sqlIn) (*sdk.CallToolResult, any, error) {
			return run(ctx, tool, in.Connection, in.SQL, func() (any, error) {
				if write && scope == "read-only" {
					return nil, fmt.Errorf("token %q is read-only", name)
				}
				if !allowed(tok, in.Connection) {
					return nil, fmt.Errorf("token %q may not use %q", name, in.Connection)
				}
				s.mu.Lock()
				o := s.open[in.Connection]
				s.mu.Unlock()
				if o == nil {
					return nil, fmt.Errorf("%q is not open; call open_connection first", in.Connection)
				}
				o.use.RLock()
				defer o.use.RUnlock()
				if o.closed {
					return nil, fmt.Errorf("%q is disconnected", in.Connection)
				}
				dialect := o.sess.Caps().Dialect
				lexer := o.sess.Caps().Lexer()
				stmts := db.Split(lexer, in.SQL)
				if write {
					if err := checkTx(o.sess, dialect, stmts); err != nil {
						return nil, err
					}
				}
				for _, st := range stmts {
					// shortcut: IsReadOnly is a keyword pre-filter; execute_read_query also runs inside a server-enforced
					// read-only transaction where the dialect and session support one (see below), otherwise only this filter guards it.
					ro := db.IsReadOnly(lexer, st.Text)
					if w := beyondReadWrite(dialect, st.Text, ro); write && scope == "read-write" && w != "" {
						return nil, fmt.Errorf("token %q is read-write: %s is not allowed", name, w)
					} else if buried := db.BuriedDDL(lexer, st.Text); write && scope == "read-write" && buried != "" {
						return nil, fmt.Errorf("token %q is read-write: %s is not allowed", name, buried)
					}
					if !write && !ro {
						return nil, fmt.Errorf("not a read-only statement; use execute_query")
					}
					if !write {
						if err := refuseSideEffect(ctx, o.sess, st.Text, "a read-only query; use execute_query"); err != nil {
							return nil, err
						}
					}
				}
				ask := func(st db.Stmt, why string) error {
					if s.Approver == nil {
						return fmt.Errorf("needs approval: %.60q %s and approval_for_unsafe is on", st.Text, why)
					}
					ok, err := s.Approver(ctx, Approval{Token: name, Connection: in.Connection, SQL: st.Text})
					if err == nil {
						err = ctx.Err() // answered as the client went away
					}
					if err != nil {
						return err
					}
					if !ok {
						return fmt.Errorf("denied by the user: %.60q", st.Text)
					}
					return nil
				}
				if write {
					last, notice, err := s.runApproved(ctx, o.sess, dialect, stmts, s.connReadOnly(in.Connection), ask)
					if err != nil {
						return nil, err
					}
					return answer(last, notice, dialect), nil
				}
				if t := s.cfg.General.QueryTimeoutSecs; t > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Duration(t)*time.Second)
					defer cancel()
				}
				runner, done, err := s.readOnlyRunner(ctx, o, in.Connection, dialect)
				if err != nil {
					return nil, err
				}
				defer done()
				var last *db.Result
				for i, st := range stmts {
					if last, err = runner.Exec(ctx, st.Text, s.cfg.General.RowLimit); err != nil {
						return nil, failedRead(stmts, i, err)
					}
				}
				return answer(last, "", dialect), nil
			})
		}
	}
	sdk.AddTool(srv, tool("execute_read_query", "Run read-only statement(s) on an open connection (call open_connection first). Only the last statement's result is returned, cut at the configured row limit, at about 1 MB of rows and at 64 KB of a value: truncated is then true, and notice says how to get the rest of what was too large.", reads), exec("execute_read_query", false))
	sdk.AddTool(srv, tool("execute_query", "Run statement(s) on an open connection (needs a read-write or full token; a write may wait for the user's approval). Only the last statement's result is returned, cut at the configured row limit, at about 1 MB of rows and at 64 KB of a value: truncated is then true, and notice says how to get the rest of what was too large. When that statement answers with several results (a procedure, a batch), the ones after the first are in more_results. The statements of one call share one connection; a transaction must begin and commit in the same call, one left open is rolled back. Without a transaction each statement is saved by itself: when one fails, the ones before it stay saved, and the error says which one failed, what is saved and what was not run.", &sdk.ToolAnnotations{DestructiveHint: &yes}), exec("execute_query", true))
	s.addStoreTools(srv, tok, run)
	return srv
}

// caught is f with a panic as its error: on the goroutine of a tool call it would end the program and every session in it.
func caught(f func() (any, error)) (v any, err error) {
	defer func() {
		if r := recover(); r != nil {
			v, err = nil, fmt.Errorf("internal error: %v", r)
			if crashlog.Save(r, debug.Stack()) == nil {
				err = fmt.Errorf("%w (see %s)", err, crashlog.Path())
			}
		}
	}()
	return f()
}

type nameIn struct {
	Name string `json:"name" jsonschema:"saved query path or board name"`
}

type histIn struct {
	Connection string `json:"connection" jsonschema:"saved connection name"`
	Limit      int    `json:"limit,omitempty" jsonschema:"newest N entries (default 50)"`
}

type boardIn struct {
	Name       string            `json:"name" jsonschema:"board name"`
	Connection string            `json:"connection,omitempty" jsonschema:"open connection to run on (default: the board's own)"`
	Vars       map[string]string `json:"vars,omitempty"`
}

var errNotConfigured = fmt.Errorf("not configured")

// addStoreTools registers the read-only saved query, history and board tools; history is withheld from read-only tokens.
func (s *Server) addStoreTools(srv *sdk.Server, tok *config.MCPToken, run func(ctx context.Context, tool, conn, sql string, f func() (any, error)) (*sdk.CallToolResult, any, error)) {
	name, scope := "", "full"
	if tok != nil {
		name, scope = tok.Name, tok.Scope
	}
	type res = *sdk.CallToolResult
	sdk.AddTool(srv, tool("list_saved_queries", "List the saved queries (path, name, keywords).", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, _ none) (res, any, error) {
			return run(ctx, "list_saved_queries", "", "", func() (any, error) {
				if s.Queries == nil {
					return nil, errNotConfigured
				}
				qs, err := s.Queries.List()
				out := []map[string]any{}
				for _, q := range qs {
					out = append(out, map[string]any{"path": q.Path, "name": q.Name, "keywords": q.Keywords})
				}
				return out, err
			})
		})
	sdk.AddTool(srv, tool("get_saved_query", "Return the SQL of a saved query (by path from list_saved_queries).", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, in nameIn) (res, any, error) {
			return run(ctx, "get_saved_query", "", "", func() (any, error) {
				if s.Queries == nil {
					return nil, errNotConfigured
				}
				q, err := s.Queries.Read(in.Name)
				if err != nil {
					var pe *fs.PathError
					if errors.As(err, &pe) { // its text names the data folder on the user's machine
						return nil, fmt.Errorf("saved query %q: %v", in.Name, pe.Err)
					}
					return nil, err
				}
				return sizedText(q.SQL, maxAnswer), nil
			})
		})
	sdk.AddTool(srv, tool("list_history", "List the newest query history entries of a connection.", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, in histIn) (res, any, error) {
			return run(ctx, "list_history", in.Connection, "", func() (any, error) {
				if s.Hist == nil {
					return nil, errNotConfigured
				}
				if !allowed(tok, in.Connection) {
					return nil, fmt.Errorf("token %q may not use %q", name, in.Connection)
				}
				if in.Limit <= 0 {
					in.Limit = 50
				}
				if scope == "read-only" { // history holds literals and row pre-images
					return nil, fmt.Errorf("token %q is read-only; history is not available to it", name)
				}
				es, err := s.Hist.List(in.Connection, "", in.Limit)
				for i := range es {
					es[i].SQL, es[i].Original = redact(es[i].SQL), ""
				}
				if es == nil {
					es = []store.HistoryEntry{}
				}
				es, notice := sizedHistory(es)
				return noted{es, notice}, err
			})
		})
	sdk.AddTool(srv, tool("list_boards", "List the metrics boards (name, connection, panel titles).", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, _ none) (res, any, error) {
			return run(ctx, "list_boards", "", "", func() (any, error) {
				if !s.Boards {
					return nil, errNotConfigured
				}
				bs, err := board.List()
				out := []map[string]any{}
				for _, b := range bs {
					if b.Connection != "" && !allowed(tok, b.Connection) {
						continue
					}
					ps := []string{}
					for _, p := range b.Panels {
						ps = append(ps, p.Title)
					}
					out = append(out, map[string]any{"name": b.Name, "connection": b.Connection, "panels": ps})
				}
				return out, err
			})
		})
	sdk.AddTool(srv, tool("run_board", "Run a metrics board's read-only panels on an open connection. Rows are cut as in execute_read_query.", reads),
		func(ctx context.Context, _ *sdk.CallToolRequest, in boardIn) (res, any, error) {
			return run(ctx, "run_board", in.Connection, "", func() (any, error) {
				if !s.Boards {
					return nil, errNotConfigured
				}
				bs, err := board.List()
				if err != nil {
					return nil, err
				}
				i := slices.IndexFunc(bs, func(b board.Board) bool { return b.Name == in.Name && b.Err == nil })
				if i < 0 {
					return nil, fmt.Errorf("no board named %q", in.Name)
				}
				conn := in.Connection
				if conn == "" {
					conn = bs[i].Connection
				}
				if !allowed(tok, conn) {
					return nil, fmt.Errorf("token %q may not use %q", name, conn)
				}
				s.mu.Lock()
				o := s.open[conn]
				s.mu.Unlock()
				if o == nil {
					return nil, fmt.Errorf("%q is not open; call open_connection first", conn)
				}
				o.use.RLock()
				defer o.use.RUnlock()
				if o.closed {
					return nil, fmt.Errorf("%q is disconnected", conn)
				}
				dialect := o.sess.Caps().Dialect
				for _, p := range bs[i].Panels {
					if board.SkipKind(p.Kind) {
						continue
					}
					if err := refuseSideEffect(ctx, o.sess, p.Query, "a read-only query"); err != nil {
						return nil, fmt.Errorf("panel %q: %w", p.Title, err)
					}
				}
				if t := s.cfg.General.QueryTimeoutSecs; t > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Duration(t)*time.Second)
					defer cancel()
				}
				out := []map[string]any{}
				room := maxAnswer / max(len(bs[i].Panels), 1)
				for _, p := range bs[i].Panels {
					if board.SkipKind(p.Kind) {
						continue
					}
					// a transaction per panel: after an error PostgreSQL refuses everything else in the same one
					runner, done, err := s.readOnlyRunner(ctx, o, conn, dialect)
					if err != nil {
						return nil, err
					}
					r := board.RunPanel(ctx, checkedReads{runner, o.sess}, bs[i], p, in.Vars, s.cfg.General.RowLimit)
					done()
					m := map[string]any{"title": r.Panel.Title, "kind": r.Panel.Kind}
					switch {
					case r.Err != nil:
						m["error"] = sizedText(r.Err.Error(), min(room, maxValue))
					case r.Panel.Kind == "number":
						if m["number"] = nil; r.Number != "" { // NULL, or no row
							m["number"], _ = sizedValue(r.Number, maxValue)
						}
					case r.Result != nil:
						rows, notice := sizedRows(r.Result, room, dialect)
						m["columns"], m["rows"], m["truncated"] = colNames(r.Result), rows, r.Result.Truncated || notice != ""
						if notice != "" {
							m["notice"] = notice
						}
					}
					out = append(out, m)
				}
				return out, nil
			})
		})
}

// jsonRows is rows with the values JSON has no form for, or a misleading one, as the text the grids show: NaN and the
// infinities (which fail the whole answer) and bytes (base64 with nothing that says so).
func jsonRows(rows [][]any) [][]any {
	out := make([][]any, len(rows))
	for i, r := range rows {
		out[i] = make([]any, len(r))
		for k, v := range r {
			out[i][k] = jsonValue(v)
		}
	}
	return out
}

func jsonValue(v any) any {
	switch x := v.(type) {
	case string:
		if b, ok := db.Unicode(x).([]byte); ok { // the encoder would replace the wrong bytes
			return db.FormatValue(b)
		}
	case []byte:
		if x == nil {
			return nil
		}
		return db.FormatValue(x)
	case time.Time:
		if y := x.Year(); y < 0 || y > 9999 { // a BC date fails the whole answer
			return db.FormatValue(x)
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return db.FormatValue(x)
		}
	case float32:
		if f := float64(x); math.IsNaN(f) || math.IsInf(f, 0) {
			return db.FormatValue(x)
		}
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = jsonValue(e)
		}
		return out
	}
	return v
}

func colNames(r *db.Result) []string {
	cols := make([]string, len(r.Columns))
	for i, c := range r.Columns {
		cols[i] = c.Name
	}
	return cols
}

func allowed(tok *config.MCPToken, conn string) bool {
	return tok == nil || len(tok.Connections) == 0 || slices.Contains(tok.Connections, conn)
}

// readOnlyRunner is the session read-only statements must run on (see ReadOnlyTx).
func (s *Server) readOnlyRunner(ctx context.Context, o *open, conn, dialect string) (db.Session, func(), error) {
	return ReadOnlyTx(ctx, o.sess, dialect, s.connReadOnly(conn))
}

// connReadOnly reports whether the saved connection is configured read_only (enforced on the server only for the dialects in serverReadOnly).
func (s *Server) connReadOnly(name string) bool {
	i := slices.IndexFunc(s.conns, func(c config.Connection) bool { return c.Name == name })
	return i >= 0 && s.conns[i].ReadOnly
}

// ddl are the leading keywords a read-write token may not run. DO/CALL/EXECUTE/EXEC/PREPARE hide arbitrary
// SQL in a block or string, so they count too.
var ddl = map[string]bool{"DROP": true, "ALTER": true, "CREATE": true, "TRUNCATE": true, "GRANT": true, "REVOKE": true, "RENAME": true,
	"DO": true, "CALL": true, "EXECUTE": true, "EXEC": true, "PREPARE": true}

// mongoData are the MongoDB commands besides the reads that a read-write token may send as a document: they change documents,
// not collections, indexes or users.
var mongoData = map[string]bool{"insert": true, "update": true, "delete": true, "findAndModify": true, "findandmodify": true}

// beyondReadWrite names what a read-write token may not run in stmt, "" when it may. ro: the statement is a read, which
// needs no first word: (SELECT 1) UNION (SELECT 2) has none.
func beyondReadWrite(dialect, stmt string, ro bool) string {
	w := firstWord(dialect, stmt)
	if ddl[w] {
		return w
	}
	if w != "" || ro {
		return ""
	}
	if dialect == "mongo" {
		if cmd := db.MongoCommand(stmt); mongoData[cmd] {
			return ""
		} else if cmd != "" {
			return cmd
		}
	}
	return "an unclassifiable statement"
}

// skipLead is whitespace and comments; "/*!" and "/*+" are not skipped because MySQL runs their content.
var skipLead = regexp.MustCompile(`^(?:\s+|--[^\n]*|/\*(?:[^!+](?s:.*?))?\*/)`)

// hashLead also skips "# ..." comments, which MySQL and ClickHouse allow.
var hashLead = regexp.MustCompile(`^#[^\n]*`)

// jsLead skips a "// ..." comment, which ends where JavaScript ends a line.
var jsLead = regexp.MustCompile(`^//[^\n\r\x{2028}\x{2029}]*`)

var execLead = regexp.MustCompile(`^/\*!\d*`)

// firstWord is the upper-cased first keyword of sql, after whitespace and comments ("" when it is not a plain
// keyword, which the read-write gate treats as unsafe).
func firstWord(dialect, sql string) string {
	for {
		m := skipLead.FindString(sql)
		if m == "" && (dialect == "mysql" || dialect == "mariadb" || dialect == "clickhouse") {
			m = hashLead.FindString(sql)
		}
		if m == "" && (dialect == "mysql" || dialect == "mariadb") {
			m = execLead.FindString(sql) // the executable comment's marker, the body is the statement (NEW-2)
		}
		if m == "" && dialect == "mongo" {
			m = jsLead.FindString(sql)
		}
		if m == "" {
			break
		}
		sql = sql[len(m):]
	}
	i := 0
	for i < len(sql) && (sql[i] >= 'a' && sql[i] <= 'z' || sql[i] >= 'A' && sql[i] <= 'Z') {
		i++
	}
	w := strings.ToUpper(sql[:i])
	if w == "EXPLAIN" { // EXPLAIN ANALYZE runs the statement it explains, so judge that one
		rest := sql[i:]
		for {
			rest = strings.TrimLeft(rest, " \t\r\n")
			j := 0
			for j < len(rest) && (rest[j] >= 'a' && rest[j] <= 'z' || rest[j] >= 'A' && rest[j] <= 'Z') {
				j++
			}
			if opt := strings.ToUpper(rest[:j]); opt == "ANALYZE" || opt == "ANALYSE" || opt == "VERBOSE" {
				rest = rest[j:]
				continue
			}
			if strings.HasPrefix(rest, "(") { // EXPLAIN (ANALYZE, ...) stmt
				if k := strings.IndexByte(rest, ')'); k > 0 {
					rest = rest[k+1:]
					continue
				}
				return ""
			}
			if j == 0 {
				return ""
			}
			return strings.ToUpper(rest[:j])
		}
	}
	return w
}

var strLit = regexp.MustCompile(`'(?:[^']|'')*'`)

// redact hides string literals (passwords in ALTER ROLE ... PASSWORD 'x') before they reach the log.
// shortcut: backslash escapes and $tag$ strings are not recognised; upgrade to the db scanner.
func redact(sql string) string { return strLit.ReplaceAllString(sql, "'…'") }
