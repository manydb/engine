// Package web serves the manydb engine over a local HTTP+JSON API and the embedded web app.
// It only wraps db.Session, store and config; the terminal UI is untouched.
package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/crashlog"
	"manydb/internal/mcp"
	"manydb/internal/store"
	"manydb/internal/ui"
)

//go:embed all:dist
var distFS embed.FS

type Options struct {
	Cfg      config.Config
	Conns    []config.Connection
	ConnPath string
	CfgPath  string // the config.toml in use (-config); "" = the default under ConfigDir
	State    *store.State
	Hist     *store.History
	Queries  *store.Queries
	Listen   string
	Secure   bool   // require the bearer token (--secure); off = any loopback client, see credentialed
	Token    string // with Secure: "" = random
	Open     bool
	Insecure bool           // allow a non-loopback Listen
	Connect  ui.ConnectFunc // nil = ui.DefaultConnect; tests inject a fake
	Version  string         // shown in /api/meta
	// Update installs a newer release, if there is one, and says so in one line ("" = nothing to say). Run starts it
	// in the background when [general] auto_update is on; nil = no updates.
	Update func() string
}

type Server struct {
	o         Options
	connMu    sync.Mutex // guards o.Conns
	queryMu   sync.Mutex // serialises the check-and-write of a saved query update
	mu        sync.Mutex // guards sessions
	sessions  map[string]*session
	saved     map[string]bool // migration files written since the start, which /reveal may show
	mcp       *mcp.Server     // nil unless [mcp] enabled
	ap        approvals
	stamp     string // guarded by connMu: mtimes of the connection files at the last (re)load
	logins    logins
	con       consoleLog
	liveMu    sync.Mutex
	live      *config.Config // see cfg()
	pass      passFails
	unlocked  atomic.Bool // with [security] passcode set the API answers only once the passcode was entered (passcode.go)
	sched     scheduler
	chatOnce  sync.Once
	chatStore *store.Chats // the default under the data dir, made on first use (chats())
	dist      fs.FS        // the built web app (the embedded dist folder; tests put their own files here)
	files     sync.Map     // name -> *webFile: the files of dist as they are served, read and compressed once
}

func New(o Options) *Server {
	if o.Connect == nil {
		o.Connect = ui.DefaultConnect
	}
	o.Connect = ui.GuardConnect(o.Connect, o.Cfg.Security.Audit, o.Cfg.Security.AuditFile, "web")
	if o.Secure && o.Token == "" {
		o.Token = randID(16)
	}
	s := &Server{o: o, sessions: map[string]*session{}}
	s.dist, _ = fs.Sub(distFS, "dist")
	for _, d := range o.Cfg.Queries.SharedDirs { // [queries] shared_dirs: listed beside the main folder, read-only
		if o.Queries != nil {
			o.Queries.AddDir(expandDir(d))
		}
	}
	board.SetSharedDirs(o.Queries.SharedDirs())
	s.stamp = s.connStamp()
	if o.Cfg.MCP.Enabled {
		s.mcp = mcp.New(o.Cfg, o.Conns)
		s.mcp.Queries, s.mcp.Hist, s.mcp.Boards = o.Queries, o.Hist, true
		s.mcp.Approver = s.ap.ask // shortcut: the MCP server sees the connections saved at startup, restart to pick up new ones
	}
	return s
}

