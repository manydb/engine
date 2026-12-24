// Package clickhouse is the manydb driver for ClickHouse over the native protocol.
package clickhouse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"manydb/internal/config"
	"manydb/internal/db"
)

func init() { db.Register(driver{}) }

type driver struct{}

func (driver) Name() string { return config.ClickHouse }

var setRe = regexp.MustCompile(`(?is)^\s*SET\s+(\w+)\s*=\s*(.+?)\s*;?\s*$`)

func (driver) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	tc, err := tlsConfig(c)
	if err != nil {
		return nil, err
	}
	user := c.User
	if user == "" {
		user = "default"
	}
	opts := &ch.Options{
		Addr:         []string{net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort()))},
		Auth:         ch.Auth{Database: c.Database, Username: user, Password: c.Password},
		MaxOpenConns: 8 + db.MaxCursors,
		MaxIdleConns: 2,
		Settings:     ch.Settings{},
		DialContext: func(ctx context.Context, addr string) (net.Conn, error) {
			var conn net.Conn
			var err error
			if dial != nil {
				conn, err = dial(ctx, "tcp", addr)
			} else {
				conn, err = (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, "tcp", addr)
			}
			if err != nil {
				return nil, err
			}
			if tc == nil {
				return newWire(conn), nil
			}
			tconn := tls.Client(conn, tc)
			if err := tconn.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return newWire(tconn), nil
		},
	}
	// shortcut: the native client has no per-connection init hook, so `SET k = v` bootstrap
	// statements become client settings (applied to every pooled connection) and any other
	// bootstrap statement runs once on one connection. Upgrade if non-SET bootstrap matters.
	var once []string
	for _, b := range c.Bootstrap {
		if m := setRe.FindStringSubmatch(b); m != nil {
			opts.Settings[m[1]] = settingValue(m[2])
		} else if m := useRe.FindStringSubmatch(b); m != nil { // the session's database, not one connection's
			opts.Auth.Database = m[1] + m[2] + m[3]
		} else {
			once = append(once, b)
		}
	}
	s := &session{opts: *opts, server: db.CursorServer(c)}
	if s.conn, err = ch.Open(opts); err != nil {
		return nil, fmt.Errorf("open clickhouse: %w", err)
	}
	fail := func(err error) (db.Session, error) { s.conn.Close(); return nil, err }
	if err := s.conn.Ping(ctx); err != nil {
		if strings.Contains(err.Error(), "unexpected packet [72]") { // the H of an HTTP answer
			say := fmt.Sprintf("port %d is ClickHouse's HTTP port: use the native protocol's, 9000 or 9440 with TLS", c.EffectivePort())
			err = db.Advise(fmt.Errorf("%s (%w)", say, err), "P"+say[1:]+".")
		}
		return fail(fmt.Errorf("connect to clickhouse: %w", err))
	}
	for _, b := range once {
		if err := s.conn.Exec(untimed{ctx}, b); err != nil {
			return fail(fmt.Errorf("bootstrap (%s): %w", b, err))
		}
	}
	v, err := s.conn.ServerVersion()
	if err != nil {
		return fail(fmt.Errorf("server version: %w", err))
	}
	s.info = "ClickHouse " + v.Version.String()
	rows, err := s.rows(ctx, "SELECT currentDatabase()")
	if err != nil {
		return fail(err)
	}
	s.cur = str(rows[0][0])
	return s, nil
}

func settingValue(v string) any {
	v = strings.Trim(strings.TrimSpace(v), `'"`)
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n
	}
	return v
}

