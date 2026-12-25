// Package mysql is the MySQL / MariaDB driver (go-sql-driver/mysql through database/sql).
package mysql

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/iam"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

// drv is the MySQL driver; its zero value is "mysql". New builds a sibling that speaks the same
// protocol under another registered name (MariaDB), with its capabilities adjusted by adjust.
type drv struct {
	name   string
	adjust func(*db.Capabilities)
}

// New returns a driver registered under name that reuses this package's session code.
func New(name string, adjust func(*db.Capabilities)) db.Driver { return drv{name, adjust} }

func (d drv) Name() string {
	if d.name == "" {
		return "mysql"
	}
	return d.name
}

var caps = db.Capabilities{
	Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Functions: true,
	ReorderColumns: true, Transactions: true, ProcessList: true, Users: true,
	Editor: "sql", Dialect: "mysql", DatabaseNoun: "database",
	CloneNote: "Foreign keys and triggers are not copied.", KeepZero: true,
}

type session struct {
	conn config.Connection
	dial db.DialFunc
	caps db.Capabilities
	// strings is Capabilities.Strings as the newest connection answered, or after the last SET of a pinned one.
	strings atomic.Value
	opened  string // what it was when a pinned connection was opened

	mu     sync.RWMutex
	pool   *sql.DB
	dbname string
	cols   map[string][]string // column names per table, for Any-column filters
	// MariaDB system-versioned tables (seen by Objects and Columns), which cannot be TRUNCATEd and
	// refuse ALTER unless system_versioning_alter_history=KEEP.
	versioned map[string]bool

	info  string
	maria bool

	cursors bool            // cut results may stay open (cursor.go)
	locking map[string]bool // database -> it has tables whose readers block writers (guarded by mu, see mvccOnly)

	tx     db.TxTrack // of a pinned connection (guarded by mu)
	pinned bool       // set by Pin: the one connection holds a transaction, so it is never cancelled or silently replaced
}

func (d drv) Open(ctx context.Context, conn config.Connection, dial db.DialFunc) (db.Session, error) {
	s := &session{conn: conn, dial: dial, caps: caps, cols: map[string][]string{}, versioned: map[string]bool{}, cursors: d.Name() == config.MySQL || d.Name() == config.MariaDB}
	if d.adjust != nil {
		d.adjust(&s.caps)
	}
	pool, err := s.openPool(ctx, conn.Database)
	if err != nil {
		return nil, err
	}
	s.pool = pool
	var version string
	var cur sql.NullString
	if err := pool.QueryRowContext(ctx, "SELECT VERSION(), DATABASE()").Scan(&version, &cur); err != nil {
		pool.Close()
		return nil, fmt.Errorf("read server version: %w", err)
	}
	s.info, s.maria = serverInfo(version)
	s.dbname = cur.String
	return s, nil
}

func serverInfo(version string) (string, bool) {
	if i := strings.Index(version, "-MariaDB"); i >= 0 {
		return "MariaDB " + version[:i], true
	}
	return "MySQL " + version, false
}

func (s *session) engine() string {
	if s.maria {
		return "MariaDB"
	}
	return "MySQL"
}

// bootConnector runs the Bootstrap statements on every new physical connection.
type bootConnector struct {
	driver.Connector
	stmts []string
	rules func(string) // gets what stringRules answered for the connection
}

const stringRules = "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client"

// readRules asks a new connection for its string rules. A server that does not answer keeps MySQL's default.
func readRules(ctx context.Context, c driver.Conn) string {
	q, ok := c.(driver.QueryerContext)
	if !ok {
		return ""
	}
	rows, err := q.QueryContext(ctx, stringRules, nil)
	if err != nil {
		return ""
	}
	defer rows.Close()
	v := make([]driver.Value, len(rows.Columns()))
	if len(v) != 2 || rows.Next(v) != nil {
		return ""
	}
	return db.MySQLStrings(text(v[0]), text(v[1]))
}

func text(v driver.Value) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	s, _ := v.(string)
	return s
}

