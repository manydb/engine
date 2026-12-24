package sqlbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"manydb/internal/db"
)

// Queryer is what *sql.DB, *sql.Conn and *sql.Tx share.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SQLOptions tunes the database/sql backend for an engine.
type SQLOptions struct {
	// Normalize converts a scanned value (typ is the driver's type name). Nil = Widen.
	Normalize func(v any, typ string) any
	// HoldTx: the driver commits every statement unless database/sql holds the transaction (Oracle), so a BEGIN, COMMIT
	// or ROLLBACK that stands alone (db.LoneTxVerb) goes through it on a pinned connection. Everything else is sent.
	HoldTx bool
	// OpenTx reads from the driver's connection whether the statements that ran on it left a transaction open (SQL Server:
	// nothing in the text of a batch tells). It must not send anything: a query of ours would change what the user's next
	// statement finds in @@ROWCOUNT and @@ERROR. A pinned session then answers db.TxReporter. Nil = the UIs guess.
	OpenTx func(driverConn any) bool
	// Locks reports a query that takes row locks which outlive it (Oracle SELECT ... FOR UPDATE has no autocommit): off
	// a pinned connection they are given back at once, as every other engine does.
	Locks func(stmt string) bool
	// TypeName is the SQL name of a driver's column type, for the result header. Nil = as is.
	TypeName func(typ string) string
	// ReturnsRows says whether a statement answers a row set; the others run through Exec so the affected row
	// count is known. Nil = the first keyword decides (SELECT, WITH, SHOW, EXPLAIN, PRAGMA, ...).
	ReturnsRows func(stmt string) bool
	// Counted gives the number of rows that the server has counted so far for the statement which runs with ctx. Such a
	// statement goes out as a query whatever its first word is: its text does not tell whether it answers with rows
	// (T-SQL needs no ; between statements). Nil, or a nil answer = ReturnsRows decides.
	Counted func(ctx context.Context) func() int64
	// Affects says whether a statement's affected row count means anything. Nil = always.
	Affects func(stmt string) bool
	// NoCount: a statement that Affects denies says "Statement executed" instead of 0 rows.
	NoCount bool
	// Arg converts one bound value for the driver (after ConvertArg). Nil = as is.
	Arg func(v any) any
	// Savepoint joins a batch to the transaction open on a pinned connection. Nil = the engine has none to join.
	Savepoint *Savepoint
	// CountsRows says whether "0 rows affected" can be believed for changes to ref (no NOCOUNT, no INSTEAD OF
	// trigger). Asked only when a planned change of one row changed nothing and the row is not there; the save
	// then fails. Nil = such a save passes as before.
	CountsRows func(ctx context.Context, q Queryer, ref db.ObjRef) (bool, error)
	// Answered says whether an error of a COMMIT is the server's own refusal (see db.CommitError). Nil = always: the
	// database is a file this process writes.
	Answered func(err error) bool
	// OwnTx runs a write in a transaction of its own instead of the driver's autocommit: the server may commit the
	// statement before a cancel reaches it and answer the cancel all the same.
	OwnTx bool
	// LateCancel: the server commits a write by itself and may have done so when a cancel arrives, but answers the same
	// either way, so the error of a cancelled write says that it may be saved.
	LateCancel bool
	// Send is the text the server gets for a statement of the user (SQL Server's MERGE needs its ;). Nil = as it is.
	Send func(stmt string) string
	// Refuse says why a statement of the user cannot be sent (SQL Server's GO 3). Nil = nothing is refused.
	Refuse  func(stmt string) error
	Dialect string // the db.Dialect name, to tell reads from writes
}

// SQLBackend is a Backend over database/sql.
type SQLBackend struct {
	DB   *sql.DB
	Opts SQLOptions

	mu     sync.Mutex
	pinned bool        // every statement runs on conn
	conn   *sql.Conn   // nil once a pinned backend is closed
	script *script     // set when it is pinned to run a file
	abort  func()      // ends a statement that is still running on conn, and the connection with it; nil = no way to
	tx     *sql.Tx     // HoldTx: the open transaction of a pinned connection
	inTx   atomic.Bool // OpenTx: its answer after the last statement
}

// Aborter is a driver connection that can be ended while a statement runs on it.
type Aborter interface{ Abort() }

// closeWait is how long closing a pinned connection waits for the statement that runs on it.
var closeWait = 5 * time.Second

var errPinBusy = errors.New("the statement before this one is still running on the tab's connection: wait for it, or close the tab, which ends its transaction")

