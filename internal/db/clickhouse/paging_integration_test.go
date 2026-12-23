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
func readonlyUser(t *testing.T, s db.Session) db.Session {
	t.Helper()
	ctx := context.Background()
	u := tmpName()
	for _, q := range []string{"CREATE USER " + u + " IDENTIFIED BY 'x' SETTINGS readonly = 1", "GRANT SELECT ON *.* TO " + u} {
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
