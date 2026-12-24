package clickhouse

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// readonlyUser opens a session of an account that may not change settings.
func readonlyUser(t *testing.T, s db.Session) db.Session { return userWith(t, s, "readonly = 1") }

// userWith opens a session of an account with the given settings.
func userWith(t *testing.T, s db.Session, settings string) db.Session {
	t.Helper()
	ctx := context.Background()
	u := tmpName()
	for _, q := range []string{"CREATE USER " + u + " IDENTIFIED BY 'x' SETTINGS " + settings, "GRANT SELECT ON *.* TO " + u} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP USER "+u, 0) })
	host, port, _ := net.SplitHostPort(s.(*session).opts.Addr[0])
	p, _ := strconv.Atoi(port)
	c, err := driver{}.Open(ctx, config.Connection{Host: host, Port: p, User: u, Password: "x", Database: s.CurrentDatabase()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Every row is on exactly one page, whatever the order: the parts of a table are read in parallel, and the sorting
// key is not unique.
func TestPagesHoldEveryRowOnce(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	const rows = 300000
	ro := readonlyUser(t, s)
	for _, key := range []string{"id", "g", "(g, toDate(ts))", "tuple()"} {
		n := tmpName()
		if _, err := s.Exec(ctx, "CREATE TABLE "+n+" (id UInt32, g UInt8, ts DateTime) ENGINE = MergeTree ORDER BY "+key, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0) })
		s.Exec(ctx, "SYSTEM STOP MERGES "+n, 0)
		for i := range 10 {
			if _, err := s.Exec(ctx, fmt.Sprintf("INSERT INTO %s SELECT number + %d, number %% 7, number FROM numbers(%d)", n, i*rows/10, rows/10), 0); err != nil {
				t.Fatal(err)
			}
		}
		for name, q := range map[string]db.RowQuery{
			"plain":     {},
			"by g":      {Sort: []db.Sort{{Column: "g"}}},
			"by g desc": {Sort: []db.Sort{{Column: "g", Desc: true}}},
			"by id":     {Sort: []db.Sort{{Column: "id"}}},
			"filtered":  {Filters: db.FilterSet{Filters: []db.Filter{{Column: "g", Op: "<", Value: "100", Enabled: true}}}},
		} {
			for who, x := range map[string]db.Session{"": s, " (readonly = 1)": ro} {
				if key == "tuple()" && x == ro && len(q.Sort) == 0 { // nothing to order by, and no right to read with one thread
					continue
				}
				q := q
				q.ObjRef, q.Limit = db.ObjRef{Name: n, Kind: db.KindTable}, 5000
				seen := map[any]bool{}
				for ; q.Offset < rows; q.Offset += q.Limit {
					res, err := x.Rows(ctx, q)
					if err != nil {
						t.Fatal(err)
					}
					for _, r := range res.Rows {
						seen[r[0]] = true
					}
				}
				if len(seen) != rows {
					t.Errorf("ORDER BY %s, %s%s: the pages hold %d of %d rows", key, name, who, len(seen), rows)
				}
			}
		}
	}
}

func TestPageWithoutKeyForReadonlyUser(t *testing.T) {
	s := open(t)
	n := tmpName()
	for _, q := range []string{"CREATE TABLE " + n + " (id UInt32) ENGINE = MergeTree ORDER BY tuple()", "INSERT INTO " + n + " VALUES (1), (2), (3)"} {
		if _, err := s.Exec(context.Background(), q, 0); err != nil {
			t.Fatal(err)
		}
	}
	defer s.Exec(context.Background(), "DROP TABLE "+n, 0)
	if res, err := readonlyUser(t, s).Rows(context.Background(), db.RowQuery{ObjRef: db.ObjRef{Name: n}, Limit: 2}); err != nil || len(res.Rows) != 2 {
		t.Errorf("%+v %v", res, err)
	}
}

// The other engines and views have no row address and no sorting key. The rows of a Distributed table come from several
// servers, which no setting puts in order: its pages say so.
func TestPagesOfOtherEngines(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	src := padded(t, s, "MergeTree ORDER BY id", 10)
	names := map[string]string{}
	for _, e := range []string{"Log", "StripeLog", "Memory"} {
		names[e] = padded(t, s, e, 10)
	}
	for what, ddl := range map[string]string{
		"view": "VIEW %s AS SELECT id, g, pad FROM " + src, "grouped view": "VIEW %s AS SELECT id, any(g) AS g, any(pad) AS pad FROM " + src + " GROUP BY id",
		"Merge": "TABLE %s AS " + src + " ENGINE = Merge(currentDatabase(), '^" + src + "$')", "Distributed": "TABLE %s AS " + src + " ENGINE = Distributed('default', currentDatabase(), '" + src + "')",
	} {
		n := tmpName()
		if _, err := s.Exec(ctx, "CREATE "+fmt.Sprintf(ddl, n), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0) })
		names[what] = n
	}
	ro := readonlyUser(t, s)
	for what, n := range names {
		for by, sort := range map[string][]db.Sort{"": nil, "by g": {{Column: "g", Desc: true}}} {
			for who, x := range map[string]db.Session{"": s, "readonly = 1": ro} {
				q := db.RowQuery{ObjRef: db.ObjRef{Name: n}, Sort: sort, Limit: 5000}
				seen, loose := map[any]bool{}, false
				for ; q.Offset < cursorRows; q.Offset += q.Limit {
					var res *db.Result
					err := inRoom(func() (err error) { res, err = x.Rows(ctx, q); return err })
					if err != nil {
						t.Fatal(what, by, who, err)
					}
					loose = loose || res.Unordered
					for _, r := range res.Rows {
						seen[r[0]] = true
					}
				}
				if want := sort == nil && (what == "Distributed" || x == ro && what != "grouped view"); loose != want {
					t.Errorf("%s %s %s: says that rows may repeat: %v", what, by, who, loose)
				}
				if !loose && len(seen) != cursorRows {
					t.Errorf("%s %s %s: the pages hold %d of %d rows", what, by, who, len(seen), cursorRows)
				}
			}
		}
	}
	if res, err := ro.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: names["Log"]}, Limit: 2 * cursorRows}); err != nil || res.Unordered {
		t.Errorf("a table that fits on one page: %v %v", res.Unordered, err)
	}
}