// lock takes a pinned connection for one statement, or gives up with ctx.
func (b *SQLBackend) lock(ctx context.Context) error {
	for !b.mu.TryLock() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (%w)", errPinBusy, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if b.conn == nil {
		b.mu.Unlock()
		return errors.New("pinned session closed")
	}
	return nil
}

func NewSQL(pool *sql.DB, o SQLOptions) *SQLBackend { return &SQLBackend{DB: pool, Opts: o} }

func (b *SQLBackend) Ping(ctx context.Context) error {
	if b.pinned {
		if err := b.lock(ctx); err != nil {
			return err
		}
		defer b.mu.Unlock()
		return b.conn.PingContext(ctx)
	}
	return b.DB.PingContext(ctx)
}

func (b *SQLBackend) Close() error {
	if b.pinned { // a pinned backend returns its connection; an open transaction is rolled back first
		if b.abort != nil { // a statement that waits for a lock would keep the tab open for as long
			wait, cancel := context.WithTimeout(context.Background(), closeWait)
			err := b.lock(wait)
			cancel()
			if err == nil {
				b.mu.Unlock()
			} else if errors.Is(err, errPinBusy) {
				b.abort()
			}
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.conn == nil {
			return nil
		}
		if b.tx != nil {
			b.tx.Rollback()
			b.tx = nil
		}
		b.conn.ExecContext(context.Background(), "ROLLBACK") // no transaction open: the error is the expected answer
		if b.script != nil {
			b.script.restore(b.conn)
		}
		err := b.conn.Close()
		b.conn = nil
		return err
	}
	db.CloseCursors(b.DB) // an open cursor keeps its connection: DB.Close would leave it
	return b.DB.Close()
}

// Pin lends one connection out of the pool.
func (b *SQLBackend) Pin(ctx context.Context) (Backend, error) {
	c, err := b.DB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("get connection: %w", err)
	}
	p := &SQLBackend{DB: b.DB, Opts: b.Opts, conn: c, pinned: true}
	if sc := db.ScriptOf(ctx); sc != nil {
		if p.script, err = newScript(ctx, sc, b.Opts.Dialect, c); err != nil {
			c.Close()
			return nil, err
		}
	}
	c.Raw(func(dc any) error {
		if a, ok := dc.(Aborter); ok {
			p.abort = a.Abort
		}
		return nil
	})
	return p, nil
}

var rowWords = map[string]bool{"SELECT": true, "WITH": true, "SHOW": true, "EXPLAIN": true, "DESCRIBE": true, "DESC": true, "VALUES": true,
	"PRAGMA": true, "TABLE": true, "FROM": true, "SUMMARIZE": true, "EXEC": true, "EXECUTE": true, "CALL": true}

// duckWords answer with rows on DuckDB, besides rowWords.
var duckWords = map[string]bool{"PIVOT": true, "PIVOT_WIDER": true, "PIVOT_LONGER": true, "UNPIVOT": true}

// FirstWord is the first keyword of a statement, upper-cased, after comments and opening parentheses.
func FirstWord(stmt string) string {
	s := stmt
	for {
		s = strings.TrimLeft(s, " \t\r\n("+db.BOM)
		switch {
		case strings.HasPrefix(s, "--"):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			if i := strings.Index(s[2:], "*/"); i >= 0 { // from behind the /*: "/*/" does not end itself
				s = s[i+4:]
				continue
			}
			return ""
		}
		break
	}
	end := 0
	for end < len(s) && (s[end] == '_' || s[end] >= 'a' && s[end] <= 'z' || s[end] >= 'A' && s[end] <= 'Z') {
		end++
	}
	return strings.ToUpper(s[:end])
}

// StripLead removes leading whitespace and comments and a trailing semicolon.
func StripLead(stmt string) string {
	s := strings.TrimSpace(stmt)
	for {
		switch {
		case strings.HasPrefix(s, "--"):
			i := strings.IndexByte(s, '\n')
			if i < 0 {
				return ""
			}
			s = strings.TrimSpace(s[i:])
		case strings.HasPrefix(s, "/*"):
			i := strings.Index(s[2:], "*/")
			if i < 0 {
				return ""
			}
			s = strings.TrimSpace(s[i+4:])
		default:
			return strings.TrimSpace(strings.TrimSuffix(s, ";"))
		}
	}
}

// RowStatement is the default ReturnsRows: the first keyword (of a WITH the one behind its CTEs), or a RETURNING / OUTPUT clause.
func RowStatement(dialect, stmt string) bool {
	w := FirstWord(stmt)
	return dialect == "duckdb" && duckWords[w] || rowWords[w] && !(w == "WITH" && db.WithWrites(dialect, stmt)) || db.ReturnsRows(dialect, stmt)
}

