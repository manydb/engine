package cassandra

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"manydb/internal/db"
)

const filteringNote = "ALLOW FILTERING was added: no key or index covers this filter, so Cassandra reads the rows and filters them server-side (slow on big tables)"

// filterArgs turns the filter bar's text values into driver values, in placeholder order. A frozen collection, a tuple, a user
// type, a vector or a duration goes into the text as a literal, as in the key of an edit: the driver wants Go types for it.
func filterArgs(fs db.FilterSet, types map[string]gocql.TypeInfo, text string, args []any) (string, []any, error) {
	i := 0
	var out []any
	var lits []string // per placeholder; "" = stays bound
	for _, f := range fs.Active() {
		if f.Column == db.RawColumn {
			continue
		}
		// ask Where how many placeholders the filter has: an IN list may hold quoted commas
		_, own, err := db.FilterSet{Filters: []db.Filter{f}}.Where(db.CQL, nil, 1)
		if err != nil {
			return "", nil, err
		}
		for range own {
			ti, lit := types[f.Column], ""
			v := args[i]
			if ti != nil {
				if raw, ok := viaJSON(ti); ok && raw {
					lit, err = keyLiteral(ti, fmt.Sprint(v))
				} else if ok {
					if lit = strings.TrimSpace(fmt.Sprint(v)); !durationRe.MatchString(lit) {
						err = fmt.Errorf("%q is not a duration (want 1mo2d3h4m5s)", lit)
					}
				} else {
					v, err = goValue(ti, v)
				}
			}
			if err != nil {
				return "", nil, fmt.Errorf("filter on %s: %w", f.Column, err)
			}
			if lits = append(lits, lit); lit == "" {
				out = append(out, v)
			}
			i++
		}
	}
	return inline(text, lits), out, nil
}

var durationRe = regexp.MustCompile(`^(?i)-?(\d+(y|mo|w|d|h|ms|us|µs|ns|m|s))+$`)