// tlsConfig maps ssl_mode and the cert paths to a tls.Config; nil means plain TCP.
func tlsConfig(c config.Connection) (*tls.Config, error) {
	switch c.SSLMode {
	case "", "prefer", "disable":
		return nil, nil
	case "require", "verify-ca", "verify-full", "verify-identity":
	default:
		return nil, fmt.Errorf("clickhouse: unsupported ssl_mode %q", c.SSLMode)
	}
	cfg := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if c.SSLCA != "" {
		pem, err := os.ReadFile(c.SSLCA)
		if err != nil {
			return nil, fmt.Errorf("ssl_ca: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ssl_ca %s: no certificates found", c.SSLCA)
		}
	}
	if (c.SSLCert == "") != (c.SSLKey == "") {
		return nil, errors.New("ssl_cert and ssl_key must be set together")
	}
	if c.SSLCert != "" {
		pair, err := tls.LoadX509KeyPair(c.SSLCert, c.SSLKey)
		if err != nil {
			return nil, fmt.Errorf("ssl_cert/ssl_key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	switch c.SSLMode {
	case "require":
		cfg.InsecureSkipVerify = true
	case "verify-ca": // verify the chain but not the host name
		cfg.InsecureSkipVerify = true
		cfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
			var certs []*x509.Certificate
			for _, r := range raw {
				cert, err := x509.ParseCertificate(r)
				if err != nil {
					return err
				}
				certs = append(certs, cert)
			}
			if len(certs) == 0 {
				return errors.New("server sent no certificate")
			}
			inter := x509.NewCertPool()
			for _, cert := range certs[1:] {
				inter.AddCert(cert)
			}
			_, err := certs[0].Verify(x509.VerifyOptions{Roots: cfg.RootCAs, Intermediates: inter})
			return err
		}
	}
	return cfg, nil
}

type session struct {
	opts   ch.Options
	info   string
	server string // see db.CursorServer

	mu       sync.RWMutex
	conn     chdriver.Conn
	count    *bool // see mayCount; nil = not asked yet
	cur      string
	colCache map[string][]string
	typed    map[string]db.Dialect        // filled with colCache
	rowCols  map[string][]rowCol          // per table: the columns a SELECT * returns, filled by Columns; what Plan matches rows on
	states   map[string]map[string]string // per table: its columns that are read with an expression (readAs), filled by Columns
}

var dialect = db.ClickHouse

func (s *session) Caps() db.Capabilities {
	return db.Capabilities{Views: true, MatViews: true, ReorderColumns: true, RenameDB: true, ProcessList: true,
		Editor: "sql", Dialect: "clickhouse", DatabaseNoun: "database"}
}

func (s *session) ServerInfo() string { return s.info }

func (s *session) c() chdriver.Conn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conn
}

func (s *session) Ping(ctx context.Context) error { return s.c().Ping(ctx) }

func (s *session) Close() error {
	c := s.c()
	db.CloseCursors(c)
	return c.Close()
}

func (s *session) CurrentDatabase() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cur
}

func (s *session) UseDatabase(ctx context.Context, name string) error {
	s.mu.RLock()
	opts := s.opts
	s.mu.RUnlock()
	opts.Auth.Database = name
	c, err := ch.Open(&opts)
	if err != nil {
		return fmt.Errorf("use database %s: %w", name, err)
	}
	if err := c.Ping(ctx); err != nil {
		c.Close()
		return fmt.Errorf("use database %s: %w", name, err)
	}
	s.mu.Lock()
	old := s.conn
	s.conn, s.cur, s.colCache, s.opts = c, name, nil, opts
	s.mu.Unlock()
	db.CloseCursors(old)
	old.Close()
	return nil
}

func (s *session) Databases(ctx context.Context) ([]string, error) {
	rows, err := s.rows(ctx, "SELECT name FROM system.databases ORDER BY name")
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = str(r[0])
	}
	return out, nil
}

func (s *session) Schemas(context.Context) ([]string, error) { return nil, nil }
func (s *session) CurrentSchema() string                     { return "" }

func (s *session) dbOf(ref db.ObjRef) string {
	if ref.Schema != "" {
		return ref.Schema
	}
	return s.CurrentDatabase()
}

func (s *session) Objects(ctx context.Context, schema string) ([]db.Object, error) {
	rows, err := s.rows(ctx, "SELECT name, engine, total_rows FROM system.tables WHERE database = ? AND NOT startsWith(name, '.inner') ORDER BY name",
		s.dbOf(db.ObjRef{Schema: schema}))
	if err != nil {
		return nil, err
	}
	out := make([]db.Object, len(rows))
	refSchema := "" // refs of another database carry it, or an all-schemas search counts the current one
	if schema != "" && schema != s.CurrentDatabase() {
		refSchema = schema
	}
	for i, r := range rows {
		o := db.Object{ObjRef: db.ObjRef{Schema: refSchema, Name: str(r[0]), Kind: db.KindTable}, Detail: str(r[2])}
		switch str(r[1]) {
		case "View":
			o.Kind = db.KindView
		case "MaterializedView":
			o.Kind = db.KindMatView
		}
		out[i] = o
	}
	return out, nil
}

