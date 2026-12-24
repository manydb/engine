package postgres

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"manydb/internal/db"
)

var errReadOnly = errors.New("connection is read_only")

func (s *session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun(s.Caps().Lexer(), stmt); res != nil {
		return res, nil
	}
	if s.c.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), stmt) {
		return nil, errReadOnly
	}
	if db.CopyFromStdin(stmt) {
		return nil, db.ErrCopyFromStdin
	}
	db.YieldFor(db.CursorServer(s.c), "postgres", stmt)
	res, err := s.run(ctx, stmt, nil, limit, true)
	s.forgetDefinitions(stmt)
	if err == nil { // the statement may have changed any table's columns
		s.colMu.Lock()
		s.cols, s.types = map[string][]string{}, nil
		s.colMu.Unlock()
	}
	return res, withPosition(err, stmt, stmt)
}

// withPosition adds where in stmt the server found the error ("at line 2, column 15"): PostgreSQL reports a 1-based
// character offset into sent, which may wrap stmt (a paged SELECT).
func withPosition(err error, sent, stmt string) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return err
	}
	return withHint(atPosition(err, int(pe.Position), sent, stmt))
}

// withHint adds the server's hint on a line of its own. Its DETAIL is left out on purpose: it quotes values of the row, and
// a masked column must not show in an error. Only what stands in the way of a DROP (2BP01) is told: the names of objects.
func withHint(err error) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return err
	}
	if pe.Detail != "" && pe.Code == "2BP01" {
		err = fmt.Errorf("%w\nDETAIL: %s", err, pe.Detail)
	}
	if pe.Hint != "" {
		err = fmt.Errorf("%w\nHINT: %s", err, pe.Hint)
	}
	return err
}

func atPosition(err error, position int, sent, stmt string) error {
	if position <= 0 {
		return err
	}
	pos := position - 1
	if i := strings.Index(sent, stmt); i > 0 {
		pos -= len([]rune(sent[:i]))
	}
	r := []rune(stmt)
	if pos < 0 || pos > len(r) {
		return err
	}
	before := string(r[:pos])
	line := strings.Count(before, "\n") + 1
	col := len([]rune(before[strings.LastIndexByte(before, '\n')+1:])) + 1
	return fmt.Errorf("%w at line %d, column %d", err, line, col)
}

