package guard

// combos.go holds one wrapper type per combination of the four optional interfaces (Pinner, SchemaSetter,
// UserAdmin, SQLBackup); it is written by the Python snippet kept in the repository history next to this file.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// Options say what a wrapped session does.
type Options struct {
	Audit *Log   // nil = no audit log
	UI    string // tui | web | mcp | schedule, recorded with every entry
}

// Wrap returns sess with the connection's mask rules, the audit log and read_only applied; sess itself when none
// is needed. The connection's rules were validated when it was loaded; an invalid list here refuses the
// connection rather than show unmasked data.
func Wrap(sess db.Session, conn config.Connection, o Options) (db.Session, error) {
	rules, err := ParseRules(conn.Mask)
	if err != nil {
		return nil, fmt.Errorf("connection %q: %w", conn.Name, err)
	}
	if sess == nil || len(rules) == 0 && o.Audit == nil && !conn.ReadOnly {
		return sess, nil
	}
	if _, ok := sess.(wrapped); ok {
		return sess, nil // already wrapped (a fake Connect in tests may hand the same session twice)
	}
	s := &session{Session: sess, conn: conn, rules: rules, o: o}
	for _, b := range conn.Bootstrap { // the driver ran them while it opened sess
		if err := s.audit("exec", b, time.Now(), 0, nil); err != nil {
			return nil, fmt.Errorf("audit log %s cannot be written: %w", o.Audit.Path, err)
		}
	}
	return pick(s), nil
}

// Again is sess, which was opened before conn got the read_only and mask it has now, with them applied. The driver was not told
// that the connection is read-only, so writes are refused here for every one.
func Again(sess db.Session, conn config.Connection) (db.Session, error) {
	rules, err := ParseRules(conn.Mask)
	if err != nil {
		return nil, fmt.Errorf("connection %q: %w", conn.Name, err)
	}
	s := &session{Session: sess}
	if g, ok := sess.(interface{ self() *session }); ok {
		c := *g.self()
		s = &c
	}
	s.conn, s.rules, s.late = conn, rules, conn.ReadOnly
	switch sess.(type) {
	case pinnedTx:
		return pinnedTx{s}, nil
	case *session:
		return s, nil
	}
	return pick(s), nil
}

// driverReadOnly are the drivers that refuse writes on a read_only connection themselves (most also on the server).
// Every other driver, a new one included, is guarded here, so no front end can forget the check.
var driverReadOnly = map[string]bool{
	config.Postgres: true, config.Cockroach: true, config.Redshift: true, config.Greenplum: true, config.Vertica: true,
	config.MySQL: true, config.MariaDB: true, config.SingleStore: true,
	config.SQLite: true, config.DuckDB: true, config.MSSQL: true, config.Oracle: true, config.Snowflake: true, config.BigQuery: true,
}

func refusesWrites(c config.Connection) bool { return c.ReadOnly && !driverReadOnly[c.Driver] }

// refuse returns the read_only error when one of stmts would change data; the attempt goes to the audit log.
func (s *session) refuse(ctx context.Context, action, shown string, stmts ...db.Statement) error {
	if !s.conn.ReadOnly {
		return nil
	}
	dialect := s.Session.Caps().Lexer()
	var err error
	if (s.late || refusesWrites(s.conn)) && db.WritesRefused(dialect, stmts) {
		err = errors.New(db.ReadOnlyRefusal)
	}
	for _, st := range stmts { // the server's own read-only mode does not stop these
		if err != nil || st.ReadOnly {
			continue
		}
		if fn := db.EscapesReadOnly(dialect, st.Text); fn != "" {
			err = escapes(fn)
		} else if db.IsReadOnly(dialect, st.Text) { // the driver refuses the others
			err = s.reaches(ctx, st.Text)
		}
	}
	if err == nil {
		return nil
	}
	s.audit(action, shown, time.Now(), 0, err)
	return err
}

func escapes(fn string) error {
	return fmt.Errorf("this connection is read-only and %s can change data all the same: it is refused", fn)
}