func (s *session) Columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	rows, err := s.rows(ctx, "SELECT name, type, default_kind, default_expression, is_in_primary_key, comment FROM system.columns WHERE database = ? AND table = ? ORDER BY position",
		s.dbOf(ref), ref.Name)
	if err != nil {
		return nil, err
	}
	out := make([]db.Column, len(rows))
	for i, r := range rows {
		// ClickHouse's primary key is the sorting key and does not make rows unique
		c := db.Column{Name: str(r[0]), OrigName: str(r[0]), Type: str(r[1]), PK: r[4] == uint64(1), KeyNotUnique: r[4] == uint64(1)}
		c.Nullable = strings.HasPrefix(c.Type, "Nullable(")
		kind, expr := str(r[2]), str(r[3])
		switch {
		case kind == "DEFAULT":
			c.Default, c.HasDef = expr, true
		case kind != "":
			c.Extra = kind + " " + expr
		}
		if cm := str(r[5]); cm != "" {
			c.Extra = strings.TrimSpace(c.Extra + " COMMENT " + dialect.Literal(cm))
		}
		out[i] = c
	}
	names, states := []rowCol{}, map[string]string{}
	for i, c := range out {
		states[c.Name] = readAs(c.Name, c.Type)
		out[i].ServerText = strings.Contains(states[c.Name], "toString(")
		if k := str(rows[i][2]); k != "MATERIALIZED" && k != "ALIAS" && k != "EPHEMERAL" { // SELECT * does not return these
			names = append(names, rowCol{c.Name, c.Type})
		}
	}
	cacheKey := s.dbOf(ref) + "." + ref.Name
	s.mu.Lock()
	if s.rowCols == nil {
		s.rowCols = map[string][]rowCol{}
	}
	if s.states == nil {
		s.states = map[string]map[string]string{}
	}
	s.states[cacheKey] = states
	s.rowCols[cacheKey] = names
	s.mu.Unlock()
	return out, nil
}

func (s *session) Indexes(context.Context, db.ObjRef) ([]db.Index, error)          { return nil, nil }
func (s *session) Triggers(context.Context, db.ObjRef) ([]db.Trigger, error)       { return nil, nil }
func (s *session) ForeignKeys(context.Context, db.ObjRef) ([]db.ForeignKey, error) { return nil, nil }

func (s *session) DDL(ctx context.Context, ref db.ObjRef) (string, error) {
	rows, err := s.rows(ctx, "SHOW CREATE TABLE "+dialect.QualifiedName(db.ObjRef{Schema: ref.Schema, Name: ref.Name}))
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("no DDL for %s", ref.Name)
	}
	return str(rows[0][0]) + ";", nil
}

func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	name := dialect.QualifiedName(ref)
	switch kind {
	case db.ScriptCreate:
		return s.DDL(ctx, ref)
	case db.ScriptDrop:
		return "DROP " + s.kindWord(ref) + " " + name + ";", nil
	case db.ScriptTruncate:
		return "TRUNCATE TABLE " + name + ";", nil
	case db.ScriptSelectTop:
		return "SELECT * FROM " + name + " LIMIT 100;", nil
	}
	return "", fmt.Errorf("unknown script kind %q", kind)
}

func dropWord(ref db.ObjRef) string {
	if ref.Kind == db.KindView || ref.Kind == db.KindMatView {
		return "VIEW"
	}
	return "TABLE"
}

// tableCols returns the column names for Any-column filters, and the dialect that knows the types of the columns (both cached per table).
func (s *session) tableCols(ctx context.Context, ref db.ObjRef) ([]string, db.Dialect, error) {
	key := s.dbOf(ref) + "." + ref.Name
	s.mu.RLock()
	cols, ok := s.colCache[key]
	typed := s.typed[key]
	s.mu.RUnlock()
	if ok {
		return cols, typed, nil
	}
	cs, err := s.Columns(ctx, ref)
	if err != nil {
		return nil, dialect, err
	}
	for _, c := range cs {
		if searchable(c.Type) {
			cols = append(cols, c.Name)
		}
	}
	s.mu.Lock()
	if s.colCache == nil {
		s.colCache, s.typed = map[string][]string{}, map[string]db.Dialect{}
	}
	typed = dialect.WithColumns(cs)
	s.colCache[key], s.typed[key] = cols, typed
	s.mu.Unlock()
	return cols, typed, nil
}