func randID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func loopback(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Run serves until interrupted. It prints the URL (with --secure, the token in the fragment, which
// browsers never send to a server) and closes every open session on exit.
func Run(o Options) error {
	if o.Listen == "" {
		o.Listen = "127.0.0.1:7788"
	}
	if !o.Insecure && !loopback(o.Listen) {
		return fmt.Errorf("refusing to listen on %q: not a loopback address (pass --insecure-listen to override; credentials will cross the network)", o.Listen)
	}
	w := o.Cfg.Web
	if (w.TLSCert == "") != (w.TLSKey == "") {
		return errors.New("[web] tls_cert and tls_key must be set together")
	}
	s := New(o)
	if d := devOrigins(); len(d) > 0 {
		fmt.Fprintf(os.Stderr, "manydb: WARNING: MANYDB_DEV_ORIGIN lets %s call the API (token still required); unset it outside development\n", strings.Join(d, ", "))
	}
	ln, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return err
	}
	if !s.tls() && !loopback(o.Listen) {
		fmt.Fprintf(os.Stderr, "manydb: WARNING: serving plain HTTP on %s; the token, any login password and your data cross the network unencrypted (set [web] tls_cert and tls_key)\n", o.Listen)
	}
	url := fmt.Sprintf("%s://%s/", s.scheme(), ln.Addr())
	if o.Secure {
		url += "#token=" + s.o.Token
	}
	fmt.Println("manydb web UI:", url)
	if up := o.Update; up != nil && o.Cfg.General.AutoUpdate {
		go func() {
			if m := up(); m != "" {
				fmt.Fprintln(os.Stderr, "manydb:", m)
			}
		}()
	}
	if _, err := fs.Stat(distFS, "dist/index.html"); err != nil {
		fmt.Fprintln(os.Stderr, "manydb: the web app is not built into this binary; run `make web` then `make build` (the API still works)")
	}
	if o.Open {
		openBrowser(url)
	}
	// ReadTimeout bounds a dribbled body (slowloris); no WriteTimeout, because the SSE streams write for as long as a job runs.
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 1 << 20}
	stops := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // the terminal window it was started from is closed; nohup keeps it running
		stops = append(stops, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), stops...)
	defer stop()
	s.StartSchedules(ctx) // the [[schedule]] queries run for as long as the server does
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(sh); err != nil {
			fmt.Fprintln(os.Stderr, "manydb: shutdown:", err)
		}
	}()
	go s.reapIdle(ctx, idleSessionTTL)
	if s.mcp != nil {
		go s.serveMCP(ctx)
	}
	if s.tls() {
		err = srv.ServeTLS(ln, w.TLSCert, w.TLSKey)
	} else {
		err = srv.Serve(ln)
	}
	if errors.Is(err, http.ErrServerClosed) {
		<-drained // close pools only after in-flight handlers finished (or the drain expired)
	}
	s.closeAll()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "manydb: could not open the browser:", err)
		return
	}
	go cmd.Wait()
}

// apiErr is a handler error with an HTTP status and optional extra JSON fields (the gate info).
type apiErr struct {
	Code  int
	Msg   string
	Extra map[string]any
}

func (e *apiErr) Error() string { return e.Msg }

func bad(format string, a ...any) error { return &apiErr{Code: 400, Msg: fmt.Sprintf(format, a...)} }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	encodeJSON(w, v)
}

// devOrigins is the explicit allow-list in MANYDB_DEV_ORIGIN (comma separated origins such as
// http://localhost:5173), for a front end served from another port. Empty = none.
func devOrigins() []string {
	var out []string
	for _, o := range strings.Split(os.Getenv("MANYDB_DEV_ORIGIN"), ",") {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// effPort is the port of a URL host, defaulting by scheme.
func effPort(scheme, port string) string {
	if port != "" {
		return port
	}
	if scheme == "https" {
		return "443"
	}
	return "80"
}

// originOK checks Origin against the configured listen address, not the client-supplied Host
// (DNS rebinding). On a loopback listener the Origin must be a loopback host on the listen port, or
// equal the Host header (the Vite dev server proxies without rewriting Host); any other origin must
// be listed in MANYDB_DEV_ORIGIN.
func (s *Server) originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	if s.o.Listen == "" || !loopback(s.o.Listen) {
		// non-loopback (insecure) or unconfigured: the page must come from this host. Either scheme: behind a proxy that
		// terminates TLS the page is https while this server speaks http, and the host match is what stops other sites.
		return o == s.scheme()+"://"+r.Host || o == "https://"+r.Host
	}
	for _, d := range devOrigins() {
		if o == d {
			return true
		}
	}
	u, err := url.Parse(o)
	if err != nil || u.Scheme != s.scheme() {
		return false
	}
	if u.Host == s.o.Listen || u.Host == r.Host && loopback(u.Host) { // the Vite proxy keeps Host, so Origin matches it
		return true
	}
	_, lp, _ := net.SplitHostPort(s.o.Listen)
	h := u.Hostname()
	return (h == "localhost" || h == "127.0.0.1" || h == "::1") && effPort(u.Scheme, u.Port()) == lp
}

func (s *Server) authorized(r *http.Request) bool {
	if !s.originOK(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	return s.credentialed(r)
}

// credentialed: with --secure, the bearer token; with a [web] password, the login cookie (in place of the token).
// Without either, any client that reached a loopback listener by a loopback name: the Host check stops DNS
// rebinding (a foreign name resolved to 127.0.0.1), which the Origin check misses on a same-origin GET. A
// non-loopback listener with neither is the open server main.go only starts with MANYDB_INSECURE=1.
func (s *Server) credentialed(r *http.Request) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if s.o.Secure && subtle.ConstantTimeCompare([]byte(got), []byte(s.o.Token)) == 1 {
		return true
	}
	if s.o.Cfg.Web.Password != "" {
		c, err := r.Cookie(cookieName)
		return err == nil && s.logins.valid(c.Value)
	}
	if s.o.Secure {
		return false
	}
	if s.o.Listen != "" && !loopback(s.o.Listen) {
		return true
	}
	h, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		h = strings.Trim(r.Host, "[]")
	}
	ip := net.ParseIP(h)
	return h == "localhost" || ip != nil && ip.IsLoopback()
}