func (b bootConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := b.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	ex, ok := c.(driver.ExecerContext)
	if !ok {
		c.Close()
		return nil, errors.New("mysql connection cannot run bootstrap statements")
	}
	for _, st := range b.stmts {
		if _, err := ex.ExecContext(ctx, st, nil); err != nil {
			c.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	b.rules(readRules(ctx, c))
	return c, nil
}

// onceConnector allows one physical connection: database/sql would otherwise quietly open a new one
// after the pinned connection dropped, and the next statement would run outside the lost transaction.
type onceConnector struct {
	driver.Connector
	n atomic.Int32
}

func (o *onceConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if o.n.Add(1) > 1 {
		return nil, db.ErrPinGone
	}
	return o.Connector.Connect(ctx)
}

// iamConnector signs an RDS IAM token into the password of each new connection.
type iamConnector struct {
	cfg  *gomysql.Config
	conn config.Connection
}

func (i iamConnector) Connect(ctx context.Context) (driver.Conn, error) {
	tok, err := iam.Token(ctx, i.conn)
	if err != nil {
		return nil, err
	}
	cfg := i.cfg.Clone()
	cfg.Passwd = tok
	c, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return c.Connect(ctx)
}

func (i iamConnector) Driver() driver.Driver { return gomysql.MySQLDriver{} }

func (s *session) openPool(ctx context.Context, dbname string) (*sql.DB, error) {
	pool, err := s.openPoolAs(ctx, dbname, true)
	if err == nil && s.multibyte() { // the driver escapes byte by byte: let the server take the values apart from the text
		pool.Close()
		pool, err = s.openPoolAs(ctx, dbname, false)
	}
	return pool, err
}

// multibyte: a backslash can be the second byte of a character in the session's character set.
func (s *session) multibyte() bool { return strings.Contains(s.Caps().Strings, db.LexMultibyte) }

var errMultibyte = errors.New("SET NAMES chose a character set in which values cannot be written safely: SET NAMES utf8mb4 first, or release the pin")

func (s *session) openPoolAs(ctx context.Context, dbname string, interpolate bool) (*sql.DB, error) {
	cfg := gomysql.NewConfig()
	cfg.User, cfg.Passwd = s.conn.User, s.conn.Password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(s.conn.Host, strconv.Itoa(s.conn.EffectivePort()))
	cfg.DBName = dbname
	cfg.Loc = time.UTC // ParseTime stays off: the driver turns 2024-05-00 into 2024-04-30 (see fromBytes)
	cfg.Timeout = 10 * time.Second
	cfg.DialFunc = hearGreeting(s.dial)
	cfg.Logger = &gomysql.NopLogger{} // it writes to stderr, over the terminal UI; the errors come back from the calls anyway
	// Client-side placeholder interpolation: one round trip per query instead of prepare + execute.
	// The driver escapes by the NO_BACKSLASH_ESCAPES mode, but not by the character set (see openPool).
	cfg.InterpolateParams = interpolate
	if s.conn.Encoding != "" {
		if err := cfg.Apply(gomysql.Charset(s.conn.Encoding, "")); err != nil { // in Params it would be sent as SET charset = ...
			return nil, fmt.Errorf("encoding %q: %w", s.conn.Encoding, err)
		}
	}
	var err error
	tc := s.conn
	if tc.IAMAuth {
		switch tc.SSLMode {
		case "":
			tc.SSLMode = "require" // RDS accepts IAM tokens over TLS only
		case "disable", "prefer":
			return nil, fmt.Errorf("iam_auth needs TLS: ssl_mode %q would send the IAM token unencrypted (use require, verify-ca or verify-full)", tc.SSLMode)
		}
	}
	if cfg.TLS, cfg.AllowFallbackToPlaintext, err = tlsConfig(tc); err != nil {
		return nil, err
	}
	c, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("mysql config: %w", err)
	}
	var base driver.Connector = c
	if s.conn.IAMAuth { // a fresh token for every new physical connection: they expire after 15 minutes
		cfg.AllowCleartextPasswords = true
		base = iamConnector{cfg, s.conn}
	}
	side := base
	if s.pinned {
		base = &onceConnector{Connector: base}
	}
	boot := s.conn.Bootstrap
	if s.conn.ReadOnly { // the server refuses writes too, not only the client keyword check
		boot = append([]string{"SET SESSION TRANSACTION READ ONLY"}, boot...)
	}
	if s.cursors {
		base = patientConnector{base}
	}
	pool := sql.OpenDB(bootConnector{killConnector{base, side}, boot, func(r string) { s.strings.Store(r) }})
	pool.SetMaxOpenConns(8 + db.MaxCursors)
	pool.SetMaxIdleConns(8) // the default of 2 would close and reopen connections under the UI's parallel loads
	pool.SetConnMaxIdleTime(5 * time.Minute)
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to %s: %w", cfg.Addr, err)
	}
	return pool, nil
}

// tlsConfig maps ssl_mode to a client TLS config; the bool allows falling back to plaintext (prefer).
func tlsConfig(c config.Connection) (*tls.Config, bool, error) {
	mode := c.SSLMode
	if mode == "" || mode == "disable" {
		return nil, false, nil
	}
	t := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if c.SSLCA != "" {
		pem, err := os.ReadFile(c.SSLCA)
		if err != nil {
			return nil, false, fmt.Errorf("ssl_ca: %w", err)
		}
		t.RootCAs = x509.NewCertPool()
		if !t.RootCAs.AppendCertsFromPEM(pem) {
			return nil, false, fmt.Errorf("ssl_ca %s: no certificates found", c.SSLCA)
		}
	}
	if c.SSLCert != "" || c.SSLKey != "" {
		pair, err := tls.LoadX509KeyPair(c.SSLCert, c.SSLKey)
		if err != nil {
			return nil, false, fmt.Errorf("ssl_cert/ssl_key: %w", err)
		}
		t.Certificates = []tls.Certificate{pair}
	}
	switch mode {
	case "prefer":
		t.InsecureSkipVerify = true
		return t, true, nil
	case "require":
		t.InsecureSkipVerify = true
	case "verify-ca": // verify the chain but not the host name
		t.InsecureSkipVerify = true
		t.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server sent no certificate")
			}
			inter := x509.NewCertPool()
			for _, ic := range cs.PeerCertificates[1:] {
				inter.AddCert(ic)
			}
			_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: t.RootCAs, Intermediates: inter})
			return err
		}
	case "verify-full", "verify-identity":
	default:
		return nil, false, fmt.Errorf("unsupported ssl_mode %q for mysql (want disable|prefer|require|verify-ca|verify-full|verify-identity)", mode)
	}
	return t, false, nil
}