// reaches looks for the same functions inside the views and functions that text uses.
func (s *session) reaches(ctx context.Context, text string) error {
	fn, err := db.EscapesReadOnlyReached(ctx, s, text)
	if err != nil {
		return fmt.Errorf("this connection is read-only and the statement may change data all the same: %w", err)
	}
	if fn != "" {
		return escapes(fn)
	}
	return nil
}

type wrapped interface{ guarded() }

type session struct {
	db.Session
	conn  config.Connection
	rules []Rule
	o     Options
	late  bool // read_only came after the driver opened the connection (Again)
}

func (s *session) self() *session { return s }

func (s *session) guarded() {}

// Unwrap returns the driver's own session.
func Unwrap(sess db.Session) db.Session {
	for {
		u, ok := sess.(interface{ inner() db.Session })
		if !ok {
			return sess
		}
		sess = u.inner()
	}
}

func (s *session) inner() db.Session { return s.Session }

// Definitions forwards db.DefinitionReader. Every session claims it, because "not covered" is a valid answer.
func (s *session) Definitions(ctx context.Context, names db.Names) ([]*db.Definition, bool, error) {
	if r, ok := s.Session.(db.DefinitionReader); ok {
		return r.Definitions(ctx, names)
	}
	return nil, false, nil
}

// SystemSchemas forwards db.SystemSchemaLister. Every session claims it, because nil is a valid answer.
func (s *session) SystemSchemas(ctx context.Context) ([]string, error) {
	return db.SystemSchemas(ctx, s.Session)
}

// PlanAdminMany forwards db.ManyPlanner. Every session claims it, because one plan after the other is a valid answer.
func (s *session) PlanAdminMany(op db.AdminOp, refs []db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	return db.PlanAdminMany(s.Session, op, refs, opts)
}

// TableSource forwards db.TableSourcer. Every session claims it, because nil is a valid answer.
func (s *session) TableSource(ctx context.Context, ref db.ObjRef) ([]string, error) {
	if r, ok := s.Session.(db.TableSourcer); ok {
		return r.TableSource(ctx, ref)
	}
	return nil, nil
}

// TableSpec forwards db.TableSpecer. Every session claims it, because nil is a valid answer.
func (s *session) TableSpec(ctx context.Context, ref db.ObjRef) (*db.TableSpec, error) {
	if r, ok := s.Session.(db.TableSpecer); ok {
		return r.TableSpec(ctx, ref)
	}
	return nil, nil
}

// TableSettings forwards db.TableSettler. Every session claims it, because nil is a valid answer.
func (s *session) TableSettings(ctx context.Context, ref db.ObjRef) (*db.TableSettings, error) {
	if r, ok := s.Session.(db.TableSettler); ok {
		return r.TableSettings(ctx, ref)
	}
	return nil, nil
}

// ColumnDetails forwards db.ColumnDetailer. Every session claims it, because nil is a valid answer.
func (s *session) ColumnDetails(ctx context.Context, ref db.ObjRef) (map[string]db.ColumnProps, error) {
	if r, ok := s.Session.(db.ColumnDetailer); ok {
		return r.ColumnDetails(ctx, ref)
	}
	return nil, nil
}

// TablePartition forwards db.TablePartitioner. Every session claims it, because an ordinary table is a valid answer.
func (s *session) TablePartition(ctx context.Context, ref db.ObjRef) (db.Partition, error) {
	if r, ok := s.Session.(db.TablePartitioner); ok {
		return r.TablePartition(ctx, ref)
	}
	return db.Partition{}, nil
}

// Checks forwards db.CheckReader. Every session claims it, because nil is a valid answer.
func (s *session) Checks(ctx context.Context, ref db.ObjRef) ([]db.Check, error) {
	if r, ok := s.Session.(db.CheckReader); ok {
		return r.Checks(ctx, ref)
	}
	return nil, nil
}

// SchemaRest forwards db.SchemaRester. Every session claims it, because nil is a valid answer.
func (s *session) SchemaRest(ctx context.Context, schema string) (*db.SchemaRest, error) {
	if r, ok := s.Session.(db.SchemaRester); ok {
		return r.SchemaRest(ctx, schema)
	}
	return nil, nil
}