// searchable: the "Any column" filter converts every listed column to text for every row, which on
// Map / Array / Nested / JSON columns (OpenTelemetry attributes, say) is slow enough to get the
// connection killed. Those columns are left out of that search; filter on them by name instead.
func searchable(typ string) bool {
	t := strings.TrimPrefix(strings.TrimSuffix(typ, ")"), "LowCardinality(")
	for _, p := range []string{"Map(", "Array(", "Tuple(", "Nested(", "JSON", "Object(", "AggregateFunction(", "SimpleAggregateFunction("} {
		if strings.HasPrefix(t, p) || strings.HasPrefix(strings.TrimPrefix(t, "Nullable("), p) {
			return false
		}
	}
	return true
}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	cols, d, err := s.tableCols(ctx, q.ObjRef)
	if err != nil {
		return nil, err
	}
	sql, args, err := db.BuildSelect(d, q, cols)
	if err != nil {
		return nil, err
	}
	sql = s.finalize(q, sql)
	start := time.Now()
	paged, fixed := s.pageOrder(ctx, q, sql)
	res, err := s.query(ctx, paged, 0, args...)
	var ex *ch.Exception
	if errors.As(err, &ex) && (ex.Code == codeUnknownIdentifier || ex.Code == codeReadonly) { // an old server, or a user who may not change settings
		fixed = false
		res, err = s.query(ctx, sql, 0, args...)
	}
	if err != nil {
		return nil, err
	}
	res.Unordered = !fixed && q.Cut(len(res.Rows))
	res.Duration = time.Since(start)
	return res, nil
}

// finalize puts readAs into the select list: one column that the client cannot decode made the whole table unreadable.
func (s *session) finalize(q db.RowQuery, sql string) string {
	s.mu.RLock()
	states, names := s.states[s.dbOf(q.ObjRef)+"."+q.Name], q.Columns
	if len(names) == 0 {
		for _, c := range s.rowCols[s.dbOf(q.ObjRef)+"."+q.Name] {
			names = append(names, c.name)
		}
	}
	s.mu.RUnlock()
	was, list, found := make([]string, len(names)), make([]string, len(names)), false
	for i, n := range names {
		was[i] = dialect.Quote(n)
		list[i] = was[i]
		if states[n] != "" {
			list[i], found = states[n]+" AS "+was[i], true
		}
	}
	if !found {
		return sql
	}
	old := "SELECT *"
	if len(q.Columns) > 0 {
		old = "SELECT " + strings.Join(was, ", ")
	}
	return "SELECT " + strings.Join(list, ", ") + strings.TrimPrefix(sql, old)
}

const (
	codeUnknownIdentifier = 47
	codeReadonly          = 164
)

// pageOrder gives the pages of a table one order; fixed is false where it cannot. ClickHouse reads in parallel, so without
// an order the pages of an idle table repeat some rows and leave others out, and so do rows with equal values in a sorted
// column.
//
// The order of a MergeTree table is that of the sorting key: the server reads the parts in it and stops at the end of the
// page, and its merge puts rows with the same key in the same order each time. Any other sort looks at every row anyway, so
// there the place of the row on disk decides between equal ones, or, where rows have none (the other engines, a view), the
// other columns. Without a sort those are read with one thread, which goes through them one after another; an account that
// may not change settings gets no fixed order there, and neither do the rows that several servers send.
func (s *session) pageOrder(ctx context.Context, q db.RowQuery, sql string) (paged string, fixed bool) {
	if q.Limit <= 0 {
		return sql, true
	}
	rows, err := s.rows(ctx, "SELECT sorting_key, engine, as_select FROM system.tables WHERE database = ? AND name = ?", s.dbOf(q.ObjRef), q.Name)
	if err != nil || len(rows) != 1 {
		return sql, false
	}
	key, engine, view := str(rows[0][0]), str(rows[0][1]), strings.ToUpper(str(rows[0][2]))
	merge := strings.HasSuffix(engine, "MergeTree")
	tail := dialect.PageTail(q.Limit, q.Offset, true)
	switch {
	case merge && (len(q.Sort) > 0 || len(q.Key) > 0):
		order := ", _part, _part_offset"
		if rest, ok := restOfKey(key, q.Sort); ok && len(q.Key) == 0 {
			order = rest
		}
		return strings.TrimSuffix(sql, tail) + order + tail, true
	case merge && key != "":
		return strings.TrimSuffix(sql, tail) + " ORDER BY " + key + tail, true
	case !merge && (len(q.Sort) > 0 || len(q.Key) > 0):
		cols, all := s.otherCols(q)
		if len(cols) > 0 {
			sql = strings.TrimSuffix(sql, tail) + ", " + strings.Join(cols, ", ") + tail
		}
		return sql, all
	case engine == "View" && strings.Contains(view, "GROUP BY") && !strings.Contains(view, "ORDER BY"):
		// it reads everything for each page: sorting what comes out costs less than doing all of it with one thread
		if cols, all := s.otherCols(q); all && len(cols) > 0 {
			return strings.TrimSuffix(sql, tail) + " ORDER BY " + strings.Join(cols, ", ") + tail, true
		}
	}
	return sql + " SETTINGS max_threads = 1", engine != "Distributed"
}