func (s *session) run(ctx context.Context, stmt string, args []any, limit int, dirty bool) (*db.Result, error) {
	start := time.Now()
	var res *db.Result
	err := s.use(ctx, func(c *conn) (err error) {
		c.dirty = c.dirty || dirty
		res, err = c.fetch(ctx, s.p(), stmt, args, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	res.Duration = time.Since(start)
	if res.Truncated {
		s.p().nameTypes(ctx, res.Columns) // the connection of a cut result may have been given up before it could be asked
	}
	return res, nil
}

// fetch runs one statement and normalizes its rows (text format, decoded by result OID).
func (c *conn) fetch(ctx context.Context, p *pool, stmt string, args []any, limit int) (*db.Result, error) {
	c.takeNotices()
	qctx, stop := context.WithCancel(ctx)
	defer stop()
	rows, err := c.Query(qctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	r := newReader(c, rows)
	res := r.page(limit)
	cut := res.Truncated && !c.pinned && db.IsReadOnly("postgres", stmt)
	var giveUp *time.Timer
	if cut { // not for a write, which the server would roll back; and a cancel would abort the transaction the pin holds (25P02 on the next statement): rows.Close drains instead
		if giveUp = p.stop(c, stmt); giveUp == nil {
			stop() // abandon the rest instead of draining it: pgx sends a cancel request, and the connection is not used again
		}
	}
	rows.Close()
	if cut {
		// Used again only when the server said that it has stopped the statement (stop), the rest then ended in
		// time, and no cancel request is on its way: pgx sends one when ctx ends.
		if giveUp == nil || !giveUp.Stop() || ctx.Err() != nil {
			c.bad = true
		}
	} else if err := rows.Err(); err != nil {
		return nil, err
	}
	return c.finish(ctx, p, r, res), nil
}

// finish adds what is known once a result's rows were read (or given up): the command tag, notices and column types.
func (c *conn) finish(ctx context.Context, p *pool, r *rowReader, res *db.Result) *db.Result {
	tm, oids, rows := c.TypeMap(), r.oids, r.rows
	tag := rows.CommandTag()
	res.Affected = tag.RowsAffected()
	if !res.HasRows {
		res.Message = tagMessage(tag)
	}
	if n := c.takeNotices(); n != "" {
		res.Message, res.Printed = strings.TrimSpace(res.Message+"\n"+n), n
	}
	if c.moved && !c.bad {
		res.From = c.tableOf(ctx, rows.FieldDescriptions())
	}
	if !c.bad {
		for i, oid := range oids {
			res.Columns[i].Type = c.typeName(ctx, p, oid)
		}
	} else {
		for i, oid := range oids {
			res.Columns[i].Type = knownTypeName(tm, oid)
		}
	}
	return res
}

// tableOf is the one table all columns come from, by the server's description of the result. A temporary table is left out: no
// other connection can read or write it.
func (c *conn) tableOf(ctx context.Context, cols []pgconn.FieldDescription) *db.ObjRef {
	var oid uint32
	for i, f := range cols {
		if i > 0 && f.TableOID != oid {
			return nil
		}
		oid = f.TableOID
	}
	if oid == 0 {
		return nil
	}
	ref := db.ObjRef{Kind: db.KindTable}
	if err := c.QueryRow(ctx, `SELECT n.nspname, c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = $1::oid AND c.relkind IN ('r', 'p') AND c.relpersistence <> 't'`, strconv.FormatUint(uint64(oid), 10)).Scan(&ref.Schema, &ref.Name); err != nil {
		return nil
	}
	return &ref
}

// whoamiSQL names the server a connection is on: behind a load balancer the second connection may reach another server,
// where the same pid is somebody else's.
const whoamiSQL = "pg_postmaster_start_time()::text || ' ' || coalesce(host(inet_server_addr()), '') || ' ' || coalesce(inet_server_port()::text, '')"

// stopSQL signals the backend that is running a statement. pg_cancel_backend returns when the signal is sent, and a
// backend drops a signal that finds it between two statements, so once this has answered, the statement is ending
// or over and nothing can reach the statement that runs next. Only the statement that is to be stopped may be
// signalled: the backend is asked for by its pid, on the server the connection is on, and by what it runs (behind a
// pooler the pid a connection knows is not its backend's).
const stopSQL = "SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE pid = $1 AND state = 'active' AND left(query, 200) = left($2, 200) AND " + whoamiSQL + " = $3"

// stop ends the statement c is running, whose other rows nobody asked for, from another connection of the pool. It
// returns a timer that closes c if rows are still coming a second later, or nil when the statement could not be
// stopped this way: no connection to do it from, a server without these functions, a pooler or a load balancer in
// between, or no answer in time. Then it has to be stopped as it always was, through its context, and c is not used
// again.
//
// Through its context pgx sends a cancel request. That costs 100 ms and the connection, because a cancel request
// stops whatever its connection runs when it arrives, and nothing tells when it has arrived: a pooler may take a
// request and deliver it later, and the server signals the backend twice for one request, so even the error of
// the stopped statement does not say that the request is used up. A connection that was sent one is never used
// again; one that was stopped here is.
func (p *pool) stop(c *conn, stmt string) *time.Timer {
	if !p.stops.Load() || c.on == "" {
		return nil
	}
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), p.cfg.ConnectTimeout)
	o := p.spare(ctx)
	cancel()
	if o == nil {
		return nil
	}
	defer p.put(o)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var sent bool
	err := o.QueryRow(ctx, stopSQL, strconv.FormatUint(uint64(c.PgConn().PID()), 10), stmt, c.on).Scan(&sent)
	var pe *pgconn.PgError
	switch {
	case err == nil && sent:
		nc := c.PgConn().Conn()
		return time.AfterFunc(time.Second, func() { nc.Close() })
	case errors.As(err, &pe): // this server cannot do it: not asked again
		p.stops.Store(false)
	case err != nil && !errors.Is(err, pgx.ErrNoRows): // no answer: the signal may still be sent, for whatever o's backend finds then
		o.bad = true
	}
	return nil // also when the statement is over already, or is not to be seen from here
}

func tagMessage(tag pgconn.CommandTag) string {
	switch {
	case tag.Insert(), tag.Update(), tag.Delete(), tag.Select():
		n := tag.RowsAffected()
		if n == 1 {
			return "1 row affected"
		}
		return fmt.Sprintf("%d rows affected", n)
	}
	return tag.String()
}

// unnamed starts the type of a column whose type pgx does not know and the server was not asked for.
const unnamed = "oid:"

func knownTypeName(tm *pgtype.Map, oid uint32) string {
	if t, ok := tm.TypeForOID(oid); ok {
		return t.Name
	}
	return unnamed + strconv.FormatUint(uint64(oid), 10)
}

// nameTypes gives the columns of a cut result the names of their custom types where the connection of the result
// could not be asked for them: it was busy with the rest of the result, or given up. Another connection of the pool
// is asked, once per type, so a column's type reads the same however long its result is. cols are the lists to fill
// in, all of the same columns.
func (p *pool) nameTypes(ctx context.Context, cols ...[]db.ResultColumn) {
	oids := map[int]uint32{}
	ask := false
	for i, c := range cols[0] {
		if v, ok := strings.CutPrefix(c.Type, unnamed); ok {
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				oids[i] = uint32(n)
				_, known := p.types.Load(uint32(n))
				ask = ask || !known
			}
		}
	}
	if ask { // shortcut: on an error the columns keep their number
		usePool(ctx, p, func(c *conn) error {
			for _, oid := range oids {
				c.typeName(ctx, p, oid)
			}
			return nil
		})
	}
	for i, oid := range oids {
		if v, ok := p.types.Load(oid); ok {
			for _, l := range cols {
				l[i].Type = v.(string)
			}
		}
	}
}

// typeName resolves custom types (enums, domains, extensions) through pg_type once per pool.
func (c *conn) typeName(ctx context.Context, p *pool, oid uint32) string {
	if t, ok := c.TypeMap().TypeForOID(oid); ok {
		return t.Name
	}
	if v, ok := p.types.Load(oid); ok {
		return v.(string)
	}
	var name string
	if err := c.QueryRow(ctx, "SELECT format_type($1::oid, NULL)", strconv.FormatUint(uint64(oid), 10)).Scan(&name); err != nil {
		return knownTypeName(c.TypeMap(), oid)
	}
	p.types.Store(oid, name)
	return name
}

// normalize turns a text-format value into the shared Result value types.
func normalize(tm *pgtype.Map, oid uint32, b []byte) any {
	if b == nil {
		return nil
	}
	s := string(b)
	switch oid {
	case pgtype.BoolOID:
		return s == "t"
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID:
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case pgtype.OIDOID, pgtype.XIDOID, pgtype.CIDOID:
		if n, err := strconv.ParseUint(s, 10, 64); err == nil {
			return n
		}
	case pgtype.Float4OID, pgtype.Float8OID:
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case pgtype.ByteaOID:
		if h, ok := strings.CutPrefix(s, `\x`); ok {
			if out, err := hex.DecodeString(h); err == nil {
				return out
			}
		}
	// timestamptz stays the server's text: it carries the offset, so the shown value, a filter on it
	// and a key written back all denote the same instant whatever the client and session zones are.
	case pgtype.DateOID, pgtype.TimestampOID:
		var t time.Time
		if err := tm.Scan(oid, pgtype.TextFormatCode, b, &t); err == nil { // infinity falls through as text
			switch {
			case t.Year() < 1: // 0044-03-15 BC is the year -43 to Go: the server's text is right
				return s
			case oid == pgtype.DateOID:
				return db.Day(t)
			}
			return t
		}
	}
	return s
}

// strings runs a query returning one text column.
func (s *session) strings(ctx context.Context, sql string, args ...any) ([]string, error) {
	var out []string
	err := s.query(ctx, sql, args, func(r pgx.Rows) error {
		var v string
		if err := r.Scan(&v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// query runs a catalog query and calls scan for each row.
func (s *session) query(ctx context.Context, sql string, args []any, scan func(pgx.Rows) error) error {
	begun := false
	return s.readAgain(ctx, &begun, func(c *conn) error {
		rows, err := c.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			begun = true
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	})
}

// readAgain is use for a read of the catalog. CockroachDB refuses one with 40001 when another session changes the schema
// at that moment, and expects it to be sent again: a few times, with a pause. Not when begun says that rows were handed
// on, and not inside a transaction, where only the whole of it can be repeated.
func (s *session) readAgain(ctx context.Context, begun *bool, read func(*conn) error) error {
	err := s.use(ctx, read)
	if !s.crdb || s.held != nil {
		return err
	}
	for i := 0; i < 4 && isRetry(err) && !*begun; i++ {
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(50<<i) * time.Millisecond):
		}
		err = s.use(ctx, read)
	}
	if isRetry(err) {
		return fmt.Errorf("another session is changing the schema and the server refused this read; try again: %w", err)
	}
	return err
}

// ref fills in the default schema.
func (s *session) ref(r db.ObjRef) db.ObjRef {
	if r.Schema == "" {
		r.Schema = s.CurrentSchema()
	}
	return r
}

// filterCols returns the column names Any-column filters expand to, and the dialect that knows the types of the JSON
// columns and of those that are sorted by their text (both cached per table).
func (s *session) filterCols(ctx context.Context, q db.RowQuery) ([]string, db.Dialect, error) {
	hasAny, named := false, false
	for _, f := range q.Filters.Active() {
		hasAny = hasAny || f.Column == db.AnyColumn
		named = named || f.Column != db.AnyColumn && f.Column != db.RawColumn && db.ComparesValues(f.Op)
	}
	if !hasAny && !named && len(q.Sort) == 0 && (q.At == nil || !s.crdb) { // CockroachDB: a key may need a cast to be compared
		return nil, db.PG, nil
	}
	cs, err := s.typedCols(ctx, q.ObjRef)
	if err != nil {
		if hasAny || ctx.Err() != nil {
			return nil, db.PG, err
		}
		return nil, db.PG, nil // a relative without that catalog: the filter or the sort names its column itself
	}
	var cols []string
	for _, c := range cs {
		if searchable(c.Type) && !c.Invisible { // a match in a column that is not shown looks like none
			cols = append(cols, c.Name)
		}
	}
	return cols, db.PG.WithColumns(cs), nil
}

// typedCols are the columns of ref, read once.
func (s *session) typedCols(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	key := ref.Schema + "." + ref.Name
	s.colMu.Lock()
	cs, ok := s.types[key]
	s.colMu.Unlock()
	if ok {
		return cs, nil
	}
	cs, err := s.columns(ctx, ref)
	if err != nil {
		return nil, err
	}
	s.colMu.Lock()
	if s.types == nil {
		s.types = map[string][]db.Column{}
	}
	s.types[key] = cs
	s.colMu.Unlock()
	return cs, nil
}

// searchable: the "Any column" filter casts every listed column to text for every row; binary and
// text-search columns are huge and meaningless as text, so they are left out of that search.
func searchable(typ string) bool {
	switch strings.ToLower(typ) {
	case "bytea", "tsvector", "tsquery", "oid":
		return false
	}
	return true
}

// pkey returns the primary key columns in key order (cached with the filter columns, so DDL clears it).
// A catalog without pg_constraint (Vertica) just gives no key: the browse stays unordered.
func (s *session) pkey(ctx context.Context, ref db.ObjRef) []string {
	key := "pk\x00" + ref.Schema + "." + ref.Name
	s.colMu.Lock()
	pk, ok := s.cols[key]
	s.colMu.Unlock()
	if ok {
		return pk
	}
	pk = []string{}
	err := s.query(ctx, `SELECT a.attname::text FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY (k.conkey)
		WHERE k.contype = 'p' AND n.nspname = $1 AND c.relname = $2 ORDER BY array_position(k.conkey, a.attnum)`,
		[]any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
			var n string
			err := r.Scan(&n)
			pk = append(pk, n)
			return err
		})
	if err != nil {
		if ctx.Err() != nil { // cancelled: the browse fails anyway, do not remember "no key"
			return nil
		}
		pk = []string{}
	}
	s.colMu.Lock()
	s.cols[key] = pk
	s.colMu.Unlock()
	return pk
}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	q.ObjRef = s.ref(q.ObjRef)
	cols, d, err := s.filterCols(ctx, q)
	if err != nil {
		return nil, err
	}
	if q.Key == nil {
		q.Key = s.pkey(ctx, q.ObjRef)
	}
	order := q.KeyOrder(d, len(q.Key) > 0 && s.ownKey(ctx, q.ObjRef)) // not Redshift and the like: they take a key and do not enforce it
	scan, fixed := s.diskOrder(ctx, &q)
	sql, args, err := db.BuildSelect(d, q, cols)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	var res *db.Result
	if err = s.use(ctx, func(c *conn) error {
		read := func() (err error) {
			res, err = c.fetch(ctx, s.p(), sql, args, 0)
			return err
		}
		if scan {
			return s.inTx(ctx, c, scanOrder, read)
		}
		return read()
	}); err != nil {
		return nil, err
	}
	res.Duration, res.Unordered = time.Since(start), !fixed && db.Loose(q, res)
	res.Ordered(d, q, order)
	return res, nil
}

func (s *session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	q.ObjRef = s.ref(q.ObjRef)
	if estimate && len(q.Filters.Active()) == 0 && s.crdb {
		n, err := s.crdbEstimate(ctx, q.ObjRef)
		if err == nil && n > 0 {
			return db.Count{N: n}, nil
		}
	} else if estimate && len(q.Filters.Active()) == 0 {
		n := int64(-1)
		err := s.query(ctx, `SELECT CASE WHEN c.relkind IN ('r','m','p') THEN c.reltuples::bigint ELSE -1 END
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`,
			[]any{q.Schema, q.Name}, func(r pgx.Rows) error { return r.Scan(&n) })
		if err != nil {
			return db.Count{}, fmt.Errorf("estimate rows: %w", err)
		}
		if n > 0 { // -1 is never analyzed, 0 can be stale stats of a filled table: count exactly
			return db.Count{N: n}, nil
		}
	}
	cols, d, err := s.filterCols(ctx, q)
	if err != nil {
		return db.Count{}, err
	}
	sql, args, err := db.BuildCount(d, q, cols)
	if err != nil {
		return db.Count{}, err
	}
	var n int64
	err = s.use(ctx, func(c *conn) error { return c.QueryRow(ctx, sql, args...).Scan(&n) })
	if err != nil {
		return db.Count{}, fmt.Errorf("count rows: %w", err)
	}
	return db.Count{N: n, Exact: true}, nil
}

func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	cs := make([]db.Change, len(changes))
	for i, c := range changes {
		c.ObjRef = s.ref(c.ObjRef)
		if !s.counts { // nobody could tell that a comparison failed
			c.Seen, c.Unseen = nil, nil
		}
		cs[i] = c
	}
	cs = db.WithSeen(cs)
	if !s.crdb || s.p() == nil {
		return db.PlanSQL(db.PG, cs)
	}
	var out []db.Statement
	for i, n := 0, 0; i < len(cs); i = n { // the changes of one table after another
		for n = i + 1; n < len(cs) && cs[n].ObjRef == cs[i].ObjRef; n++ {
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cols, err := s.typedCols(ctx, cs[i].ObjRef)
		cancel()
		if err != nil {
			return nil, err
		}
		st, err := db.PlanSQL(db.PG.WithColumns(cols), cs[i:n])
		if err != nil {
			return nil, err
		}
		for j := range st {
			st[j].Change += i
		}
		out = append(out, st...)
	}
	return out, nil
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// rowsElsewhere: a BEFORE or INSTEAD OF trigger or a rule may do something else with a row than the statement says,
// also one on a partition.
const rowsElsewhere = `WITH RECURSIVE r (oid) AS (
	SELECT c.oid FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2
	UNION SELECT i.inhrelid FROM pg_inherits i JOIN r ON i.inhparent = r.oid)
	SELECT EXISTS (SELECT 1 FROM pg_trigger t JOIN r ON t.tgrelid = r.oid WHERE NOT t.tgisinternal AND t.tgtype & 66 <> 0)
		OR EXISTS (SELECT 1 FROM pg_rewrite w JOIN r ON w.ev_class = r.oid WHERE w.ev_type <> '1')`

// applyStmt runs stmts[i] and fails when it is a change of one row and that row is gone.
func (s *session) applyStmt(ctx context.Context, ex execer, stmts []db.Statement, i int) error {
	tag, err := ex.Exec(ctx, stmts[i].Text, stmts[i].Args...)
	if err != nil {
		return err
	}
	ck := db.CheckAfter(stmts, i, tag.RowsAffected())
	if ck == nil || !s.counts || !tag.Update() && !tag.Delete() {
		return nil
	}
	n, into := ck.Numbers()
	if err := ex.QueryRow(ctx, ck.Text, ck.Args...).Scan(into...); err != nil {
		return fmt.Errorf("look for the row: %w", err)
	}
	if err := ck.Judge(n); err == nil || db.Stale(err) != nil {
		return err
	}
	if !s.crdb {
		var elsewhere bool
		if err := ex.QueryRow(ctx, rowsElsewhere, ck.Ref.Schema, ck.Ref.Name).Scan(&elsewhere); err != nil {
			return fmt.Errorf("look for the row: %w", err)
		}
		if elsewhere {
			return nil
		}
	}
	return db.ErrRowGone
}

// noTx statements cannot run inside a transaction block.
func noTx(text string) bool {
	t := strings.ToUpper(strings.Join(strings.Fields(text), " "))
	return strings.HasPrefix(t, "CREATE DATABASE") || strings.HasPrefix(t, "DROP DATABASE") ||
		strings.Contains(t, " CONCURRENTLY") || strings.HasPrefix(t, "VACUUM")
}

// wantTx: one transaction for the batch, unless the engine has none (Vertica has no BEGIN) or a statement cannot run in one.
// A single statement runs in its own implicit transaction, which is just as atomic.
func wantTx(transactions bool, stmts []db.Statement) bool {
	if len(stmts) == 1 {
		return false
	}
	for _, st := range stmts {
		transactions = transactions && !noTx(st.Text)
	}
	return transactions
}

// Atomic is db.AtomicSession: DDL is rolled back with the rest. Not on CockroachDB, which finishes some schema changes after the
// COMMIT, and not for CONCURRENTLY, which leaves an invalid index behind when it fails.
func (s *session) Atomic(stmts []db.Statement) bool {
	if s.crdb && db.ChangesSchema(stmts) {
		return false
	}
	if newValuesFirst(stmts) > 0 {
		return false
	}
	return wantTx(s.caps.Transactions, stmts) || len(stmts) == 1 && !concurrently(stmts[0].Text)
}

func concurrently(text string) bool {
	return noTx(text) && strings.Contains(strings.ToUpper(strings.Join(strings.Fields(text), " ")), " CONCURRENTLY")
}

func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	if len(stmts) == 0 {
		return nil
	}
	if s.c.ReadOnly {
		for _, st := range stmts {
			if !st.ReadOnly && !db.IsReadOnly(s.Caps().Lexer(), st.Text) {
				return errReadOnly
			}
		}
	}
	if err := noCopy(stmts); err != nil {
		return err
	}
	if n := newValuesFirst(stmts); n > 0 {
		if err := s.Apply(ctx, stmts[:n]); err != nil {
			return err
		}
		if err := s.Apply(ctx, stmts[n:]); err != nil {
			return db.StoppedAt(n, fmt.Errorf("%w\nThe new values of the enum types are saved: the first %d of the %d statements", err, n, len(stmts)))
		}
		return nil
	}
	db.YieldCursors(db.CursorServer(s.c))
	defer s.forgetAllDefinitions()
	s.colMu.Lock()
	s.cols = map[string][]string{}          // structure may change
	if !s.crdb || db.ChangesSchema(stmts) { // else an import would read the types again for each batch
		s.types = nil
	}
	s.colMu.Unlock()
	if s.crdb {
		if done, err := s.crdbApply(ctx, stmts); done {
			return err
		}
	}
	return s.applyBody(ctx, stmts)
}

var addValueRe = regexp.MustCompile(`^ALTER TYPE .+ ADD VALUE ('(?:[^']|'')*')(?: (?:BEFORE|AFTER) '(?:[^']|'')*')?$`)

// newValuesFirst is how many statements a schema diff has up to its last ALTER TYPE ... ADD VALUE, when a later one uses such a
// value: the server refuses that until the value is committed. 0 = the batch stays whole.
func newValuesFirst(stmts []db.Statement) int {
	n, used := 0, false
	var values []string
	for i, st := range stmts {
		if m := addValueRe.FindStringSubmatch(st.Text); m != nil {
			n, values = i+1, append(values, m[1])
			continue
		}
		used = used || slices.ContainsFunc(values, func(v string) bool { return strings.Contains(st.Text, strings.Trim(v, "'")) })
	}
	if !used || n == len(stmts) {
		return 0
	}
	return n
}

func noCopy(stmts []db.Statement) error {
	for i, st := range stmts {
		if db.CopyFromStdin(st.Text) {
			return fmt.Errorf("statement %d (%s): %w", i+1, firstLine(st.Shown()), db.ErrCopyFromStdin)
		}
	}
	return nil
}

// applyBody runs stmts, in one transaction when the engine and the statements allow it. CockroachDB aborts a
// transaction that lost a conflict with 40001 and expects the client to run it again: it rolled back, so the
// batch is retried as a whole, a few times.
func (s *session) applyBody(ctx context.Context, stmts []db.Statement) error {
	err := s.applyOnce(ctx, stmts)
	for i := 0; s.crdb && i < 3 && isRetry(err) && ctx.Err() == nil; i++ {
		time.Sleep(time.Duration(50<<i) * time.Millisecond)
		err = s.applyOnce(ctx, stmts)
	}
	return err
}

// answered: the server refused the COMMIT. A server that goes away during a COMMIT (57P, 08)
// may have saved the transaction, and 40003 is CockroachDB saying that it does not know.
func answered(err error) bool {
	if errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, pgx.ErrTxClosed) {
		return true
	}
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code != "40003" && pe.Code != "57P01" && pe.Code != "57P02" && pe.Code != "57P05" && !strings.HasPrefix(pe.Code, "08")
}