type handler func(r *http.Request) (any, error)

type ctxKey struct{}

// rw is the ResponseWriter of an api() request, for handlers that stream (SSE, file downloads).
func rw(r *http.Request) http.ResponseWriter {
	w, _ := r.Context().Value(ctxKey{}).(http.ResponseWriter)
	return w
}

// streamed is what a handler returns after it wrote the response itself through rw.
type streamed struct{}

func fail(w http.ResponseWriter, err error) {
	var ae *apiErr
	if errors.As(err, &ae) {
		body := map[string]any{"error": ae.Msg}
		for k, x := range ae.Extra {
			body[k] = x
		}
		writeJSON(w, ae.Code, body)
		return
	}
	if errors.Is(err, fs.ErrNotExist) { // a missing file is a 404, and its absolute server path is not the client's business
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
}

// call runs h; a panic in it is written to the crash log and becomes a 500 for that request only.
func (s *Server) call(h handler, r *http.Request) (v any, err error) {
	defer crashlog.Catch(s.con.tail, func(p any) {
		v, err = nil, fmt.Errorf("internal error: %v (see %s)", p, crashlog.Path())
	})
	return h(r)
}

func (s *Server) api(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.originOK(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "origin not allowed (set MANYDB_DEV_ORIGIN=http://host:port to allow a dev front end)"})
			return
		}
		if !s.credentialed(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized", "login": s.o.Cfg.Web.Password != ""})
			return
		}
		if s.passLocked() && !lockFree[r.URL.Path] { // the lock screen is up: the token alone must not reach data or credentials
			writeJSON(w, http.StatusLocked, map[string]any{"error": "locked: enter the passcode", "locked": true})
			return
		}
		v, err := s.call(h, r.WithContext(context.WithValue(r.Context(), ctxKey{}, w)))
		if err != nil {
			fail(w, err)
			return
		}
		if _, ok := v.(streamed); ok {
			return
		}
		if d, ok := v.(*download); ok {
			if d.ctype == "" {
				d.ctype = "application/octet-stream"
			}
			w.Header().Set("Content-Type", d.ctype)
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.name}))
			w.Header().Set("Cache-Control", "no-store")
			w.Write(d.data)
			return
		}
		if v == nil {
			v = map[string]any{"ok": true}
		}
		if acceptsGzip(r) && !sameMachine(r) {
			writeJSONGzip(w, v)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}

// sameMachine reports a browser on this computer talking to the server directly: there bytes cost nothing and
// compressing them only costs time. Through a proxy, a tunnel that says so, or from another address they do.
func sameMachine(r *http.Request) bool {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(h)
	return err == nil && ip != nil && ip.IsLoopback() && r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("Forwarded") == "" && r.Header.Get("Via") == ""
}

var gzipWriters = sync.Pool{New: func() any { zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed); return zw }}