// otherCols are the columns, quoted, that can follow the sort of q; all is false when some cannot.
func (s *session) otherCols(q db.RowQuery) (out []string, all bool) {
	cols, err := s.matchCols(q.ObjRef)
	all = err == nil
	for _, c := range cols {
		switch {
		case slices.ContainsFunc(q.Sort, func(x db.Sort) bool { return x.Column == c.name }) || slices.Contains(q.Key, c.name):
		case notSortable.MatchString(c.typ):
			all = false
		default:
			out = append(out, dialect.Quote(c.name))
		}
	}
	return out, all
}

// notSortable: types the server does not sort by, or only when a setting allows it.
var notSortable = regexp.MustCompile(`\b(AggregateFunction|JSON|Object|Dynamic|Variant)\b`)

// restOfKey is what has to follow a sort by the first columns of the sorting key, all in one direction, to make it a
// sort by the whole key; ok is false for any other sort.
func restOfKey(key string, sort []db.Sort) (rest string, ok bool) {
	parts := splitKey(key)
	if len(sort) > len(parts) {
		return "", false
	}
	for i, x := range sort {
		if parts[i] != x.Column && parts[i] != dialect.Quote(x.Column) || x.Desc != sort[0].Desc {
			return "", false
		}
	}
	for _, p := range parts[len(sort):] {
		if strings.HasSuffix(p, " DESC") { // servers from 24.10 on: a key of two directions
			return "", false
		}
		if rest += ", " + p; sort[0].Desc {
			rest += " DESC"
		}
	}
	return rest, true
}

// splitKey cuts a sorting key at its outer commas: g, toDate(ts), `a,b`.
func splitKey(key string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(key); i++ {
		switch key[i] {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case '`', '\'', '"':
			for q := key[i]; i+1 < len(key) && key[i+1] != q; i++ {
				if key[i+1] == '\\' {
					i++
				}
			}
			i++
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(key[start:i]))
				start = i + 1
			}
		}
	}
	if last := strings.TrimSpace(key[start:]); last != "" {
		out = append(out, last)
	}
	return out
}

func (s *session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	if estimate && len(q.Filters.Active()) == 0 {
		rows, err := s.rows(ctx, "SELECT total_rows FROM system.tables WHERE database = ? AND name = ?", s.dbOf(q.ObjRef), q.Name)
		if err != nil {
			return db.Count{}, err
		}
		if len(rows) == 1 {
			if n, ok := rows[0][0].(uint64); ok {
				return db.Count{N: int64(n)}, nil
			}
		}
	}
	cols, d, err := s.tableCols(ctx, q.ObjRef)
	if err != nil {
		return db.Count{}, err
	}
	sql, args, err := db.BuildCount(d, q, cols)
	if err != nil {
		return db.Count{}, err
	}
	rows, err := s.rows(ctx, sql, args...)
	if err != nil {
		return db.Count{}, err
	}
	n, _ := rows[0][0].(uint64)
	return db.Count{N: int64(n), Exact: true}, nil
}

// rows runs a metadata query and returns all its rows.
func (s *session) rows(ctx context.Context, sql string, args ...any) ([][]any, error) {
	res, err := s.query(ctx, sql, 0, args...)
	if err != nil {
		return nil, err
	}
	return res.Rows, nil
}

func (s *session) query(ctx context.Context, sql string, limit int, args ...any) (*db.Result, error) {
	ctx, cancel := context.WithCancel(ctx) // closing rows early would drain the whole result: cancel instead
	defer cancel()
	r, err := s.send(ctx, s.c(), sql, args...)
	if err != nil {
		return nil, err
	}
	defer r.rows.Close()
	res, err := r.page(limit)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		cancel()
	}
	return res, nil
}