// Drain reads what is left of a statement that writes. Closing the rows early cancels it on some servers, and they
// roll back what it did; an error after the last row we kept has to be seen too.
func Drain(rows *sql.Rows) error {
	for {
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !rows.NextResultSet() {
			return rows.Err()
		}
	}
}

// maxMore is how many results of one statement are kept after the first: a loop can send any number.
const maxMore = 50

// ReadMore is Drain that keeps the results after the first one in res.More, each with up to limit rows (0 = all).
func ReadMore(rows *sql.Rows, res *db.Result, limit int, norm func(v any, typ string) any) error {
	_, err := readMore(rows, res, limit, norm)
	return err
}

// readMore also tells how many rows all the results had, those that were cut included.
func readMore(rows *sql.Rows, res *db.Result, limit int, norm func(v any, typ string) any) (n int64, err error) {
	left, last := 0, res
	for {
		if last != nil {
			if n += int64(len(last.Rows)); last.Truncated { // the reader is one row ahead
				n++
			}
		}
		for rows.Next() { // what the limit cut
			n++
		}
		if err := rows.Err(); err != nil {
			return n, err
		}
		if !rows.NextResultSet() {
			break
		}
		last = nil
		types, err := rows.ColumnTypes()
		if err != nil {
			return n, fmt.Errorf("read columns: %w", err)
		}
		if len(types) == 0 {
			continue
		}
		if len(res.More) == maxMore {
			left++
			continue
		}
		m, err := ReadRows(rows, types, limit, norm)
		if err != nil {
			return n, err
		}
		res.More, last = append(res.More, m), m
	}
	if left > 0 {
		res.Message = strings.TrimSpace(fmt.Sprintf("%s\nThe statement answered with %d results; the last %d are not shown.", res.Message, left+maxMore+1, left))
	}
	return n, rows.Err()
}

func (b *SQLBackend) args(in []any) []any {
	if b.Opts.Arg == nil || len(in) == 0 {
		return in
	}
	out := make([]any, len(in))
	for i, a := range in {
		out[i] = b.Opts.Arg(a)
	}
	return out
}

func (b *SQLBackend) sent(text string) string {
	if b.Opts.Send == nil {
		return text
	}
	return b.Opts.Send(text)
}

// affected is r.RowsAffected. SQLite's driver has no result for a text it finds no statement in (a NUL byte ends the text for
// it), and database/sql reads that one all the same.
func affected(r sql.Result) (n int64, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("the driver gave no result")
		}
	}()
	return r.RowsAffected()
}