func (s *session) Caps() db.Capabilities {
	c := s.caps
	c.Strings, _ = s.strings.Load().(string)
	return c
}

func (s *session) ServerInfo() string { return s.info }
func (s *session) Close() error {
	db.CloseCursors(s.db())
	return s.db().Close()
}
func (s *session) Ping(ctx context.Context) error {
	return s.db().PingContext(ctx)
}

func (s *session) db() *sql.DB {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pool
}

func (s *session) CurrentDatabase() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dbname
}

func (s *session) Schemas(context.Context) ([]string, error) { return nil, nil }
func (s *session) CurrentSchema() string                     { return "" }

// UseDatabase reopens the pool: USE would only change one pooled connection.
func (s *session) UseDatabase(ctx context.Context, name string) error {
	pool, err := s.openPool(ctx, name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	old := s.pool
	s.pool, s.dbname, s.cols, s.versioned = pool, name, map[string][]string{}, map[string]bool{}
	s.mu.Unlock()
	db.CloseCursors(old)
	old.Close()
	return nil
}

// noteVersioned records whether schema.name is a system-versioned table.
func (s *session) noteVersioned(schema, name string, v bool) {
	s.mu.Lock()
	if s.versioned == nil {
		s.versioned = map[string]bool{}
	}
	s.versioned[schema+"."+name] = v
	s.mu.Unlock()
}

func (s *session) isVersioned(schema, name string) bool {
	if schema == "" {
		schema = s.CurrentDatabase()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.versioned[schema+"."+name]
}

func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := slices.Clone(db.WithSeen(changes))
	for i := range out {
		c := &out[i]
		if slices.ContainsFunc(c.Key, func(kv db.KeyVal) bool { _, ok := kv.Val.(float64); return ok }) {
			reals, err := s.colsOfType(ctx, c.ObjRef, "float")
			if err != nil {
				return nil, err
			}
			c.Key = sqlbase.RealKeys(c.Key, func(col string) bool { return reals[col] != "" })
		}
		if !slices.ContainsFunc(c.Set, func(kv db.KeyVal) bool { _, ok := kv.Val.(string); return ok }) {
			continue
		}
		bits, err := s.colsOfType(ctx, c.ObjRef, "bit")
		if err != nil {
			return nil, err
		}
		if c.Set, err = db.TypeValues("mysql", bits, c.Set); err != nil {
			return nil, err
		}
	}
	stmts, err := db.PlanSQL(db.MySQL, out)
	if err != nil {
		return nil, err
	}
	return s.keepZeros(ctx, out, stmts)
}

// colsOfType maps the columns of a table that have the type typ to it (cached with the filter columns, so DDL clears it).
func (s *session) colsOfType(ctx context.Context, ref db.ObjRef, typ string) (map[string]string, error) {
	key := typ + "\x00" + ref.Schema + "." + ref.Name
	s.mu.RLock()
	names, ok := s.cols[key]
	pool := s.pool
	s.mu.RUnlock()
	if !ok && pool != nil {
		rows, err := pool.QueryContext(ctx, "SELECT COLUMN_NAME FROM information_schema.columns WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND DATA_TYPE = ?", s.schemaOf(ref), ref.Name, typ)
		if err != nil {
			return nil, fmt.Errorf("column types: %w", err)
		}
		defer rows.Close()
		names = []string{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return nil, fmt.Errorf("column types: %w", err)
			}
			names = append(names, n)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("column types: %w", err)
		}
		s.mu.Lock()
		s.cols[key] = names
		s.mu.Unlock()
	}
	out := map[string]string{}
	for _, n := range names {
		out[n] = typ
	}
	return out, nil
}

type exactKey struct{}

// exact makes the queries of ctx prepared ones when the table has a FLOAT column: in the text that the server sends
// otherwise, such a value has six digits, and a row whose key was cut is not found again.
func (s *session) exact(ctx context.Context, ref db.ObjRef) context.Context {
	if cols, err := s.colsOfType(ctx, ref, "float"); err != nil || len(cols) == 0 {
		return ctx
	}
	return context.WithValue(ctx, exactKey{}, true)
}

// exactSelect is exact for a statement of the editor whose rows can be edited.
func (s *session) exactSelect(ctx context.Context, stmt string) context.Context {
	if schema, table, ok := db.EditableSelect(stmt, s.Caps().Lexer()); ok {
		return s.exact(ctx, db.ObjRef{Schema: schema, Name: table})
	}
	return ctx
}

// convertArg turns the UI's special cell values into driver values.
func convertArg(a any) any {
	switch a {
	case db.Null:
		return nil
	case db.Empty:
		return ""
	}
	switch x := a.(type) {
	case db.Expr:
		return string(x)
	case time.Time: // as text: the driver takes 0001-01-01 for Go's "no time" and sends 0000-00-00, which is another date
		if _, off := x.Zone(); off != 0 {
			x = x.UTC()
		}
		return db.FormatValue(x)
	}
	return a
}