// run executes a statement without a result set. Mutations are made synchronous so the UI
// sees their effect at once; the setting is skipped for reads because readonly users may not set it.
func (s *session) run(ctx context.Context, sql string, args ...any) (uint64, error) {
	return s.runWith(ctx, ch.Settings{"mutations_sync": 1}, sql, args...)
}

func (s *session) runWith(ctx context.Context, set ch.Settings, sql string, args ...any) (uint64, error) {
	var wrote atomic.Uint64
	ctx = ch.Context(untimed{ctx}, ch.WithSettings(set), ch.WithProgress(func(p *ch.Progress) { wrote.Add(p.WroteRows) }))
	err := s.c().Exec(ctx, sql, args...)
	return wrote.Load(), err
}

// useRe matches USE <db>; it must switch the session, not one pooled connection.
var useRe = regexp.MustCompile("(?is)^" + chWS + "use" + chWS1 + "(?:`([^`]+)`|\"([^\"]+)\"|([^\\s;`\"/-][^\\s;`\"/]*))" + chWS + ";?" + chWS + "$")

// chWS is whitespace or comments, so "-- note\nUSE db" still switches the session.
const chWS = `(?:\s|--[^\n]*(?:\n|$)|/\*.*?\*/)*`
const chWS1 = `(?:\s|--[^\n]*(?:\n|$)|/\*.*?\*/)+`

// rowsRe matches the statements that are not reads and still answer rows: what CHECK TABLE found, what KILL stopped.
var rowsRe = regexp.MustCompile("(?i)^" + chWS + `(check|kill|backup|restore)\b`)

// outfileRe finds SELECT ... INTO OUTFILE 'name'. The server ignores the clause and answers the rows.
var outfileRe = regexp.MustCompile(`(?is)^` + chWS + `(select|with|from)\b.*\binto` + chWS1 + `outfile` + chWS + `'`)

func (s *session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun("clickhouse", stmt); res != nil {
		return res, nil
	}
	start := time.Now()
	if m := useRe.FindStringSubmatch(stmt); m != nil {
		if err := s.UseDatabase(ctx, m[1]+m[2]+m[3]); err != nil {
			return nil, err
		}
		return &db.Result{Message: "Database changed", Duration: time.Since(start)}, nil
	}
	db.YieldFor(s.server, "clickhouse", stmt)
	if setLimitRe.MatchString(stmt) { // the user's own
		s.setCount(false)
	}
	var res *db.Result
	read := db.IsReadOnly("clickhouse", stmt)
	if read || rowsRe.MatchString(stmt) {
		err := s.checkReadable(ctx, stmt)
		if err != nil {
			return nil, err
		}
		if res, err = s.query(ctx, stmt, limit); !read && errors.Is(err, io.EOF) { // KILL that found nothing ends without a header
			res = &db.Result{Message: "Nothing to stop"}
		} else if err != nil {
			return nil, err
		}
	} else if outfileRe.MatchString(stmt) {
		return nil, errors.New("INTO OUTFILE is a feature of clickhouse-client, nothing was written: run the query without it and export the result")
	} else {
		n, err := s.run(ctx, stmt)
		if err != nil {
			return nil, fmt.Errorf("exec: %w", stopped(ctx, err))
		}
		res = &db.Result{Affected: int64(n), Message: "Statement executed"}
		if n > 0 {
			res.Message = fmt.Sprintf("%d rows affected", n)
		}
	}
	if !read {
		s.invalidate()
		s.forgetRowCols()
	}
	if !res.HasRows && res.Message == "" {
		res.Message = "OK"
	}
	res.Duration = time.Since(start)
	return res, nil
}

func (s *session) invalidate() {
	s.mu.Lock()
	s.colCache = nil
	s.mu.Unlock()
}