// Qualified forwards db.Qualifier: f only reads the structure of tables, which this wrapper passes on as it is.
func (s *session) Qualified(ctx context.Context, f func(db.Session) error) error {
	if r, ok := s.Session.(db.Qualifier); ok {
		return r.Qualified(ctx, f)
	}
	return f(s)
}

func (s *session) audit(action, stmt string, start time.Time, rows int64, err error) error {
	if s.o.Audit == nil {
		return nil
	}
	e := Entry{Time: start, UI: s.o.UI, Connection: s.conn.Name, Driver: s.conn.Driver, Database: s.Session.CurrentDatabase(),
		Action: action, Statement: stmt, OK: err == nil, Millis: time.Since(start).Milliseconds(), Rows: rows}
	if err != nil {
		e.Error, e.Unknown = err.Error(), db.OutcomeUnknown(err)
	}
	return s.o.Audit.Write(e)
}

// Because adds to the error of a statement that was stopped why it was, when ctx knows more than "context canceled".
func Because(ctx context.Context, err error) error {
	why := context.Cause(ctx)
	if err == nil || why == nil || why == ctx.Err() || errors.Is(err, why) {
		return err
	}
	return fmt.Errorf("%w: %w", why, err)
}

// before writes the intent of a write before it runs: a statement that changes data must not run when the audit
// log cannot record it. Reads are logged after they ran only.
func (s *session) before(action, stmt string) error {
	if s.o.Audit == nil {
		return nil
	}
	if _, err := s.o.Audit.probe(); err != nil {
		return fmt.Errorf("audit log %s cannot be written, so the statement was not run: %w", s.o.Audit.Path, err)
	}
	return nil
}

func (s *session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	return s.exec(ctx, stmt, func() (*db.Result, error) { return s.Session.Exec(ctx, stmt, limit) })
}

// ExecCursor forwards db.CursorExecer. Every session claims it, because "no cursor" is a valid answer: it needs no
// place in combos.go.
func (s *session) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	var cur db.Cursor
	res, err := s.exec(ctx, stmt, func() (res *db.Result, err error) {
		res, cur, err = db.ExecCursor(ctx, s.Session, stmt, limit)
		return res, err
	})
	if cur == nil {
		return res, nil, err
	}
	if err != nil { // read, but the audit log could not record it
		cur.Close()
		return nil, nil, err
	}
	return res, &cursor{Cursor: cur, s: s, stmt: stmt}, nil
}

// cursor masks and logs the later pages of a result like its first one.
type cursor struct {
	db.Cursor
	s    *session
	stmt string
}

func (c *cursor) Next(ctx context.Context, limit int) (*db.Result, error) {
	start := time.Now()
	res, err := c.Cursor.Next(ctx, limit)
	if err != nil {
		return nil, c.s.maskError(err, c.stmt) // nothing was shown; the statement runs again and is logged then
	}
	if aerr := c.s.audit("fetch", c.stmt, start, int64(len(res.Rows)), nil); aerr != nil {
		c.Close()
		return nil, fmt.Errorf("audit log %s cannot be written: %w", c.s.o.Audit.Path, aerr)
	}
	c.s.mask(ctx, c.stmt, res)
	return res, nil
}

// certain says whether a rule for a table can be judged by the table's name. An Elasticsearch name can stand for other
// indices (a pattern, a list, an alias, a data stream); then only the column's name counts.
func (s *session) certain(ctx context.Context, table string) bool {
	if s.Session.Caps().Dialect != "elasticsearch" {
		return true
	}
	r, ok := s.Session.(db.TableResolver)
	return ok && r.OneTable(ctx, table)
}