// isDDL: MySQL commits implicitly around these, so a transaction cannot undo them.
func isDDL(text string) bool {
	f := strings.Fields(text)
	if len(f) > 2 && strings.EqualFold(f[0], "SET") && strings.EqualFold(f[1], "STATEMENT") { // MariaDB: SET STATEMENT v=x FOR <stmt>
		for i, w := range f {
			if strings.EqualFold(w, "FOR") {
				f = f[i+1:]
				break
			}
		}
	}
	if len(f) == 0 {
		return false
	}
	switch strings.ToUpper(f[0]) {
	case "CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE", "GRANT", "REVOKE":
		return true
	}
	return false
}

var errReadOnly = errors.New("connection is read_only")

// Atomic is db.AtomicSession: a batch with DDL runs without a transaction (applyDDL).
func (s *session) Atomic(stmts []db.Statement) bool {
	return !slices.ContainsFunc(stmts, func(st db.Statement) bool { return isDDL(st.Text) })
}

func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	if s.conn.ReadOnly {
		for _, st := range stmts {
			if !st.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), st.Text) {
				return errReadOnly
			}
		}
	}
	db.YieldCursors(db.CursorServer(s.conn))
	for _, st := range stmts {
		if isDDL(st.Text) {
			return s.applyDDL(ctx, stmts)
		}
	}
	c, err := s.db().Conn(ctx)
	if err != nil {
		return fmt.Errorf("get connection: %w", err)
	}
	defer c.Close()
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	for i, st := range stmts {
		if err := applyOne(ctx, tx, stmts, i); err != nil {
			tx.Rollback()
			discard(c) // it may hold settings that the rest of the batch would have put back (a dump's SET foreign_key_checks = 0)
			return s.kept(ctx, stmts, i, fmt.Errorf("statement %d (%s): %w", i+1, st.Shown(), err))
		}
	}
	s.mu.Lock()
	s.cols = map[string][]string{} // DDL may have changed column lists
	s.mu.Unlock()
	return db.CommitTx(ctx, tx, answered)
}

// kept adds to err, with which stmts[i] ended a transaction, what the ROLLBACK did not take back: a table of an engine without
// transactions (MyISAM, MEMORY, Aria) keeps every row that was written.
func (s *session) kept(ctx context.Context, stmts []db.Statement, i int, err error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second) // err may be a cancel
	defer cancel()
	seen := map[db.ObjRef]bool{}
	keeps := func(st db.Statement) bool {
		var ref db.ObjRef
		switch {
		case st.Row != nil:
			ref = st.Row.Ref
		case st.Check != nil:
			ref = st.Check.Ref
		default:
			return false
		}
		k, ok := seen[ref]
		if !ok {
			var n int
			e := s.db().QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES t JOIN information_schema.ENGINES e ON e.ENGINE = t.ENGINE WHERE e.TRANSACTIONS = 'NO' AND t.TABLE_SCHEMA = COALESCE(NULLIF(?, ''), DATABASE()) AND t.TABLE_NAME = ?", ref.Schema, ref.Name).Scan(&n)
			k = e == nil && n > 0
			seen[ref] = k
		}
		return k
	}
	var done []int
	for j := range stmts[:i] {
		if keeps(stmts[j]) {
			done = append(done, j)
		}
	}
	if len(done) > 0 {
		err = fmt.Errorf("%w (%d of %d statements were already applied and stay applied: the engine of their table has no transactions)", err, len(done), len(stmts))
		for j, st := range stmts[:i] {
			if st.Text == db.KeepZero || st.Text == db.KeepZeroEnd { // else the row between them would not count as saved
				done = append(done, j)
			}
		}
	}
	if !errors.Is(err, db.ErrRowGone) && !answered(err) && keeps(stmts[i]) {
		err = db.Unconfirmed(err)
	}
	return db.PartlyApplied(err, done)
}

// answered: the server refused the COMMIT itself, and was not going away or killing the connection meanwhile.
func answered(err error) bool {
	var me *gomysql.MySQLError
	return errors.As(err, &me) && !slices.Contains([]uint16{1053, 1077, 1079, 1927, 3169, 4031}, me.Number)
}

// applyOne runs stmts[i] and fails when it is a change of one row and that row is gone.
func applyOne(ctx context.Context, q interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, stmts []db.Statement, i int) error {
	r, err := q.ExecContext(ctx, stmts[i].Text, convertArgs(stmts[i].Args)...)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	ck := db.CheckAfter(stmts, i, n)
	if err != nil || ck == nil {
		return nil
	}
	found, into := ck.Numbers()
	// FOR UPDATE reads what is there now, as the UPDATE did; a plain SELECT would still see the transaction's snapshot
	err = q.QueryRowContext(ctx, ck.Text+" FOR UPDATE", convertArgs(ck.Args)...).Scan(into...)
	var me *gomysql.MySQLError
	if errors.As(err, &me) && slices.Contains([]uint16{1064, 1142, 1143, 1235}, me.Number) {
		return nil // no locking reads on this server, or not for this user: we cannot know
	}
	if err != nil {
		return fmt.Errorf("look for the row: %w", err)
	}
	return ck.Judge(found)
}

func convertArgs(in []any) []any {
	out := make([]any, len(in))
	for i, a := range in {
		out[i] = convertArg(a)
	}
	return out
}