func isRetry(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "40001"
}

func (s *session) applyOnce(ctx context.Context, stmts []db.Statement) error {
	useTx := wantTx(s.caps.Transactions, stmts)
	broke := false
	err := s.use(ctx, func(c *conn) error {
		var ex execer = c.Conn
		var tx pgx.Tx
		if useTx {
			var err error
			if tx, err = c.Begin(ctx); err != nil {
				return notSent{fmt.Errorf("begin: %w", err)}
			}
			ex = tx
			if s.crdb { // DDL must stay in the batch's transaction: CockroachDB 25+ commits before each DDL by default
				if _, err := tx.Exec(ctx, crdbKeepDDL); err != nil && !isUnknownSetting(err) {
					tx.Rollback(context.Background())
					return fmt.Errorf("begin: %w", err)
				}
			}
		} else if err := c.wake(ctx); err != nil {
			return err
		}
		for i, st := range stmts {
			if err := s.applyStmt(ctx, ex, stmts, i); err != nil {
				if tx != nil {
					rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					tx.Rollback(rctx)
					cancel()
				}
				broke = tx == nil && c.IsClosed()
				err = fmt.Errorf("%w\nStatement: %s", withHint(err), firstLine(st.Shown()))
				if s.crdb && tx != nil { // no COMMIT was sent, so its DDL is not done either (see Atomic)
					return db.NothingSaved(err)
				}
				return err
			}
			if tx == nil {
				c.reused = false // this one stays: pool.use must not run the batch again on another connection
			}
		}
		if tx != nil {
			known := answered                     // a deferred constraint speaks up here
			if ctx.Err() != nil || c.IsClosed() { // no COMMIT is sent
				known = nil
			}
			err := withHint(tx.Commit(ctx))
			if s.crdb && crdbHalf(err) {
				err = crdbTookBack(stmts, err)
			}
			return db.CommitError(err, known)
		}
		return nil
	})
	return autocommitError(err, broke)
}