// inline puts the literals in place of their placeholders. A ? inside a quoted name or string is none.
func inline(text string, lits []string) string {
	var b strings.Builder
	n, quote := 0, rune(0)
	for _, r := range text {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == '?' && n < len(lits):
			if n++; lits[n-1] != "" {
				b.WriteString(lits[n-1])
				continue
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

// checkFilters rejects what CQL cannot express before the server does with a cryptic message.
func checkFilters(fs db.FilterSet) error {
	act := fs.Active()
	if fs.Or && len(act) > 1 {
		return errors.New("CQL has no OR: use one filter, or an IN filter")
	}
	for _, f := range act {
		if f.Column == db.AnyColumn {
			return errors.New("CQL cannot search every column at once: pick a column for the filter")
		}
	}
	return nil
}

// prepare qualifies the reference and loads column types when there are filters to convert.
func (s *session) prepare(ctx context.Context, rq db.RowQuery) (db.RowQuery, map[string]gocql.TypeInfo, error) {
	ks, err := s.ksOf(rq.ObjRef)
	if err != nil {
		return rq, nil, err
	}
	rq.Schema = ks
	if err := checkFilters(rq.Filters); err != nil {
		return rq, nil, err
	}
	if len(rq.Filters.Active()) == 0 {
		return rq, nil, nil
	}
	types, err := s.colTypes(ctx, rq.ObjRef)
	return rq, types, err
}

// Rows has no OFFSET to use: LIMIT offset+limit rows are read and the first offset are dropped, so a deep page costs as
// much as everything before it (StreamRows is for reading a whole table). ORDER BY only works on clustering columns inside
// one partition; the server's error says so.
func (s *session) Rows(ctx context.Context, rq db.RowQuery) (*db.Result, error) {
	skip, limit := rq.Offset, rq.Limit
	if limit > 0 {
		rq.Limit += skip
	}
	var res *db.Result
	start := time.Now()
	filtering, err := s.selectRows(ctx, rq, func(text string, args []any) (err error) {
		res, err = s.run(ctx, text, args, limit, skip)
		return err
	})
	if err != nil {
		return nil, err
	}
	if filtering {
		res.Message = filteringNote
	}
	res.Duration = time.Since(start)
	return res, nil
}

// StreamRows implements db.RowStreamer. The driver keeps the server's paging state between two pages, so the time grows
// with the size of the table, not with its square.
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	q.Limit, q.Seek, q.Key = 0, nil, nil
	_, err := s.selectRows(ctx, q, func(text string, args []any) error {
		it := s.query(text, args...).PageSize(db.StreamBatch).IterContext(ctx)
		rd, err := newReader(it.Columns())
		if err != nil {
			it.Close()
			return err
		}
		cols := resultColumns(it.Columns())
		send := func(rows [][]any) error { return each(&db.Result{HasRows: true, Columns: cols, Rows: rows}) }
		var rows [][]any
		sent := false
		for {
			row, ok, err := rd.next(it)
			if err != nil {
				it.Close()
				return err
			}
			if !ok {
				break
			}
			if rows = append(rows, row); len(rows) == db.StreamBatch {
				if err := send(rows); err != nil {
					it.Close()
					return err
				}
				rows, sent = nil, true
			}
		}
		if err := it.Close(); err != nil { // also what broke off the loop: a part of a table must not pass for all of it
			return err
		}
		if len(rows) > 0 || !sent { // an empty table still has columns
			return send(rows)
		}
		return nil
	})
	return err
}

// selectRows builds the SELECT of rq and runs it, a second time with ALLOW FILTERING when the server asks for that. It
// asks before it answers any row, so run never has to take rows back.
func (s *session) selectRows(ctx context.Context, rq db.RowQuery, run func(text string, args []any) error) (filtering bool, err error) {
	rq, types, err := s.prepare(ctx, rq)
	if err != nil {
		return false, err
	}
	rq.Offset = 0
	text, args, err := db.BuildSelect(db.CQL, rq, nil)
	if err != nil {
		return false, err
	}
	if text, args, err = filterArgs(rq.Filters, types, text, args); err != nil {
		return false, err
	}
	err = run(text, args)
	if err != nil && len(rq.Filters.Active()) > 0 && needsFiltering(err) {
		return true, run(text+" ALLOW FILTERING", args)
	}
	return false, err
}

func needsFiltering(err error) bool { return strings.Contains(err.Error(), "ALLOW FILTERING") }

// Count estimates from system.size_estimates, which counts partitions (not rows) and refreshes every few minutes;
// an unfiltered estimate of 0 falls through to the exact SELECT COUNT(*), which scans the whole table.
func (s *session) Count(ctx context.Context, rq db.RowQuery, estimate bool) (db.Count, error) {
	rq, types, err := s.prepare(ctx, rq)
	if err != nil {
		return db.Count{}, err
	}
	filtered := len(rq.Filters.Active()) > 0
	if estimate && !filtered {
		rows, err := s.maps(ctx, "SELECT partitions_count FROM system.size_estimates WHERE keyspace_name = ? AND table_name = ?", rq.Schema, rq.Name)
		if err != nil {
			return db.Count{}, fmt.Errorf("count estimate: %w", err)
		}
		var n int64
		for _, r := range rows {
			v, _ := r["partitions_count"].(int64)
			n += v
		}
		if n > 0 {
			return db.Count{N: n}, nil
		}
	}
	text, args, err := db.BuildCount(db.CQL, rq, nil)
	if err != nil {
		return db.Count{}, err
	}
	if text, args, err = filterArgs(rq.Filters, types, text, args); err != nil {
		return db.Count{}, err
	}
	count := func(text string) (n int64, err error) {
		err = s.query(text, args...).ScanContext(ctx, &n)
		return n, err
	}
	n, err := count(text)
	if err != nil && filtered && needsFiltering(err) {
		n, err = count(text + " ALLOW FILTERING")
	}
	if err != nil {
		return db.Count{}, fmt.Errorf("count: %w", err)
	}
	return db.Count{N: n, Exact: true}, nil
}
