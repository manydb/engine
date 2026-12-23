package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

var _ db.RowStreamer = (*session)(nil)

// order gives the pages of a table without a key an order. edit changes the SELECT, nil = not at all; fixed is false
// where there is none, and the UIs say so.
//
// A table is read in the order it is stored in, so a page without a sort needs nothing, unless there is an index for its
// filter: the server takes that for some pages and not for others. Among rows that sort alike the
// server takes any (a small LIMIT is sorted in another way than a large one), and there is no row address to settle it:
// an index on the sorted columns does, whose entries with equal values follow the row, else the other columns do. Rows
// that are equal in all of them look the same on every page.
func (s *session) order(ctx context.Context, q *db.RowQuery) (edit func(string) string, fixed bool) {
	if len(q.Key) > 0 || q.Limit <= 0 {
		return nil, true
	}
	if s.conn.Driver == config.SingleStore || !s.stored(ctx, q.ObjRef) { // SingleStore reads its partitions in parallel
		return nil, false
	}
	active := q.Filters.Active()
	if len(q.Sort) == 0 && !s.indexed(ctx, q.ObjRef, active) {
		return nil, true
	}
	if len(active) == 0 {
		if ix := s.sortIndex(ctx, q.ObjRef, q.Sort); ix != "" {
			from := " FROM " + db.MySQL.QualifiedName(q.ObjRef)
			return func(text string) string {
				return strings.Replace(text, from, from+" FORCE INDEX FOR ORDER BY ("+db.MySQL.Quote(ix)+")", 1)
			}, true
		}
	}
	cols, err := s.loadColumns(ctx, q.ObjRef)
	fixed = err == nil
	for _, c := range cols {
		if slices.ContainsFunc(q.Sort, func(x db.Sort) bool { return x.Column == c.Name }) {
			if e := tie(c); e != "" && e != db.MySQL.Quote(c.Name) { // a and A sort alike
				q.Tie = append(q.Tie, e)
			}
			continue
		}
		if e := tie(c); e != "" {
			q.Tie = append(q.Tie, e)
		} else {
			fixed = false
		}
	}
	return nil, fixed
}

// tie is how a column tells rows apart in ORDER BY, "" for one that is too large for the server's sort buffer.
func tie(c db.Column) string {
	name := db.MySQL.Quote(c.Name)
	typ, rest, _ := strings.Cut(strings.ToLower(c.Type), "(")
	switch typ {
	case "char", "varchar", "binary", "varbinary":
		var n int
		if fmt.Sscan(strings.TrimRight(strings.SplitN(rest, ")", 2)[0], " "), &n); n > 255 {
			return ""
		}
		return "CAST(" + name + " AS BINARY)"
	case "text", "tinytext", "mediumtext", "longtext", "blob", "tinyblob", "mediumblob", "longblob", "json", "vector",
		"geometry", "point", "linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geometrycollection", "geomcollection":
		return ""
	}
	return name
}

// stored says whether ref is a table of an engine that keeps its rows in one order (cached with the filter columns, so
// DDL clears it).
func (s *session) stored(ctx context.Context, ref db.ObjRef) bool {
	return len(s.cached("stored\x00"+ref.Schema+"."+ref.Name, func() ([]string, error) {
		return s.names(ctx, `SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND TABLE_TYPE IN ('BASE TABLE', 'SYSTEM VERSIONED')
			AND ENGINE IN ('InnoDB', 'MyISAM', 'Aria', 'MEMORY')`, s.schemaOf(ref), ref.Name)
	})) > 0
}

// indexed says whether an index may serve one of the filters.
func (s *session) indexed(ctx context.Context, ref db.ObjRef, active []db.Filter) bool {
	if len(active) == 0 {
		return false
	}
	cols := s.cached("ixcols\x00"+ref.Schema+"."+ref.Name, func() ([]string, error) { // "" is an expression
		return s.names(ctx, "SELECT DISTINCT COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", s.schemaOf(ref), ref.Name)
	})
	return cols == nil || slices.ContainsFunc(active, func(f db.Filter) bool { // SQL typed as a filter may even hold a join
		return f.Column == db.RawColumn || len(cols) > 0 && (f.Column == db.AnyColumn || slices.Contains(cols, "") ||
			slices.ContainsFunc(cols, func(c string) bool { return strings.EqualFold(c, f.Column) }))
	})
}

// sortIndex is an index that has exactly the rows of a table in the order of sort, "" for none.
func (s *session) sortIndex(ctx context.Context, ref db.ObjRef, sort []db.Sort) string {
	list := s.cached("ix\x00"+ref.Schema+"."+ref.Name, func() ([]string, error) {
		unseen := "IS_VISIBLE = 'YES'"
		if s.maria {
			unseen = "IGNORED = 'NO'"
		}
		return s.names(ctx, `SELECT CONCAT(INDEX_NAME, CHAR(0), GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX SEPARATOR '\0'))
			FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND `+unseen+`
			GROUP BY INDEX_NAME HAVING SUM(INDEX_TYPE <> 'BTREE' OR SUB_PART IS NOT NULL OR COLUMN_NAME IS NULL OR COLLATION <> 'A') = 0`, s.schemaOf(ref), ref.Name)
	})
	for _, l := range list {
		cols := strings.Split(l, "\x00")
		name, cols := cols[0], cols[1:]
		ok := len(cols) >= len(sort)
		for i := 0; ok && i < len(sort); i++ {
			ok = strings.EqualFold(cols[i], sort[i].Column) && sort[i].Desc == sort[0].Desc
		}
		if ok {
			return name
		}
	}
	return ""
}

// cached is get's answer, kept with the filter columns. An error is not kept.
func (s *session) cached(key string, get func() ([]string, error)) []string {
	s.mu.RLock()
	v, ok := s.cols[key]
	s.mu.RUnlock()
	if ok {
		return v
	}
	v, err := get()
	if err != nil {
		return nil
	}
	s.mu.Lock()
	s.cols[key] = v
	s.mu.Unlock()
	return v
}

func (s *session) names(ctx context.Context, text string, args ...any) ([]string, error) {
	rows, err := s.db().QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n sql.NullString
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n.String)
	}
	return out, rows.Err()
}

// StreamRows reads a table with one statement (see db.RowStreamer).
// shortcut: a table that is not InnoDB is locked for writers until it is read, as mysqldump does; pages would write rows
// twice or leave them out.
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	if s.pinned {
		return db.ErrNoStream
	}
	var cols []string
	if len(q.Filters.Active()) > 0 {
		var err error
		if cols, err = s.colNames(ctx, q.ObjRef); err != nil {
			return err
		}
	}
	q.Limit, q.Offset, q.Seek, q.Key, q.Tie = 0, 0, nil, nil, nil
	text, args, err := db.BuildSelect(s.filterDialect(q.ObjRef), q, cols)
	if err != nil {
		return err
	}
	if s.maria { // the server's time limit is meant for queries that get out of hand; in MySQL's hint 0 stands for that limit
		text = "SET STATEMENT max_statement_time = 0 FOR " + text
	} else {
		text = "SELECT /*+ MAX_EXECUTION_TIME(4294967295) */ " + strings.TrimPrefix(text, "SELECT ")
	}
	return sqlbase.Stream(s.exact(ctx, q.ObjRef), s.db(), text, args, normalize, nil, each)
}