func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	defer s.invalidate()
	db.YieldCursors(s.server)
	for _, st := range stmts {
		if st.Convert == nil {
			continue
		}
		if err := s.convertible(ctx, st.Convert); err != nil {
			return db.NothingSaved(fmt.Errorf("nothing was changed, the values of %s do not fit or could not be tried: %w: %s", st.Convert.Column, err, st.Shown()))
		}
	}
	for _, st := range stmts { // a mutation that matches nothing succeeds: ask before anything is sent
		if st.Check == nil {
			continue
		}
		rows, err := s.rows(ctx, st.Check.Text, st.Check.Args...)
		if err != nil {
			return fmt.Errorf("%s: %w", st.Shown(), err)
		}
		if rows[0][0] == uint64(0) {
			return fmt.Errorf("nothing was sent: %w: %s", db.ErrRowGone, st.Shown())
		}
	}
	for i, together := 0, 1; i < len(stmts); i += together {
		st := stmts[i]
		if together = sameInsert(stmts[i:]); together > 1 {
			if err := s.insertRows(ctx, stmts, i, i+together); err != nil {
				return db.StoppedAt(i, err)
			}
			continue
		}
		if !rowMutation.MatchString(st.Text) { // DDL may change the columns Plan matches rows on
			s.forgetRowCols()
		}
		var before []mutation
		var berr error
		if st.Check != nil {
			before, berr = s.mutations(ctx, st.Check.Ref)
		}
		_, err := s.run(ctx, st.Text, st.Args...)
		if err != nil && st.Check != nil {
			err = s.afterFailedEdit(ctx, err, st.Check.Ref, before, berr == nil)
		} else if err != nil && st.Convert != nil && ctx.Err() == nil {
			err = s.unconvert(err, st.Convert)
		} else if err != nil {
			err = stopped(ctx, err)
		}
		if err != nil {
			return db.StoppedAt(i, fmt.Errorf("%s: %w", st.Shown(), err))
		}
	}
	return nil
}

// stopped is the error of a write that was cancelled or ran out of time. ClickHouse takes nothing back: a mutation (ALTER
// TABLE ... UPDATE or DELETE) goes on without us, and an INSERT keeps the blocks it has written.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	return db.Unconfirmed(fmt.Errorf("%w (a mutation goes on in the background, see system.mutations; KILL MUTATION ends it)", err))
}

type mutation struct {
	id     string
	done   bool
	failed string // the last error, while it is not done
}

func (s *session) mutations(ctx context.Context, ref db.ObjRef) ([]mutation, error) {
	rows, err := s.rows(ctx, "SELECT mutation_id, toBool(is_done), latest_fail_reason FROM system.mutations WHERE database = ? AND table = ?", s.dbOf(ref), ref.Name)
	out := make([]mutation, len(rows))
	for i, r := range rows {
		out[i] = mutation{str(r[0]), r[1] == true, str(r[2])}
	}
	return out, err
}

// afterFailedEdit says what became of an edit that came back with err. A mutation is a job of the server's: it goes on
// when nobody waits for it any more, and one that failed is tried again for ever, fails every later change of the
// table with it, and would still be applied once the cause is gone. So that one is killed.
func (s *session) afterFailedEdit(ctx context.Context, err error, ref db.ObjRef, before []mutation, known bool) error {
	var ex *ch.Exception
	gaveUp := ctx.Err() != nil
	if !gaveUp && (!errors.As(err, &ex) || ex.Code != codeUnfinished) {
		return err // refused: there is no mutation
	}
	qctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	now, qerr := s.mutations(qctx, ref)
	var ours []mutation
	for _, m := range now {
		if !slices.ContainsFunc(before, func(b mutation) bool { return b.id == m.id }) && (gaveUp || strings.Contains(ex.Message, m.id)) {
			ours = append(ours, m)
		}
	}
	if !known || qerr != nil || len(ours) != 1 { // none, or another client's of the same moment
		if gaveUp {
			return db.Unconfirmed(fmt.Errorf("%w (nobody waits for the change any more, and it is not known whether the server has it: reload the table before you repeat it)", err))
		}
		return fmt.Errorf("%w (the failed change may still be waiting on the server, where it blocks every later one: look in system.mutations and end it with KILL MUTATION)", err)
	}
	m := ours[0]
	switch {
	case gaveUp && m.done:
		return nil
	case gaveUp && m.failed == "":
		return db.Unconfirmed(fmt.Errorf("%w (manydb stopped waiting, but the server is still working on the change and will apply it: reload the table in a while; KILL MUTATION WHERE mutation_id = '%s' ends it)", err, m.id))
	}
	if gaveUp {
		err = fmt.Errorf("%w: %s", err, m.failed)
	}
	if _, kerr := s.rows(qctx, "KILL MUTATION WHERE database = ? AND table = ? AND mutation_id = ? SYNC", s.dbOf(ref), ref.Name, m.id); kerr != nil {
		return fmt.Errorf("%w (the failed change is still waiting on the server, where it blocks every later one: KILL MUTATION WHERE mutation_id = '%s' ends it)", err, m.id)
	}
	return fmt.Errorf("%w (manydb ended the failed mutation: nothing of it is left on the server)", err)
}