// applyDDL runs a batch holding DDL one statement at a time without a transaction (it could not
// roll DDL back anyway), stops at the first error and says what was already applied.
func (s *session) applyDDL(ctx context.Context, stmts []db.Statement) error {
	defer func() {
		s.mu.Lock()
		s.cols = map[string][]string{} // DDL may have changed column lists
		s.mu.Unlock()
	}()
	c, err := s.db().Conn(ctx) // one connection for the batch, so that its settings count for all of it
	if err != nil {
		return fmt.Errorf("get connection: %w", err)
	}
	defer c.Close()
	for i, st := range stmts {
		if _, err := c.ExecContext(ctx, st.Text, convertArgs(st.Args)...); err != nil {
			discard(c) // see Apply
			tables, at := withoutModes(stmts, i)
			if at > 0 && tables[at-1].Undo != "" {
				return s.takeBackTable(ctx, stmts, tables, at, fmt.Errorf("statement %d (%s): %w", i+1, st.Shown(), err))
			}
			return ddlFailure(s.engine(), i+1, at, len(tables), st.Shown(), err)
		}
	}
	return nil
}

// takeBackTable takes back what was done right before tables[at], which the server refused as a whole: the plan of a table makes room
// in one ALTER or two (a KEY_BLOCK_SIZE, a key of the table to itself) before the one with the changes, and once that one is done there
// is no way back, so what comes before the last statement without an Undo stays. tables is stmts withoutModes.
func (s *session) takeBackTable(ctx context.Context, stmts, tables []db.Statement, at int, err error) error {
	from := at
	for from > 0 && tables[from-1].Undo != "" {
		from--
	}
	tables = slices.Clone(tables)
	for j := range tables[:from] {
		tables[j].Undo = ""
	}
	err = s.takeBack(ctx, tables, at, err)
	if done := db.Done(err); len(done) > 0 && len(tables) < len(stmts) { // it counted without the lines of db.KeepZero
		var places []int
		for i := range stmts {
			if _, j := withoutModes(stmts, i); done[j] && stmts[i].Text != db.KeepZero && stmts[i].Text != db.KeepZeroEnd {
				places = append(places, i)
			}
		}
		err = db.PartlyApplied(err, places)
	}
	return err
}

func (s *session) takeBack(ctx context.Context, stmts []db.Statement, i int, err error) error {
	if !answered(err) {
		return db.Unconfirmed(db.TakeBack(stmts, i, err, nil))
	}
	return db.TakeBack(stmts, i, err, func(undo string) error {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.UndoTime)
		defer cancel()
		_, err := s.db().ExecContext(uctx, undo)
		return err
	})
}

// dropsSeveral: such a statement can fail after a part of it is done (MariaDB, MySQL before 8.0).
func dropsSeveral(text string) bool {
	f := strings.Fields(strings.ToUpper(text))
	return len(f) > 1 && f[0] == "DROP" && (f[1] == "DATABASE" || f[1] == "SCHEMA" || strings.Contains(text, ","))
}

// ddlFailure names the failed statement and says that the ones before it are committed for good. A statement the server
// gave no answer to may still be finished there. no is its number in the preview; i of n statements that change something came before.
func ddlFailure(engine string, no, i, n int, shown string, err error) error {
	known := answered(err) && !db.OutcomeUnknown(err)
	if i == 0 {
		if !known {
			return db.Unconfirmed(fmt.Errorf("statement %d (%s): %w", no, shown, err))
		}
		if dropsSeveral(shown) {
			return fmt.Errorf("statement %d (%s): %w", no, shown, err)
		}
		return db.NothingSaved(fmt.Errorf("statement %d (%s): %w (nothing was changed)", no, shown, err))
	}
	err = fmt.Errorf("statement %d (%s): %w (%d of %d statements were already applied and stay applied: %s cannot roll back DDL)",
		no, shown, err, i, n, engine)
	if !known {
		return db.Unconfirmed(err)
	}
	return err
}

func (s *session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun(s.Caps().Lexer(), stmt); res != nil {
		return res, nil
	}
	name, use := db.UseTarget(stmt)
	if s.conn.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), stmt) && !use {
		return nil, errReadOnly
	}
	db.YieldFor(db.CursorServer(s.conn), "mysql", stmt)
	start := time.Now()
	if use {
		if err := s.UseDatabase(ctx, name); err != nil {
			return nil, err
		}
		return &db.Result{Message: "Database changed", Duration: time.Since(start)}, nil
	}
	if db.SwitchesDatabase("mysql", stmt) {
		return s.useUnnamed(ctx, stmt)
	}
	res, err := s.query(s.exactSelect(ctx, stmt), stmt, nil, limit)
	if err != nil {
		return nil, err
	}
	res.Duration = time.Since(start)
	return res, nil
}

// useUnnamed runs a USE that db.UseTarget cannot name, in a comment the server runs (/*!50000 USE db */). Whether it does depends on
// its version, so it is asked where the connection is, and the session goes there.
func (s *session) useUnnamed(ctx context.Context, stmt string) (*db.Result, error) {
	start := time.Now()
	c, err := s.db().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("get connection: %w", err)
	}
	defer c.Close()
	if !s.pinned { // it stays on the other database, and the next statement of anyone would run there
		defer discard(c)
	}
	if _, err := c.ExecContext(ctx, stmt); err != nil {
		return nil, db.StatementError("mysql", stmt, fmt.Errorf("query: %w", err), answered)
	}
	var now sql.NullString
	if err := c.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&now); err != nil {
		return nil, fmt.Errorf("read the current database: %w", err)
	}
	res := &db.Result{Message: affectedMessage(0)}
	if now.String != "" && now.String != s.CurrentDatabase() {
		res.Message = "Database changed"
		if s.pinned {
			s.mu.Lock()
			s.dbname, s.cols, s.versioned = now.String, map[string][]string{}, map[string]bool{}
			s.mu.Unlock()
		} else if err := s.UseDatabase(ctx, now.String); err != nil {
			return nil, err
		}
	}
	res.Duration = time.Since(start)
	return res, nil
}