func (s *session) mask(ctx context.Context, stmt string, res *db.Result) {
	if len(s.rules) > 0 {
		dialect := s.Session.Caps().Dialect
		lexer := s.Session.Caps().Lexer()
		s.maskPrinted(stmt, res)
		schema, table, known := db.EditableSelect(stmt, lexer)
		known = known && s.certain(ctx, table)
		maskResult(s.rules, res, schema, table, known, dialect == "elasticsearch")
		if dialect == "influxql" {
			maskRenamed(s.rules, res, schema, table, known)
		}
		if dialect == "mongo" {
			maskMongo(s.rules, res, stmt)
		} else if dialect == "redis" {
			maskRedis(s.rules, res, stmt)
		} else if !known {
			maskSources(s.rules, res, lexer, stmt)
		}
		if res != nil {
			for _, m := range res.More { // of any table
				maskResult(s.rules, m, "", "", false, false)
				maskSources(s.rules, m, lexer, stmt)
			}
		}
	}
}

func (s *session) exec(ctx context.Context, stmt string, run func() (*db.Result, error)) (*db.Result, error) {
	if err := db.TooDeep(s.Session.Caps().Lexer(), stmt, len(s.rules) > 0); err != nil {
		s.audit("exec", stmt, time.Now(), 0, err)
		return nil, err
	}
	if err := s.refuse(ctx, "exec", stmt, db.Statement{Text: stmt}); err != nil {
		return nil, err
	}
	write := !db.IsReadOnly(s.Session.Caps().Lexer(), stmt)
	if write {
		if err := s.before("exec", stmt); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	res, err := run()
	err = Because(ctx, s.maskError(err, stmt))
	var n int64
	if res != nil {
		n = res.Affected
		if res.HasRows {
			n = int64(len(res.Rows))
		}
		for _, m := range res.More {
			n += int64(len(m.Rows))
		}
	}
	if aerr := s.audit("exec", stmt, start, n, err); aerr != nil && err == nil && !write {
		return nil, fmt.Errorf("audit log %s cannot be written: %w", s.o.Audit.Path, aerr)
	}
	if err != nil {
		return nil, err
	}
	s.mask(ctx, stmt, res)
	return res, nil
}

// refuseRows is refuse for a table or view that is browsed, and for the conditions a user typed as SQL in the filter bar.
func (s *session) refuseRows(ctx context.Context, q db.RowQuery) error {
	if !s.conn.ReadOnly {
		return nil
	}
	check := func(action, text string) error { // not refuse: a condition is no statement that could be classified
		err := s.reaches(ctx, text)
		if err != nil {
			s.audit(action, text, time.Now(), 0, err)
		}
		return err
	}
	if s.Session.Caps().Dialect == "postgres" && q.Name != "" {
		if err := check("browse", `SELECT * FROM "`+strings.ReplaceAll(q.Name, `"`, `""`)+`"`); err != nil {
			return err
		}
	}
	for _, f := range q.Filters.Active() {
		if f.Column == db.RawColumn {
			if err := check("filter", f.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	if err := s.refuseRows(ctx, q); err != nil {
		return db.Count{}, err
	}
	n, err := s.Session.Count(ctx, q, estimate)
	return n, s.maskError(err, s.asked(q))
}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	if err := s.refuseRows(ctx, q); err != nil {
		return nil, err
	}
	res, err := s.Session.Rows(ctx, q)
	if err != nil {
		return nil, s.maskError(err, s.asked(q))
	}
	s.maskRows(ctx, q, res)
	return res, nil
}

func (s *session) maskRows(ctx context.Context, q db.RowQuery, res *db.Result) {
	if len(s.rules) > 0 {
		maskResult(s.rules, res, q.Schema, q.Name, s.certain(ctx, q.Name), s.Session.Caps().Dialect == "elasticsearch")
		if s.Session.Caps().Dialect == "influxql" {
			maskRenamed(s.rules, res, q.Schema, q.Name, true)
		}
		if s.Session.Caps().Dialect == "redis" {
			maskRedisRows(s.rules, res, q.Name)
		}
	}
}

// asked is what the filters of q compare, as a statement.
func (s *session) asked(q db.RowQuery) string {
	parts, mark := []string{"SELECT 1 WHERE 1 = 1"}, `"`
	if s.Session.Caps().Dialect == "mysql" {
		mark = "`"
	}
	for _, f := range q.Filters.Active() {
		if f.Column == db.RawColumn {
			parts = append(parts, "("+f.Value+")")
		} else if f.Column != db.AnyColumn {
			parts = append(parts, mark+strings.ReplaceAll(f.Column, mark, mark+mark)+mark+" = 1")
		}
	}
	return strings.Join(parts, " AND ")
}

// StreamRows forwards db.RowStreamer. Every session claims it, because db.ErrNoStream is a valid answer.
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	if err := s.refuseRows(ctx, q); err != nil {
		return err
	}
	var own error // of each, which is not the server's
	err := db.StreamRows(ctx, s.Session, q, func(res *db.Result) error {
		s.maskRows(ctx, q, res)
		own = each(res)
		return own
	})
	if own != nil {
		return err
	}
	return s.maskError(err, s.asked(q))
}

// Plan refuses an edit that depends on a masked value: a row identified by one (the WHERE would compare with the
// placeholder and match nothing) and a cell set to the placeholder itself (it would overwrite the real value).
func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	for _, c := range changes {
		for _, kv := range c.Key {
			if db.HoldsMasked(kv.Val) {
				return nil, fmt.Errorf("column %s of %s is masked on this connection and the row has no other key: it cannot be edited here", kv.Col, c.Name)
			}
		}
		if len(s.rules) > 0 && s.Session.Caps().Dialect == "redis" {
			if err := refuseRedisRename(s.rules, c); err != nil {
				return nil, err
			}
		}
		for _, kv := range c.Set {
			if kv.Val == Masked {
				return nil, fmt.Errorf("column %s of %s is masked: type the new value, the placeholder cannot be saved", kv.Col, c.Name)
			}
			if db.HoldsMasked(kv.Val) {
				return nil, fmt.Errorf("column %s of %s has a masked value inside: replace every placeholder, it cannot be saved", kv.Col, c.Name)
			}
		}
	}
	return s.Session.Plan(changes)
}

// Script refuses the commands that make a Redis key again when they hold a masked value: there is no column to mask.
func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	text, err := s.Session.Script(ctx, kind, ref)
	if err == nil && kind == db.ScriptCreate && len(s.rules) > 0 && s.Session.Caps().Dialect == "redis" && redisScriptShows(s.rules, ref.Name, text) {
		return "", fmt.Errorf("the commands that make %s again hold values that are masked on this connection: they are not shown", ref.Name)
	}
	return text, err
}