// codeUnfinished is UNFINISHED: a mutation that was waited for failed.
const codeUnfinished = 341

// rowMutation matches the statements Plan generates for row edits: they leave the columns as they were.
var rowMutation = regexp.MustCompile(`(?is)^\s*(insert\s|alter\s+table\s+\S+\s+(update|delete)\b)`)

func (s *session) forgetRowCols() {
	s.mu.Lock()
	s.rowCols = nil
	s.mu.Unlock()
}

// noteMatchAll is added to the previewed text of an edit that matches the row on every column value.
const noteMatchAll = "  -- matches the row on every column value: the ClickHouse sorting key is not unique"

// Plan builds the row edits. ClickHouse has no unique key (the primary key is the sorting key, which
// many rows can share), so an UPDATE or DELETE is only addressed to one row when it matches on every
// column; an edit keyed on less is refused instead of silently changing every row that shares the key.
func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	typed := make([]db.Change, len(changes))
	for i, c := range changes {
		typed[i] = c
		cols, err := s.matchCols(c.ObjRef)
		if err != nil {
			return nil, err
		}
		types := map[string]string{}
		for _, col := range cols {
			types[col.name] = col.typ
		}
		typed[i].Set = make([]db.KeyVal, len(c.Set))
		for j, kv := range c.Set {
			if why := db.ClickHouseHolds(types[kv.Col], kv.Val, s.serverZone); why != "" {
				return nil, fmt.Errorf("column %q: %s", kv.Col, why)
			}
			typed[i].Set[j] = db.KeyVal{Col: kv.Col, Val: cellValue(types[kv.Col], kv.Val, s.serverZone)}
		}
		if c.Kind == db.Insert {
			continue
		}
		typed[i].Key = make([]db.KeyVal, len(c.Key))
		for j, kv := range c.Key {
			typed[i].Key[j] = db.KeyVal{Col: kv.Col, Val: keyValue(kv.Col, types[kv.Col], kv.Val)}
		}
		have := map[string]bool{}
		for _, k := range c.Key {
			have[k.Col] = true
		}
		for _, col := range cols {
			if n := col.name; !have[n] {
				verb := "update"
				if c.Kind == db.Delete {
					verb = "delete from"
				}
				return nil, fmt.Errorf("cannot %s %s: the ClickHouse sorting key is not unique, so the row can only be addressed by all of its column values, and %q is not among them (show every column)", verb, c.Name, n)
			}
		}
	}
	out, err := db.PlanSQL(dialect, typed)
	if err != nil {
		return nil, err
	}
	for i, c := range typed {
		if c.Kind == db.Insert {
			continue
		}
		out[i].Display = out[i].Shown() + noteMatchAll
		out[i].Check = db.CheckOf(dialect, c)
	}
	return out, nil
}

// serverZone is the time zone of the columns that name none.
func (s *session) serverZone() *time.Location {
	if v, err := s.c().ServerVersion(); err == nil && v.Timezone != nil {
		return v.Timezone
	}
	return time.UTC
}

// matchCols are the columns of ref that a row match must cover.
func (s *session) matchCols(ref db.ObjRef) ([]rowCol, error) {
	key := s.dbOf(ref) + "." + ref.Name
	s.mu.RLock()
	cols, ok := s.rowCols[key]
	s.mu.RUnlock()
	if ok {
		return cols, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := s.Columns(ctx, ref); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rowCols[key], nil
}

func (s *session) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	rows, err := s.rows(ctx, "SELECT query_id, user, current_database, is_cancelled, elapsed, query FROM system.processes WHERE query_id != queryID() ORDER BY elapsed DESC")
	if err != nil {
		return nil, err
	}
	out := make([]db.ProcessInfo, len(rows))
	for i, r := range rows {
		state := "Running"
		if r[3] == uint64(1) {
			state = "Cancelled"
		}
		el, _ := r[4].(float64)
		out[i] = db.ProcessInfo{ID: str(r[0]), User: str(r[1]), DB: str(r[2]), State: state,
			Elapsed: time.Duration(el * float64(time.Second)), Query: str(r[5])}
	}
	return out, nil
}

func (s *session) Kill(ctx context.Context, id string) error {
	if _, err := s.rows(ctx, "KILL QUERY WHERE query_id = ? SYNC", id); errors.Is(err, io.EOF) {
		return errors.New("kill query: it has already ended")
	} else if err != nil {
		return fmt.Errorf("kill query: %w", err)
	}
	return nil
}