// query runs one statement on a dedicated connection and reads at most limit rows.
func (s *session) query(ctx context.Context, q string, args []any, limit int) (*db.Result, error) {
	res, err := s.run(ctx, q, args, limit)
	if s.pinned {
		s.mu.Lock()
		if !s.gone() {
			s.tx.Ran("mysql", q, err == nil, ranDDL(err))
		}
		s.mu.Unlock()
		err = s.lost(err, q)
	}
	return res, err
}

// gone: the pool of a pinned session has no connection any more, and opens no second one (onceConnector).
func (s *session) gone() bool { return s.pool.Stats().OpenConnections == 0 }

// lost ends the transaction of a pinned session whose connection broke, and completes err with that. stmt is what it broke on.
func (s *session) lost(err error, stmt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.gone() {
		return err
	}
	open := s.tx.Open && !db.CommitsItself("mysql", stmt) // such a one may have saved the transaction first
	s.tx = db.TxTrack{}
	return db.PinLost(err, open)
}

// ranDDL: a statement that commits by itself does so before it is looked at, so also when it then fails, but not when
// the server could not read it.
func ranDDL(err error) bool {
	var me *gomysql.MySQLError
	return err == nil || answered(err) && errors.As(err, &me) && me.Number != 1064
}

func (s *session) run(ctx context.Context, q string, args []any, limit int) (*db.Result, error) {
	c, err := s.db().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("get connection: %w", err)
	}
	defer c.Close()
	if !s.pinned && db.ChangesSession("mysql", q) { // the driver does not reset a connection it gives back
		defer discard(c)
	}
	if s.pinned && db.ChangesSession("mysql", q) {
		defer func() {
			var mode, charset string
			if c.QueryRowContext(context.WithoutCancel(ctx), stringRules).Scan(&mode, &charset) == nil {
				s.strings.Store(db.MySQLStrings(mode, charset))
			}
		}()
	}
	qctx, cancel := context.WithCancelCause(ctx)
	defer cancel(errEnough)
	rows, err := c.QueryContext(qctx, q, args...)
	if errors.Is(err, driver.ErrBadConn) { // found broken before anything was sent: also a COMMIT did not happen
		return nil, fmt.Errorf("query: %w", err)
	}
	if err != nil {
		return nil, db.StatementError("mysql", q, fmt.Errorf("query: %w", err), answered)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	if len(types) == 0 { // no row set: ask the same connection how many rows changed
		rows.Close()
		switch sqlbase.FirstWord(q) {
		case "SAVEPOINT", "RELEASE", "ROLLBACK": // they never change rows, and an import sends two for each batch
			return &db.Result{Message: affectedMessage(0)}, nil
		}
		var n int64
		if err := c.QueryRowContext(ctx, "SELECT ROW_COUNT()").Scan(&n); err != nil {
			return nil, fmt.Errorf("row count: %w", err)
		}
		if n < 0 {
			n = 0
		}
		return &db.Result{Affected: n, Message: affectedMessage(n)}, nil
	}
	res, err := sqlbase.ReadRows(rows, types, limit, normalize)
	if err == nil && !db.IsReadOnly(s.Caps().Lexer(), q) {
		if err := sqlbase.ReadMore(rows, res, limit, normalize); err != nil {
			return nil, fmt.Errorf("query: %w", err)
		}
		return res, nil
	}
	if err == nil && res.Truncated && !s.pinned { // shortcut: a pinned connection is drained (rows.Close), not cancelled, or its transaction would die
		cancel(errEnough) // closing the connection beats draining the rest of a huge result set
	}
	return res, err
}

// discard closes the server connection of c instead of giving it back to the pool.
func discard(c *sql.Conn) {
	c.Raw(func(any) error { return driver.ErrBadConn })
}

func affectedMessage(n int64) string {
	if n == 1 {
		return "1 row affected"
	}
	return fmt.Sprintf("%d rows affected", n)
}

// normalize converts driver values to the shapes documented on db.Result.
// The text protocol hands almost everything over as []byte, so the column type decides.
func normalize(v any, typ string) any {
	switch x := v.(type) {
	case []byte:
		return fromBytes(x, typ)
	case int64:
		if typ == "UNSIGNED BIGINT" { // a prepared statement answers the small ones so
			return uint64(x)
		}
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int:
		return int64(x)
	case uint8:
		return uint64(x)
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint:
		return uint64(x)
	case float32:
		return sqlbase.Short(x)
	}
	return v
}