func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	if len(stmts) == 0 {
		return s.Session.Apply(ctx, stmts)
	}
	shown := make([]string, len(stmts))
	for i, st := range stmts {
		shown[i] = st.Shown() // the display form: values inlined, passwords hidden by the planner
	}
	text := strings.Join(shown, ";\n")
	if err := s.refuse(ctx, "apply", text, stmts...); err != nil {
		return err
	}
	if err := s.before("apply", text); err != nil {
		return err
	}
	stmts = slices.Clone(stmts)
	for i, st := range stmts {
		if c := st.Convert; c != nil && hides(s.rules, c.Ref.Schema, c.Ref.Name, c.Column, true) {
			hidden := *c
			hidden.Hide = true
			stmts[i].Convert = &hidden
		}
	}
	start := time.Now()
	texts := make([]string, len(stmts))
	for i, st := range stmts {
		texts[i] = st.Text
	}
	err := s.maskError(s.Session.Apply(ctx, stmts), texts...)
	s.audit("apply", text, start, 0, err)
	return err
}

// ValueTypes forwards db.ValueTyper.
func (s *session) ValueTypes(ctx context.Context, ref db.ObjRef) (map[string]db.ValueType, error) {
	if t, ok := s.Session.(db.ValueTyper); ok {
		return t.ValueTypes(ctx, ref)
	}
	return nil, nil
}

// Atomic forwards db.AtomicSession. Every session claims it, because db.Atomic has an answer for any.
func (s *session) Atomic(stmts []db.Statement) bool { return db.Atomic(s.Session, stmts) }

