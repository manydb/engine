package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// #885: CockroachDB refuses a read of the catalog with 40001 while another session changes the schema. It is sent again; a
// statement of the user's is not, and nothing is on PostgreSQL.
func TestCatalogReadIsSentAgain(t *testing.T) {
	const q = "SELECT relname FROM pg_class"
	for _, c := range []struct {
		name        string
		crdb        bool
		refuse, ran int
		want        string
	}{
		{"once", true, 1, 2, ""}, {"for good", true, 99, 5, "another session is changing the schema"}, {"postgres", false, 1, 1, "40001"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, s := newFakeServer(t)
			s.crdb = c.crdb
			left := c.refuse
			f.mu.Lock()
			f.ran, f.no = nil, func(stmt string) string {
				if stmt != q || left == 0 {
					return ""
				}
				left--
				return "40001"
			}
			f.mu.Unlock()
			err := s.query(context.Background(), q, nil, func(pgx.Rows) error { return nil })
			if (err == nil) != (c.want == "") || err != nil && (!strings.Contains(err.Error(), c.want) || !isRetry(err)) {
				t.Errorf("error %v, want %q", err, c.want)
			}
			if n := strings.Count(f.statements(), q); n != c.ran {
				t.Errorf("sent %d times, want %d", n, c.ran)
			}
		})
	}
	f, s := newFakeServer(t)
	s.crdb = true
	f.mu.Lock()
	f.ran, f.no = nil, func(string) string { return "40001" }
	f.mu.Unlock()
	if _, err := s.Exec(context.Background(), q, 0); err == nil {
		t.Error("no error")
	}
	if n := strings.Count(f.statements(), q); n != 1 {
		t.Errorf("the user's statement was sent %d times", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond) // a cancelled read does not wait
	defer cancel()
	if start := time.Now(); s.query(ctx, q, nil, func(pgx.Rows) error { return nil }) == nil || time.Since(start) > 5*time.Second {
		t.Error("the read went on")
	}
}
