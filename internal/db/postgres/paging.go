package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"manydb/internal/db"
)

var _ db.RowStreamer = (*session)(nil)

// scanOrder makes PostgreSQL read a table in the order its rows lie on disk, which is the same for each page and costs
// nothing, where sorting by ctid would read the whole table for every page. By itself it starts a scan where somebody
// else's is (synchronize_seqscans), lets several processes read, and goes over to an index or away from it as OFFSET
// grows. A bitmap scan, which is left for the filters, reads in this order too.
const scanOrder = "SET LOCAL synchronize_seqscans = off; SET LOCAL max_parallel_workers_per_gather = 0; SET LOCAL enable_indexscan = off; SET LOCAL enable_indexonlyscan = off"

// diskOrder decides how the pages of a table without a key get an order. With scan, q is to run under scanOrder; ok is
// false for what has no row address: a view, a foreign table, and the servers that only speak PostgreSQL's protocol.
func (s *session) diskOrder(ctx context.Context, q *db.RowQuery) (scan, ok bool) {
	if len(q.Key) > 0 || q.Limit <= 0 {
		return false, true
	}
	if s.crdb {
		if !s.hasRowid(ctx, q.ObjRef) {
			return false, false
		}
		q.Tie = []string{"rowid"}
		return false, true
	}
	if !s.cursors || !s.onDisk(ctx, q.ObjRef) {
		return false, false
	}
	raw := false
	for _, f := range q.Filters.Active() {
		raw = raw || f.Column == db.RawColumn // it may hold a subquery, whose join decides the order
	}
	if len(q.Sort) == 0 && !raw {
		return true, true
	}
	q.Tie = []string{"tableoid", "ctid"}
	return false, true
}

// hasRowid says whether CockroachDB gave a table without a key its hidden one.
func (s *session) hasRowid(ctx context.Context, ref db.ObjRef) bool {
	return s.once(ctx, "disk", ref, `SELECT count(*) = 1 FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 AND column_name = 'rowid' AND is_hidden = 'YES'`)
}

// onDisk says whether every row of a relation, those of its partitions and children included, has a ctid of its own.
func (s *session) onDisk(ctx context.Context, ref db.ObjRef) bool {
	return s.once(ctx, "disk", ref, `WITH RECURSIVE r (oid) AS (
		SELECT c.oid FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2
		UNION SELECT i.inhrelid FROM pg_inherits i JOIN r ON i.inhparent = r.oid)
		SELECT coalesce(bool_and(c.relkind IN ('r', 'm', 'p') AND coalesce(a.amname, 'heap') = 'heap'), false)
		FROM r JOIN pg_class c ON c.oid = r.oid LEFT JOIN pg_am a ON a.oid = c.relam`)
}

// ownKey says whether a primary key tells all rows of a table apart: those of the tables that inherit from it, which a read
// of it shows too, can have the same key. A partitioned table has one key for all of its partitions.
func (s *session) ownKey(ctx context.Context, ref db.ObjRef) bool {
	return s.crdb || s.cursors && s.once(ctx, "ownkey", ref, `SELECT NOT EXISTS (SELECT 1 FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhparent
		JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind <> 'p')`)
}

// once asks the catalog a yes or no question about a relation and keeps the answer with the filter columns, so DDL
// clears it.
func (s *session) once(ctx context.Context, what string, ref db.ObjRef, question string) bool {
	key := what + "\x00" + ref.Schema + "." + ref.Name
	s.colMu.Lock()
	v, known := s.cols[key]
	s.colMu.Unlock()
	if known {
		return len(v) > 0
	}
	ok := false
	if err := s.query(ctx, question, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error { return r.Scan(&ok) }); err != nil {
		return false
	}
	v = []string{}
	if ok {
		v = []string{"ctid"}
	}
	s.colMu.Lock()
	s.cols[key] = v
	s.colMu.Unlock()
	return ok
}

// inTx runs f in a transaction that begins with settings, which end with it.
func (s *session) inTx(ctx context.Context, c *conn, settings string, f func() error) error {
	if c.PgConn().TxStatus() != 'I' { // the transaction of a dump: its settings are not ours to change
		return f()
	}
	if _, err := c.PgConn().Exec(ctx, "BEGIN; "+settings).ReadAll(); err != nil {
		if c.PgConn().TxStatus() != 'I' {
			c.bad = true
		}
		return notSent{err}
	}
	if err := f(); err != nil {
		c.bad = c.bad || c.PgConn().TxStatus() != 'I' && !c.rollback(ctx)
		return err
	}
	_, err := c.PgConn().Exec(ctx, "COMMIT").ReadAll()
	return err
}

func (c *conn) rollback(ctx context.Context) bool {
	_, err := c.PgConn().Exec(ctx, "ROLLBACK").ReadAll()
	return err == nil
}

// StreamRows reads a table with one statement, and so as it was at one moment (see db.RowStreamer).
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	q.ObjRef = s.ref(q.ObjRef)
	cols, d, err := s.filterCols(ctx, q)
	if err != nil {
		return err
	}
	q.Limit, q.Offset, q.Seek, q.Key, q.Tie = 0, 0, nil, nil, nil
	sql, args, err := db.BuildSelect(d, q, cols)
	if err != nil {
		return err
	}
	var broke error // after the first batch: kept from use, which may run the statement again on another connection
	err = s.use(ctx, func(c *conn) error {
		read := func() error {
			c.takeNotices()
			qctx, cancel := context.WithCancel(ctx)
			defer cancel()
			rows, err := c.Query(qctx, sql, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			r := newReader(c, rows)
			for n := 0; ; n++ {
				res := r.page(db.StreamBatch)
				err := rows.Err()
				if n == 0 {
					if err != nil && !res.Truncated {
						return err
					}
					for i, oid := range r.oids {
						r.cols[i].Type = knownTypeName(c.TypeMap(), oid)
						res.Columns[i].Type = r.cols[i].Type
					}
					s.p().nameTypes(ctx, r.cols, res.Columns)
				}
				if err == nil || res.Truncated {
					err = each(res)
				}
				if err != nil {
					broke, c.bad = err, true // pgx sends a cancel request, so the connection is not used again
					return err
				}
				if !res.Truncated {
					return nil
				}
			}
		}
		err := error(nil)
		if s.cursors || s.crdb {
			err = s.inTx(ctx, c, "SET LOCAL statement_timeout = 0", read)
		} else { // Redshift and the like: no SET LOCAL, or no time limit of their own
			err = read()
		}
		if broke != nil {
			return nil
		}
		return err
	})
	if broke != nil {
		return ctxErr(ctx, broke)
	}
	return withPosition(err, sql, sql)
}