// Processes and Kill forward to the driver; Caps().ProcessList says whether it has them.
func (s *session) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	pl, ok := s.Session.(db.ProcessLister)
	if !ok {
		return nil, errors.New("this engine has no process list")
	}
	res, err := pl.Processes(ctx)
	if len(s.rules) > 0 { // a running statement can carry the values the mask hides
		for i := range res {
			if res[i].Query != "" {
				res[i].Query = Masked + " (statement text is hidden on a connection with masked columns)"
			}
		}
	}
	return res, err
}

func (s *session) Kill(ctx context.Context, id string) error { return s.kill(ctx, id, false) }

// EndSession forwards db.SessionEnder; only a driver that has it sets ProcessInfo.Ends.
func (s *session) EndSession(ctx context.Context, id string) error { return s.kill(ctx, id, true) }

func (s *session) kill(ctx context.Context, id string, ends bool) error {
	pl, ok := s.Session.(db.ProcessLister)
	if !ok {
		return errors.New("this engine cannot stop a running statement")
	}
	if err := s.refuse(ctx, "kill", "kill process "+id, db.Statement{Text: "KILL " + id}); err != nil {
		return err
	}
	if err := s.before("kill", id); err != nil {
		return err
	}
	start := time.Now()
	err := db.EndProcess(ctx, pl, id, ends)
	s.audit("kill", "kill process "+id, start, 0, err)
	return err
}

// ObjectTotal and FindObjects forward to the driver; Caps().ObjectLimit says whether it has them.
func (s *session) ObjectTotal(ctx context.Context) (int64, error) {
	f, ok := db.Finder(s.Session)
	if !ok {
		return 0, errors.New("this engine lists all its objects")
	}
	return f.ObjectTotal(ctx)
}

func (s *session) FindObjects(ctx context.Context, text string, limit int) (db.FoundObjects, error) {
	f, ok := db.Finder(s.Session)
	if !ok {
		return db.FoundObjects{}, errors.New("this engine lists all its objects")
	}
	return f.FindObjects(ctx, text, limit)
}

// The mixins forward one optional interface each; pick combines them.
type mixPinner struct{ s *session }

func (m mixPinner) Pin(ctx context.Context) (db.Session, error) {
	p, err := m.s.Session.(db.Pinner).Pin(ctx)
	if err != nil {
		return nil, err
	}
	w := &session{Session: p, conn: m.s.conn, rules: m.s.rules, o: m.s.o, late: m.s.late}
	if _, ok := p.(db.TxReporter); ok {
		return pinnedTx{w}, nil
	}
	return w, nil
}

// pinnedTx is a wrapped pinned session whose driver can say whether a transaction is open.
type pinnedTx struct{ *session }

func (p pinnedTx) InTx() bool { return p.Session.(db.TxReporter).InTx() }

type mixSchemaSetter struct{ s *session }

func (m mixSchemaSetter) SetSchema(ctx context.Context, name string) error {
	return m.s.Session.(db.SchemaSetter).SetSchema(ctx, name)
}

type mixUserAdmin struct{ s *session }

func (m mixUserAdmin) Users(ctx context.Context) ([]db.User, error) {
	return m.s.Session.(db.UserAdmin).Users(ctx)
}
func (m mixUserAdmin) PlanUser(c db.UserChange) ([]db.Statement, error) {
	return m.s.Session.(db.UserAdmin).PlanUser(c)
}

type mixSQLBackup struct{ s *session }

func (m mixSQLBackup) BackupLocationHint() string {
	return m.s.Session.(db.SQLBackup).BackupLocationHint()
}
func (m mixSQLBackup) PlanBackup(database, location string) ([]db.Statement, error) {
	return m.s.Session.(db.SQLBackup).PlanBackup(database, location)
}
func (m mixSQLBackup) PlanRestore(database, location, into string) ([]db.Statement, error) {
	return m.s.Session.(db.SQLBackup).PlanRestore(database, location, into)
}