func (b *SQLBackend) Query(ctx context.Context, text string, args []any, limit int) (out *db.Result, err error) {
	if b.Opts.Refuse != nil {
		if err := b.Opts.Refuse(text); err != nil {
			return nil, err
		}
	}
	text = b.sent(text)
	var q Queryer = b.DB
	if b.pinned {
		if err := b.lock(ctx); err != nil {
			return nil, err
		}
		defer b.mu.Unlock()
		q = b.conn
		if b.Opts.OpenTx != nil {
			defer b.askTx()
		}
		if b.Opts.HoldTx {
			if done, err := b.txVerb(text); done {
				return &db.Result{Message: "Statement executed"}, err
			}
		}
		if b.tx != nil {
			q = b.tx
		}
	}
	if !b.pinned && db.TxVerb(b.Opts.Dialect, text) == 1 { // the pool does not end a transaction on a connection it takes back
		c, err := b.DB.Conn(ctx)
		if err != nil {
			return nil, fmt.Errorf("get connection: %w", err)
		}
		defer c.Close()
		defer c.ExecContext(context.Background(), "ROLLBACK")
		q = c
	}
	if b.Opts.LateCancel && ctx.Err() == nil {
		defer func(open bool) { err = b.late(ctx, text, open, err) }(b.pinned && b.Opts.OpenTx != nil && b.askTx())
	}
	args = b.args(args)
	rowsBack := false
	if b.Opts.ReturnsRows != nil {
		rowsBack = b.Opts.ReturnsRows(text)
	} else {
		rowsBack = RowStatement(b.Opts.Dialect, text)
	}
	var counted func() int64
	if b.Opts.Counted != nil {
		counted = b.Opts.Counted(ctx)
	}
	if !rowsBack && counted == nil {
		run := q.ExecContext
		if b.Opts.OwnTx && b.tx == nil && b.script == nil && !IsDDL(text) && db.TxVerb(b.Opts.Dialect, text) == 0 {
			run = b.inOwnTx
		}
		r, err := run(ctx, text, args...)
		if err != nil {
			return nil, db.StatementError(b.Opts.Dialect, text, err, b.Opts.Answered)
		}
		n, _ := affected(r) // some drivers cannot tell: 0 then
		return b.done(text, n), nil
	}
	if !b.pinned && b.Opts.Locks != nil && b.Opts.Locks(text) {
		ctx = db.OwnTx(ctx)
		tx, err := b.DB.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		q = tx
	}
	qctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := q.QueryContext(qctx, text, args...)
	if err != nil {
		return nil, db.StatementError(b.Opts.Dialect, text, err, b.Opts.Answered)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	res := &db.Result{}
	if len(types) == 0 { // a statement the keyword check took for a query (EXEC of a procedure without a result)
		if err := Drain(rows); err != nil {
			return nil, db.StatementError(b.Opts.Dialect, text, err, b.Opts.Answered)
		}
		if !rowsBack {
			return b.done(text, counted()), nil
		}
		res.Message = "OK"
		return res, nil
	}
	res, err = ReadRows(rows, types, limit, b.Opts.Normalize)
	if err == nil && b.Opts.TypeName != nil {
		for i := range res.Columns {
			res.Columns[i].Type = b.Opts.TypeName(res.Columns[i].Type)
		}
	}
	if err == nil && (!db.IsReadOnly(b.Opts.Dialect, text) || db.SeveralReads(b.Opts.Dialect, text)) {
		n, err := readMore(rows, res, limit, b.Opts.Normalize)
		if err != nil {
			return nil, err
		}
		if counted != nil && db.CountsBesideRows(text) {
			if n = counted() - n; n > 0 {
				res.Message = strings.TrimSpace(AffectedMessage(n) + "\n" + res.Message)
			}
		}
		if b.Opts.TypeName != nil {
			for _, m := range res.More {
				for i := range m.Columns {
					m.Columns[i].Type = b.Opts.TypeName(m.Columns[i].Type)
				}
			}
		}
		return res, nil
	}
	if err == nil && res.Truncated && !b.pinned { // a pinned connection is drained by rows.Close, not cancelled: cancelling could end its transaction
		cancel()
	}
	return res, err
}

// done is the result of a statement that answered without rows, n rows affected.
func (b *SQLBackend) done(text string, n int64) *db.Result {
	if n < 0 || b.Opts.Affects != nil && !b.Opts.Affects(text) {
		if b.Opts.NoCount && n >= 0 {
			return &db.Result{Message: "Statement executed"}
		}
		n = 0
	}
	if w := FirstWord(text); IsDDL(w) || b.Opts.Dialect == "oracle" && (w == "BEGIN" || w == "DECLARE" || w == "CALL") { // drivers answer 0 or 1 for these
		return &db.Result{Message: "Statement executed"}
	}
	return &db.Result{Affected: n, Message: AffectedMessage(n)}
}

// late marks the error of a cancelled write that no transaction (open: before it ran, or one that it began) holds back.
func (b *SQLBackend) late(ctx context.Context, text string, open bool, err error) error {
	if err == nil || ctx.Err() == nil || open || db.IsReadOnly(b.Opts.Dialect, text) || db.LoneTxVerb(b.Opts.Dialect, text) != 0 ||
		b.pinned && b.Opts.OpenTx != nil && b.askTx() {
		return err
	}
	return db.Unconfirmed(err)
}

func (b *SQLBackend) inOwnTx(ctx context.Context, text string, args ...any) (sql.Result, error) {
	ctx = db.OwnTx(ctx)
	begin := b.DB.BeginTx
	if b.pinned {
		begin = b.conn.BeginTx
	}
	tx, err := begin(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	r, err := tx.ExecContext(ctx, text, args...)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	return r, db.CommitTx(ctx, tx, b.Opts.Answered)
}

// runOne runs stmts[i] and fails when it is a change of one row and that row is gone.
func (b *SQLBackend) runOne(ctx context.Context, q Queryer, stmts []db.Statement, i int) error {
	if b.Opts.Refuse != nil {
		if err := b.Opts.Refuse(stmts[i].Text); err != nil {
			return err
		}
	}
	r, err := q.ExecContext(ctx, b.sent(stmts[i].Text), b.args(stmts[i].Args)...)
	if err != nil || b.Opts.CountsRows == nil {
		return err
	}
	n, err := affected(r)
	ck := db.CheckAfter(stmts, i, n)
	if err != nil || ck == nil {
		return nil
	}
	rows, err := q.QueryContext(ctx, ck.Text, b.args(ck.Args)...)
	if err != nil {
		return fmt.Errorf("look for the row: %w", err)
	}
	defer rows.Close()
	found, into := ck.Numbers()
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return fmt.Errorf("look for the row: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("look for the row: %w", err)
	}
	rows.Close()
	bad := ck.Judge(found)
	if bad == nil || db.Stale(bad) != nil && b.Opts.Dialect != "mssql" { // there the count can be hidden, and what is compared is our own new value then
		return bad
	}
	if sure, err := b.Opts.CountsRows(ctx, q, ck.Ref); err != nil {
		return fmt.Errorf("look for the row: %w", err)
	} else if sure {
		return bad
	}
	return nil
}

// txVerb runs a BEGIN, COMMIT or ROLLBACK of a pinned connection (mu held); done is false for any other statement.
func (b *SQLBackend) txVerb(text string) (done bool, err error) {
	switch v := db.LoneTxVerb(b.Opts.Dialect, text); {
	case v > 0 && b.tx != nil:
		return true, errors.New("a transaction is already open")
	case v > 0: // not the statement's context: the transaction outlives it
		b.tx, err = b.conn.BeginTx(context.Background(), nil)
		return true, err
	case v < 0 && b.tx != nil:
		tx := b.tx
		b.tx = nil
		if FirstWord(text) == "ROLLBACK" {
			return true, tx.Rollback()
		}
		return true, db.StatementError(b.Opts.Dialect, text, tx.Commit(), b.Opts.Answered)
	}
	return false, nil
}

// askTx asks OpenTx about the pinned connection (mu held). A connection that is lost has no transaction.
func (b *SQLBackend) askTx() (open bool) {
	b.conn.Raw(func(dc any) error {
		open = b.Opts.OpenTx(dc)
		return nil
	})
	b.inTx.Store(open)
	return open
}

func (b *SQLBackend) Run(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	if b.pinned {
		if err := b.lock(ctx); err != nil {
			return 0, err
		}
		defer b.mu.Unlock()
		if b.Opts.OpenTx != nil {
			defer b.askTx()
		}
	}
	if b.script != nil {
		return b.runScript(ctx, stmts, atomic)
	}
	if !atomic {
		var q Queryer = b.DB
		if b.pinned {
			q = b.conn
		}
		if b.tx != nil {
			q = b.tx
		}
		for i := range stmts {
			sent, open := ctx.Err() == nil, b.pinned && b.Opts.OpenTx != nil && b.askTx()
			if err := b.runOne(ctx, q, stmts, i); err != nil {
				if b.Opts.LateCancel && sent {
					err = b.late(ctx, stmts[i].Text, open, err)
				}
				return i, err
			}
		}
		return len(stmts), nil
	}
	tx, err := b.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	if _, joined := tx.(savepoint); !joined {
		ctx = db.OwnTx(ctx)
	}
	for i := range stmts {
		if err := b.runOne(ctx, tx, stmts, i); err != nil {
			rerr := tx.Rollback()
			if _, joined := tx.(savepoint); joined && rerr != nil {
				err = fmt.Errorf("%w (the transaction open on this connection is lost, with what it did before: %v)", err, rerr)
			}
			return i, err
		}
	}
	if err := db.CommitTx(ctx, tx, b.Opts.Answered); err != nil {
		return len(stmts) - 1, err
	}
	return len(stmts), nil
}

// BootConnector runs the bootstrap statements on every new physical connection.
type BootConnector struct {
	driver.Connector
	Stmts []string
}

func (b BootConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := b.Connector.Connect(ctx)
	if err != nil || len(b.Stmts) == 0 {
		return c, err
	}
	for _, st := range b.Stmts {
		if err := execOn(ctx, c, st); err != nil {
			c.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return c, nil
}

func execOn(ctx context.Context, c driver.Conn, st string) error {
	if ex, ok := c.(driver.ExecerContext); ok {
		_, err := ex.ExecContext(ctx, st, nil)
		if err != driver.ErrSkip {
			return err
		}
	}
	var ps driver.Stmt
	var err error
	if pc, ok := c.(driver.ConnPrepareContext); ok {
		ps, err = pc.PrepareContext(ctx, st)
	} else {
		ps, err = c.Prepare(st)
	}
	if err != nil {
		return err
	}
	defer ps.Close()
	if se, ok := ps.(driver.StmtExecContext); ok {
		_, err = se.ExecContext(ctx, nil)
		return err
	}
	_, err = ps.Exec(nil) //nolint:staticcheck // the only path left for a driver without the context interfaces
	return err
}

var (
	_ Backend    = (*SQLBackend)(nil)
	_ PinBackend = (*SQLBackend)(nil)
)