// autocommitError is the error of a statement that commits itself. broke says that the connection is gone with it.
func autocommitError(err error, broke bool) error {
	if err != nil && broke && !answered(err) {
		return db.Unconfirmed(err)
	}
	return err
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func (s *session) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	if s.crdb {
		return s.crdbProcesses(ctx)
	}
	var out []db.ProcessInfo
	err := s.query(ctx, `SELECT pid::text, coalesce(usename, '')::text, coalesce(datname, '')::text, coalesce(state, '')::text,
		coalesce(extract(epoch FROM now() - query_start), 0)::float8, coalesce(query, '')
		FROM pg_stat_activity WHERE state IS NOT NULL AND state <> 'idle' AND pid <> pg_backend_pid() ORDER BY query_start`, nil,
		func(r pgx.Rows) error {
			var p db.ProcessInfo
			var secs float64
			if err := r.Scan(&p.ID, &p.User, &p.DB, &p.State, &secs, &p.Query); err != nil {
				return err
			}
			p.Elapsed, p.Ends = time.Duration(secs*float64(time.Second)), strings.HasPrefix(p.State, idleInTx)
			if p.Ends {
				p.Idle, p.Note = true, db.EndsNote
			}
			out = append(out, p)
			return nil
		})
	return out, err
}

// idleInTx starts the two states of a session that waits for its client with a transaction open.
const idleInTx = "idle in transaction"