func fromBytes(b []byte, typ string) any {
	switch typ {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "YEAR":
		if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
			return n
		}
	case "UNSIGNED TINYINT", "UNSIGNED SMALLINT", "UNSIGNED MEDIUMINT", "UNSIGNED INT", "UNSIGNED BIGINT":
		if n, err := strconv.ParseUint(string(b), 10, 64); err == nil {
			return n
		}
	case "FLOAT", "DOUBLE":
		if f, err := strconv.ParseFloat(string(b), 64); err == nil {
			return f
		}
	case "BIT":
		if len(b) <= 8 {
			var buf [8]byte
			copy(buf[8-len(b):], b)
			return binary.BigEndian.Uint64(buf[:])
		}
	case "DATE", "DATETIME", "TIMESTAMP":
		layout := "2006-01-02 15:04:05"
		if typ == "DATE" {
			layout = "2006-01-02"
		}
		if t, err := time.Parse(layout, string(b)); err == nil { // 2024-05-00, 0000-00-00 and 2024-02-31 stay text
			if typ == "DATE" {
				return db.Day(t)
			}
			return t
		}
	case "BLOB", "TINYBLOB", "MEDIUMBLOB", "LONGBLOB", "BINARY", "VARBINARY", "GEOMETRY", "VECTOR":
		return b
	}
	return string(b)
}

func (s *session) schemaOf(ref db.ObjRef) string {
	if ref.Schema != "" {
		return ref.Schema
	}
	return s.CurrentDatabase()
}

// searchable: the "Any column" filter casts every listed column to text for every row; binary and
// spatial columns are huge and meaningless as text, so they are left out of that search.
func searchable(typ string) bool {
	t := strings.ToLower(typ)
	for _, p := range []string{"blob", "tinyblob", "mediumblob", "longblob", "binary", "varbinary", "geometry", "point", "linestring", "polygon"} {
		if strings.HasPrefix(t, p) {
			return false
		}
	}
	return true
}

func (s *session) colNames(ctx context.Context, ref db.ObjRef) ([]string, error) {
	key := ref.Schema + "." + ref.Name
	s.mu.RLock()
	names, ok := s.cols[key]
	s.mu.RUnlock()
	if ok {
		return names, nil
	}
	cols, err := s.loadColumns(ctx, ref)
	if err != nil {
		return nil, err
	}
	var types []string
	for _, c := range cols {
		if searchable(c.Type) {
			names = append(names, c.Name)
		}
		if c.JSONText {
			c.Type = "longtext"
		}
		types = append(types, c.Name, c.Type)
	}
	s.mu.Lock()
	s.cols[key], s.cols["types\x00"+key] = names, types
	s.mu.Unlock()
	return names, nil
}

// filterDialect is the dialect that knows the column types of ref, once colNames has read them for the filters.
func (s *session) filterDialect(ref db.ObjRef) db.Dialect {
	s.mu.RLock()
	types := s.cols["types\x00"+ref.Schema+"."+ref.Name]
	s.mu.RUnlock()
	cols := make([]db.Column, len(types)/2)
	for i := range cols {
		cols[i] = db.Column{Name: types[2*i], Type: types[2*i+1]}
	}
	return db.MySQL.WithColumns(cols)
}

// pkey returns the primary key columns in key order, or those of a unique index without NULLs (cached with the filter
// columns, so DDL clears it).
func (s *session) pkey(ctx context.Context, ref db.ObjRef) []string {
	key := "pk\x00" + ref.Schema + "." + ref.Name
	s.mu.RLock()
	pk, ok := s.cols[key]
	s.mu.RUnlock()
	if ok {
		return pk
	}
	pk = []string{}
	rows, err := s.db().QueryContext(ctx, `SELECT s.COLUMN_NAME FROM information_schema.STATISTICS s JOIN (
			SELECT INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
			GROUP BY INDEX_NAME HAVING SUM(NON_UNIQUE <> 0 OR NULLABLE = 'YES' OR COLUMN_NAME IS NULL) = 0
			ORDER BY INDEX_NAME = 'PRIMARY' DESC, COUNT(*), INDEX_NAME LIMIT 1) k ON k.INDEX_NAME = s.INDEX_NAME
		WHERE s.TABLE_SCHEMA = ? AND s.TABLE_NAME = ? ORDER BY s.SEQ_IN_INDEX`, s.schemaOf(ref), ref.Name, s.schemaOf(ref), ref.Name)
	if err != nil {
		return nil // no key known: see order
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if rows.Scan(&n) != nil {
			return nil
		}
		pk = append(pk, n)
	}
	if rows.Err() != nil {
		return nil
	}
	s.mu.Lock()
	s.cols[key] = pk
	s.mu.Unlock()
	return pk
}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	var cols []string
	if len(q.Filters.Active()) > 0 {
		var err error
		if cols, err = s.colNames(ctx, q.ObjRef); err != nil {
			return nil, err
		}
	}
	if q.Key == nil {
		q.Key = s.pkey(ctx, q.ObjRef)
	}
	order := q.KeyOrder(db.MySQL, s.conn.Driver != config.SingleStore)
	edit, fixed := s.order(ctx, &q)
	text, args, err := db.BuildSelect(s.filterDialect(q.ObjRef), q, cols)
	if err != nil {
		return nil, err
	}
	if edit != nil {
		text = edit(text)
	}
	start := time.Now()
	res, err := s.query(s.exact(ctx, q.ObjRef), text, args, 0)
	if err != nil {
		return nil, err
	}
	res.Unordered = !fixed && db.Loose(q, res)
	res.Ordered(db.MySQL, q, order)
	res.Duration = time.Since(start)
	return res, nil
}