// writeJSONGzip is writeJSON for a result that travels: a page of rows is a few times smaller compressed (a
// 10,000-row result 1.4 MB against 0.3 MB). An answer that fits one packet is sent as it is.
func writeJSONGzip(w http.ResponseWriter, v any) {
	var b bytes.Buffer
	res, _ := v.(resultJSON)
	large := valueBytes(res.rows, res.Docs) > 1<<20 // compressed as it is written, never whole in memory
	if !large {
		encodeJSON(&b, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Accept-Encoding")
	if !large && b.Len() < 1024 {
		w.Write(b.Bytes())
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	zw := gzipWriters.Get().(*gzip.Writer)
	zw.Reset(w)
	if large {
		encodeJSON(zw, v)
	} else {
		zw.Write(b.Bytes())
	}
	zw.Close()
	gzipWriters.Put(zw)
}

func decode(r *http.Request, v any) error {
	// a cross-site form or fetch can only send text/plain, urlencoded or multipart without a preflight. Checked before
	// reading (a wrong type costs no 32 MB read) and for an empty body too; only a request with no type and no body passes.
	ct := r.Header.Get("Content-Type")
	if mt, _, _ := mime.ParseMediaType(ct); ct != "" && mt != "application/json" {
		return &apiErr{Code: http.StatusUnsupportedMediaType, Msg: "Content-Type must be application/json"}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return nil
	}
	if ct == "" {
		return &apiErr{Code: http.StatusUnsupportedMediaType, Msg: "Content-Type must be application/json"}
	}
	if err := json.Unmarshal(body, v); err != nil {
		return bad("invalid JSON: %v", err)
	}
	return nil
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	// global
	m.HandleFunc("POST /api/login", s.login)
	m.HandleFunc("POST /api/logout", s.logout)
	m.HandleFunc("GET /api/meta", s.api(s.meta))
	m.HandleFunc("GET /api/connections", s.api(s.getConns))
	m.HandleFunc("PUT /api/connections", s.api(s.putConns))
	m.HandleFunc("POST /api/connections/export", s.api(s.exportConns))
	m.HandleFunc("POST /api/connections/test", s.api(s.testConn))
	m.HandleFunc("POST /api/connections/parse", s.api(s.parseConnURL))
	m.HandleFunc("POST /api/connections/format", s.api(s.formatConnURL))
	m.HandleFunc("POST /api/sessions", s.api(s.openSession))
	// per session
	sp := "/api/sessions/{id}"
	m.HandleFunc("GET "+sp, s.api(s.withSession(asSaved(func(ss *session, r *http.Request) (any, error) { return ss.info(), nil }))))
	m.HandleFunc("DELETE "+sp, s.api(s.closeSession))
	m.HandleFunc("POST "+sp+"/safe-mode", s.api(s.withSession(s.setSafeMode)))
	m.HandleFunc("POST "+sp+"/ping", s.api(s.withSession(s.ping)))
	m.HandleFunc("GET "+sp+"/databases", s.api(s.withSession(s.databases)))
	m.HandleFunc("POST "+sp+"/database", s.api(s.withSession(s.useDatabase)))
	m.HandleFunc("GET "+sp+"/schemas", s.api(s.withSession(s.schemas)))
	m.HandleFunc("POST "+sp+"/schema", s.api(s.withSession(s.useSchema)))
	m.HandleFunc("GET "+sp+"/objects", s.api(s.withSession(s.objects)))
	m.HandleFunc("GET "+sp+"/objects/find", s.api(s.withSession(s.findObjects)))
	m.HandleFunc("GET "+sp+"/objects/total", s.api(s.withSession(s.objectTotal)))
	m.HandleFunc("GET "+sp+"/object/{what}", s.api(s.withSession(s.object)))
	m.HandleFunc("POST "+sp+"/rows", s.api(s.withSession(s.rows)))
	m.HandleFunc("POST "+sp+"/count", s.api(s.withSession(s.count)))
	m.HandleFunc("POST "+sp+"/exec", s.api(s.withSession(holdsDatabase(s.exec))))
	m.HandleFunc("GET "+sp+"/exec/late", s.api(s.withSession(s.execLate)))
	m.HandleFunc("POST "+sp+"/exec/stream", s.api(s.withSession(holdsDatabase(s.execStream))))
	m.HandleFunc("GET "+sp+"/notices/{rid}", s.api(s.withSession(s.notices)))
	m.HandleFunc("POST "+sp+"/exec/page", s.api(s.withSession(s.execPage)))
	m.HandleFunc("DELETE "+sp+"/cursors/{tab}", s.api(s.withSession(s.dropCursors)))
	m.HandleFunc("POST "+sp+"/pin/{tab}", s.api(s.withSession(s.pinTab)))
	m.HandleFunc("DELETE "+sp+"/pin/{tab}", s.api(s.withSession(s.pinTab)))
	m.HandleFunc("POST "+sp+"/plan/table", s.api(s.withSession(holdsDatabase(s.planTableEdit))))
	m.HandleFunc("POST "+sp+"/explain", s.api(s.withSession(s.explain)))
	m.HandleFunc("POST "+sp+"/tools/schema-diff", s.api(s.withSession(s.schemaDiff)))
	m.HandleFunc("GET "+sp+"/tools/schema-diff", s.api(s.withSession(s.schemaDiffTargets)))
	m.HandleFunc("POST "+sp+"/tools/migration", s.api(s.withSession(s.planMigration)))
	m.HandleFunc("POST "+sp+"/tools/migration/save", s.api(s.withSession(s.saveMigration)))
	m.HandleFunc("POST "+sp+"/tools/data-diff", s.api(s.withSession(s.dataDiff)))
	m.HandleFunc("POST "+sp+"/tools/bulk-update", s.api(s.withSession(holdsDatabase(s.bulkUpdate))))
	m.HandleFunc("POST "+sp+"/tools/fake-rows", s.api(s.withSession(holdsDatabase(s.fakeRows))))
	m.HandleFunc("POST "+sp+"/results/{rid}/whole", s.api(s.withSession(holdsDatabase(s.wholeResult))))
	m.HandleFunc("DELETE "+sp+"/results/{rid}", s.api(s.withSession(s.dropResult)))
	m.HandleFunc("POST "+sp+"/results/{rid}/cells", s.api(s.withSession(s.resultCells)))
	m.HandleFunc("DELETE "+sp+"/plans/{pid}", s.api(s.withSession(s.dropPlan)))
	m.HandleFunc("POST "+sp+"/plan", s.api(s.withSession(holdsDatabase(s.plan))))
	m.HandleFunc("POST "+sp+"/plan/admin", s.api(s.withSession(holdsDatabase(s.planAdmin))))
	m.HandleFunc("POST "+sp+"/plan/undo", s.api(s.withSession(holdsDatabase(s.planUndo))))
	m.HandleFunc("POST "+sp+"/apply", s.api(s.withSession(holdsDatabase(s.apply))))
	m.HandleFunc("POST "+sp+"/apply/cancel", s.api(s.withSession(s.applyCancel))) // without holdsDatabase: it must not wait for what it stops
	m.HandleFunc("POST "+sp+"/export", s.api(s.withSession(holdsDatabase(s.export))))
	m.HandleFunc("POST "+sp+"/import/preview", s.api(s.withSession(s.importPreview)))
	m.HandleFunc("POST "+sp+"/import", s.api(s.withSession(holdsDatabase(s.importStart))))
	m.HandleFunc("POST "+sp+"/search", s.api(s.withSession(s.searchStart)))
	m.HandleFunc("POST "+sp+"/search/{job}/pause", s.api(s.withSession(s.searchPause)))
	m.HandleFunc("POST "+sp+"/search/{job}/resume", s.api(s.withSession(s.searchResume)))
	m.HandleFunc("GET "+sp+"/datatypes", s.api(s.withSession(s.datatypes)))
	m.HandleFunc("POST "+sp+"/structure/plan", s.api(s.withSession(holdsDatabase(s.structurePlan))))
	m.HandleFunc("POST /api/queries/rename", s.api(s.renameQuery))
	m.HandleFunc("GET "+sp+"/jobs", s.api(s.withSession(s.jobs)))
	m.HandleFunc("POST "+sp+"/jobs/{jid}/cancel", s.api(s.withSession(s.jobCancel)))
	m.HandleFunc("GET "+sp+"/jobs/{jid}", s.api(s.withSession(s.jobGet)))
	m.HandleFunc("GET "+sp+"/jobs/{jid}/events", s.api(s.withSession(s.jobEvents)))
	m.HandleFunc("GET "+sp+"/jobs/{jid}/file", s.api(s.withSession(s.jobFile)))
	m.HandleFunc("DELETE "+sp+"/jobs/{jid}", s.api(s.withSession(s.jobStop)))
	m.HandleFunc("GET "+sp+"/processes", s.api(s.withSession(s.processes)))
	m.HandleFunc("POST "+sp+"/notebook", s.api(s.withSession(s.notebookReport)))
	m.HandleFunc("POST "+sp+"/processes/kill", s.api(s.withSession(holdsDatabase(s.killProcess))))
	m.HandleFunc("GET "+sp+"/users", s.api(s.withSession(s.users)))
	m.HandleFunc("POST "+sp+"/users/plan", s.api(s.withSession(holdsDatabase(s.usersPlan))))
	m.HandleFunc("GET "+sp+"/backup/options", s.api(s.withSession(s.backupOptions)))
	m.HandleFunc("POST "+sp+"/backup", s.api(s.withSession(s.backup)))
	m.HandleFunc("POST "+sp+"/restore", s.api(s.withSession(holdsDatabase(s.restore))))
	m.HandleFunc("GET "+sp+"/diagram", s.api(s.withSession(s.diagram)))
	m.HandleFunc("GET "+sp+"/boards/{name}/options", s.api(s.withSession(asSaved(s.boardOptions))))
	m.HandleFunc("POST "+sp+"/boards/{name}/export", s.api(s.withSession(asSaved(s.boardExport))))
	m.HandleFunc("GET "+sp+"/chats", s.api(s.withSession(s.chatList)))
	m.HandleFunc("POST "+sp+"/chats", s.api(s.withSession(s.chatNew)))
	m.HandleFunc("GET "+sp+"/chats/{cid}", s.api(s.withSession(s.chatGet)))
	m.HandleFunc("PUT "+sp+"/chats/{cid}", s.api(s.withSession(s.chatPut)))
	m.HandleFunc("DELETE "+sp+"/chats/{cid}", s.api(s.withSession(s.chatDelete)))
	m.HandleFunc("POST "+sp+"/boards/run", s.api(s.withSession(asSaved(s.boardRun))))
	m.HandleFunc("POST "+sp+"/boards/panel", s.api(s.withSession(asSaved(s.boardPanel))))
	m.HandleFunc("POST "+sp+"/filters/sql", s.api(s.withSession(s.filtersSQL)))
	m.HandleFunc("POST "+sp+"/builder/tables", s.api(s.withSession(s.builderTables)))
	m.HandleFunc("POST "+sp+"/builder/sql", s.api(s.withSession(s.builderSQL)))
	m.HandleFunc("POST "+sp+"/color", s.api(s.withSession(s.setColor)))
	m.HandleFunc("POST "+sp+"/plugins/run", s.api(s.withSession(holdsDatabase(s.pluginRun))))
	m.HandleFunc("POST "+sp+"/assistant", s.api(s.withSession(s.assistant)))
	m.HandleFunc("POST "+sp+"/assistant/stream", s.api(s.withSession(s.assistantStream)))
	m.HandleFunc("GET /api/boards", s.api(s.boards))
	m.HandleFunc("POST /api/boards", s.api(s.boardSave))
	m.HandleFunc("POST /api/boards/duplicate", s.api(s.boardDuplicate))
	m.HandleFunc("PUT /api/boards/{name}", s.api(s.boardPut))
	m.HandleFunc("DELETE /api/boards/{name}", s.api(s.boardDelete))
	m.HandleFunc("GET /api/settings", s.api(s.settings))
	m.HandleFunc("GET /api/settings/schema", s.api(s.settingsSchema))
	m.HandleFunc("GET /api/theme", s.api(s.themePreview))
	m.HandleFunc("PUT /api/settings", s.api(s.putSettings))
	m.HandleFunc("PUT /api/settings/keys", s.api(s.putKeys))
	m.HandleFunc("POST /api/passcode/check", s.api(s.passcodeCheck))
	m.HandleFunc("POST /api/passcode/lock", s.api(s.passcodeLock))
	m.HandleFunc("POST /api/reveal", s.api(s.reveal))
	m.HandleFunc("GET /api/state/groups", s.api(s.getGroups))
	m.HandleFunc("PUT /api/state/groups", s.api(s.putGroups))
	m.HandleFunc("GET /api/state/recent-files", s.api(s.getRecentFiles))
	m.HandleFunc("PUT /api/state/recent-files", s.api(s.putRecentFile))
	m.HandleFunc("POST /api/files/open", s.api(s.openRecentFile))
	m.HandleFunc("GET /api/state/connection-sort", s.api(s.getConnSort))
	m.HandleFunc("PUT /api/state/connection-sort", s.api(s.putConnSort))
	m.HandleFunc("GET /api/state/backup-options", s.api(s.getBackupOptions))
	m.HandleFunc("PUT /api/state/backup-options", s.api(s.putBackupOptions))
	m.HandleFunc("GET /api/assistant/models", s.api(s.assistantModels))
	m.HandleFunc("GET /api/plugins", s.api(s.plugins))
	m.HandleFunc("GET /api/mcp/log", s.api(s.mcpLog))
	m.HandleFunc("GET /api/shared", s.api(s.sharedFolders))
	m.HandleFunc("POST /api/shared/publish", s.api(s.sharedPublish))
	m.HandleFunc("POST /api/shared/pull", s.api(s.sharedPull))
	m.HandleFunc("POST /api/shared/preview", s.api(s.sharedPreview))
	m.HandleFunc("POST /api/shared/push", s.api(s.sharedPush))
	m.HandleFunc("GET /api/schedules", s.api(s.listSchedules))
	m.HandleFunc("POST /api/schedules/run", s.api(s.runSchedule))
	m.HandleFunc("POST /api/schedules/test", s.api(s.testSchedule))
	m.HandleFunc("GET /api/audit", s.api(s.auditLog))
	m.HandleFunc("GET /api/mcp/clients", s.api(s.mcpClients))
	m.HandleFunc("GET /api/mcp/approvals", s.api(func(*http.Request) (any, error) { return s.ap.list(), nil }))
	m.HandleFunc("POST /api/mcp/approvals/{id}", s.api(s.answerApproval))
	m.HandleFunc("GET /api/state/tabs", s.api(s.getTabs))
	m.HandleFunc("PUT /api/state/tabs", s.api(s.putTabs))
	m.HandleFunc("GET /api/console", s.api(s.getConsole))
	m.HandleFunc("DELETE /api/console", s.api(s.clearConsole))
	m.HandleFunc("POST /api/connections/import", s.api(s.importConns))
	m.HandleFunc("GET /api/state/folds", s.api(s.getFolds))
	m.HandleFunc("PUT /api/state/folds", s.api(s.putFolds))
	m.HandleFunc("POST /api/split", s.api(s.split))
	m.HandleFunc("POST /api/format", s.api(s.format))
	m.HandleFunc("POST /api/params", s.api(s.params))
	m.HandleFunc("POST /api/chart", s.api(s.chart))
	// store
	m.HandleFunc("GET /api/history", s.api(s.history))
	m.HandleFunc("DELETE /api/history", s.api(s.deleteHistory))
	m.HandleFunc("GET /api/history/export", s.api(s.exportHistory))
	m.HandleFunc("POST /api/history/import", s.api(s.importHistory))
	m.HandleFunc("GET /api/queries/export", s.api(s.exportQueries))
	m.HandleFunc("POST /api/queries/import-file", s.api(s.importQueryFile))
	m.HandleFunc("GET /api/queries", s.api(s.listQueries))
	m.HandleFunc("GET /api/queries/{path...}", s.api(s.getQuery))
	m.HandleFunc("POST /api/queries", s.api(s.saveQuery))
	m.HandleFunc("PUT /api/queries/{path...}", s.api(s.updateQuery))
	m.HandleFunc("DELETE /api/queries/{path...}", s.api(s.deleteQuery))
	m.HandleFunc("GET /api/state/table", s.api(s.getTableState))
	m.HandleFunc("PUT /api/state/table", s.api(s.putTableState))
	m.HandleFunc("GET /api/state/shortcuts", s.api(s.shortcuts))
	m.HandleFunc("POST /api/state/pin", s.api(s.pin))
	m.HandleFunc("POST /api/state/touch", s.api(s.touch))
	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such endpoint"})
	})
	m.HandleFunc("/", s.static)
	return noFrames(m)
}

// noFrames keeps the app out of other pages: it shows no frames itself, and nothing else has a reason to show it in one.
func noFrames(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		switch r.Header.Get("Sec-Fetch-Dest") {
		case "iframe", "frame", "embed", "object":
			http.Error(w, "manydb cannot be shown inside another page", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// static serves the embedded Vite build; unknown paths fall back to index.html (SPA routing).
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	if name == "index.html" && strings.HasSuffix(r.URL.Path, "/index.html") { // one address for the page, as http.ServeFile has it
		to := "./"
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusMovedPermanently)
		return
	}
	if f := s.webFile(name); f != nil {
		s.serveWebFile(w, r, name, f)
		return
	}
	// below s/ is a page of the app: the name of a table or a saved query at its end may hold a dot
	link := strings.HasPrefix(name, "s/")
	if !link && (strings.HasPrefix(name, "assets/") || path.Ext(name) != "") { // a stale hashed bundle must 404, not get HTML
		http.NotFound(w, r)
		return
	}
	f := s.webFile("index.html")
	if f == nil {
		http.Error(w, "web app not built: run `make web` and rebuild", http.StatusServiceUnavailable)
		return
	}
	s.serveWebFile(w, r, "index.html", f)
}

// webFile is one file of the built web app the way it is sent. The files are part of the binary and never change
// while it runs, so each is hashed and compressed once.
type webFile struct {
	gz    []byte // the gzip form, nil for a file that is compressed already or does not get smaller
	etag  string // of the file; the gzip form adds -gz
	ctype string
}

// compressible are the text formats of a web build; fonts and images are compressed formats already.
var compressible = map[string]bool{".js": true, ".mjs": true, ".css": true, ".html": true, ".svg": true, ".json": true, ".map": true, ".txt": true, ".xml": true, ".webmanifest": true}

// webFile returns the file called name in the web build, nil when there is none (or it is a folder).
func (s *Server) webFile(name string) *webFile {
	if f, ok := s.files.Load(name); ok {
		return f.(*webFile)
	}
	if st, err := fs.Stat(s.dist, name); err != nil || st.IsDir() {
		return nil
	}
	body, err := fs.ReadFile(s.dist, name)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(body)
	f := &webFile{etag: hex.EncodeToString(sum[:12]), ctype: mime.TypeByExtension(path.Ext(name))}
	if f.ctype == "" {
		f.ctype = http.DetectContentType(body)
	}
	if compressible[path.Ext(name)] {
		var b bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&b, gzip.BestCompression) // once per file and process: the smallest form is worth its time
		zw.Write(body)
		zw.Close()
		if b.Len() < len(body) {
			f.gz = b.Bytes()
		}
	}
	got, _ := s.files.LoadOrStore(name, f)
	return got.(*webFile)
}

// hashedName is how the build ends the name of a file it names after its content: -HASH.ext, eight characters.
var hashedName = regexp.MustCompile(`-([A-Za-z0-9_-]{8})\.[a-z0-9]+$`)

// hashed reports whether name is a file of the build that never changes under that name: under assets/, and named
// after its content. The folder alone does not say so (the web app may ship a file with a fixed name there one day,
// and a browser told to keep it for a year cannot be told otherwise), and neither do eight letters (-download.svg):
// a capital has to be among them, which a hash lacks once in seventy times and a file name has by accident only.
func hashed(name string) bool {
	m := hashedName.FindStringSubmatch(name)
	return strings.HasPrefix(name, "assets/") && m != nil && strings.ContainsAny(m[1], "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
}

// serve answers with the file, compressed when the browser takes gzip, and says how long it may be kept: a file
// named after its content never changes and is kept for a year, everything else (the page itself, and any file
// with a fixed name) is checked on every load and answered 304 when it is still the same. Without these headers a
// browser fetched and compiled the whole app again on every load.
func (s *Server) serveWebFile(w http.ResponseWriter, r *http.Request, name string, f *webFile) {
	h := w.Header()
	h.Set("Content-Type", f.ctype)
	if hashed(name) {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	if f.gz != nil {
		h.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			h.Set("Content-Encoding", "gzip")
			h.Set("ETag", `"`+f.etag+`-gz"`)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.gz)) // If-None-Match and Range are answered there
			return
		}
	}
	h.Set("ETag", `"`+f.etag+`"`)
	file, err := s.dist.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	body, ok := file.(io.ReadSeeker)
	if !ok { // a file system whose files cannot seek: read it
		b, _ := io.ReadAll(file)
		body = bytes.NewReader(b)
	}
	http.ServeContent(w, r, "", time.Time{}, body)
}

// acceptsGzip reports whether the request lists gzip among the encodings it takes (and not with q=0).
func acceptsGzip(r *http.Request) bool {
	for _, e := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(e, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		for _, p := range strings.Split(params, ";") {
			if k, v, ok := strings.Cut(p, "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				return err != nil || q > 0
			}
		}
		return true
	}
	return false
}