func (s *session) Kill(ctx context.Context, id string) error {
	if s.c.ReadOnly {
		return errReadOnly
	}
	if s.crdb {
		return s.crdbKill(ctx, id)
	}
	state, sent, err := s.signal(ctx, id, "pg_cancel_backend", "(state LIKE 'idle%') IS NOT TRUE")
	switch {
	case err != nil:
		return fmt.Errorf("cancel backend: %w", err)
	case !sent && strings.HasPrefix(state, idleInTx): // the server says true for it and does nothing
		return errors.New("its statement has ended, but the session holds its transaction open: read the list again and kill it there to end the session")
	case !sent && state == "idle":
		return errors.New("its statement has ended already")
	case !sent:
		return errors.New("cancel backend: no such process")
	}
	return nil
}

// signal calls fn, one of PostgreSQL's two functions that stop a backend, on process id if when holds for it. state is
// the one the process was in, "" when there is none.
func (s *session) signal(ctx context.Context, id, fn, when string) (state string, sent bool, err error) {
	pid, err := strconv.Atoi(id)
	if err != nil {
		return "", false, fmt.Errorf("bad process id %q", id)
	}
	err = s.use(ctx, func(c *conn) error {
		err := c.QueryRow(ctx, "SELECT coalesce(state, '')::text, CASE WHEN "+when+" THEN "+fn+"(pid) ELSE false END FROM pg_stat_activity WHERE pid = $1", pid).Scan(&state, &sent)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	return state, sent, err
}

var _ db.SessionEnder = (*session)(nil)

// EndSession ends a session that is idle in a transaction, which rolls the transaction back and frees its locks.
func (s *session) EndSession(ctx context.Context, id string) error {
	if s.c.ReadOnly {
		return errReadOnly
	}
	if s.crdb {
		return errors.New("the process list of CockroachDB has running statements only")
	}
	state, sent, err := s.signal(ctx, id, "pg_terminate_backend", "state LIKE '"+idleInTx+"%'")
	switch {
	case err != nil:
		return fmt.Errorf("terminate backend: %w", err)
	case !sent && state == "":
		return errors.New("terminate backend: no such process")
	case !sent:
		return fmt.Errorf("the session is not idle in a transaction any more (%s), so it was not ended: read the list again", state)
	}
	for wait := time.Now().Add(3 * time.Second); time.Now().Before(wait); time.Sleep(50 * time.Millisecond) { // the signal is only on its way
		state, _, err := s.signal(ctx, id, "pg_terminate_backend", "false")
		if err != nil || state == "" {
			return err
		}
	}
	return errors.New("the server was told to end the session, but it is still there")
}

var _ db.ProcessLister = (*session)(nil)