func (s *session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	if estimate && len(q.Filters.Active()) == 0 {
		var n sql.NullInt64
		err := s.db().QueryRowContext(ctx, "SELECT TABLE_ROWS FROM information_schema.tables WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?",
			s.schemaOf(q.ObjRef), q.Name).Scan(&n)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return db.Count{}, fmt.Errorf("count estimate: %w", err)
		}
		// 0 or NULL (views, stale stats of a fresh table): fall through to the exact count.
		if err == nil && n.Valid && n.Int64 > 0 {
			return db.Count{N: n.Int64}, nil
		}
	}
	var cols []string
	if len(q.Filters.Active()) > 0 {
		var err error
		if cols, err = s.colNames(ctx, q.ObjRef); err != nil {
			return db.Count{}, err
		}
	}
	text, args, err := db.BuildCount(s.filterDialect(q.ObjRef), q, cols)
	if err != nil {
		return db.Count{}, err
	}
	var n int64
	if err := s.db().QueryRowContext(ctx, text, args...).Scan(&n); err != nil {
		return db.Count{}, fmt.Errorf("count: %w", err)
	}
	return db.Count{N: n, Exact: true}, nil
}

func (s *session) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	c, err := s.db().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("process list: %w", err)
	}
	defer c.Close()
	return processes(ctx, c)
}

// processes is the list as c shows it, without c itself. A connection that waits for its client has Ends.
func processes(ctx context.Context, c *sql.Conn) ([]db.ProcessInfo, error) {
	var own int64
	if err := c.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&own); err != nil {
		return nil, fmt.Errorf("process list: %w", err)
	}
	rows, err := c.QueryContext(ctx, "SHOW FULL PROCESSLIST")
	if err != nil {
		return nil, fmt.Errorf("process list: %w", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("process list: %w", err)
	}
	var out []db.ProcessInfo
	for rows.Next() {
		var id, secs int64
		var user, host, dbn, cmd, state, info sql.NullString
		dest := []any{&id, &user, &host, &dbn, &cmd, &secs, &state, &info}
		for len(dest) < len(cols) { // MariaDB appends a Progress column
			dest = append(dest, new(sql.RawBytes))
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("process list: %w", err)
		}
		if id == own {
			continue
		}
		p := db.ProcessInfo{ID: strconv.FormatInt(id, 10), User: user.String, DB: dbn.String, State: state.String,
			Elapsed: time.Duration(secs) * time.Second, Query: info.String, Idle: info.String == ""}
		if p.State == "" {
			p.State = cmd.String
		}
		// MariaDB says Killed instead of Sleep after a KILL QUERY that found nothing to stop, until the next statement
		if cmd.String == "Sleep" || cmd.String == "Killed" && p.Query == "" {
			p.Ends, p.Note = true, "runs nothing: Kill ends the connection, and a transaction it has open is rolled back"
		} else if p.Query != "" {
			p.Note = "Kill stops the statement, the connection stays"
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Kill stops the statement a connection runs. KILL QUERY succeeds for one that is asleep too, and does nothing.
func (s *session) Kill(ctx context.Context, id string) error {
	return s.kill(ctx, id, func(c *sql.Conn, p db.ProcessInfo) error {
		if p.Ends {
			return errors.New("its statement has ended, and the connection stays with what it has locked: read the list again and kill it there to end the connection")
		}
		_, err := c.ExecContext(ctx, "KILL QUERY "+p.ID)
		return err
	})
}

var _ db.SessionEnder = (*session)(nil)

// EndSession ends a connection that is asleep, which rolls its transaction back and frees its locks.
func (s *session) EndSession(ctx context.Context, id string) error {
	return s.kill(ctx, id, func(c *sql.Conn, p db.ProcessInfo) error {
		if !p.Ends {
			return fmt.Errorf("the connection is not asleep any more (%s), so it was not ended: read the list again", p.State)
		}
		if _, err := c.ExecContext(ctx, "KILL CONNECTION "+p.ID); err != nil {
			return err
		}
		for wait := time.Now().Add(3 * time.Second); time.Now().Before(wait); time.Sleep(50 * time.Millisecond) { // it rolls back first
			if _, ok, err := find(ctx, c, p.ID); err != nil || !ok {
				return err
			}
		}
		return errors.New("the server was told to end the connection, but it is still there: it may be rolling its transaction back")
	})
}

// kill calls f with the process as it is now, and the connection that has looked.
func (s *session) kill(ctx context.Context, id string, f func(*sql.Conn, db.ProcessInfo) error) error {
	if s.conn.ReadOnly {
		return errReadOnly
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return fmt.Errorf("bad process id %q", id)
	}
	c, err := s.db().Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	p, ok, err := find(ctx, c, strconv.FormatUint(n, 10))
	if err == nil && !ok {
		err = errors.New("no such process")
	}
	if err == nil {
		err = f(c, p)
	}
	if err != nil {
		return fmt.Errorf("kill %d: %w", n, err)
	}
	return nil
}

func find(ctx context.Context, c *sql.Conn, id string) (db.ProcessInfo, bool, error) {
	ps, err := processes(ctx, c)
	for _, p := range ps {
		if p.ID == id {
			return p, true, err
		}
	}
	return db.ProcessInfo{}, false, err
}

var _ db.ProcessLister = (*session)(nil)
