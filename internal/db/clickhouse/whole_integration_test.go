package clickhouse

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// #616: a killed query either breaks off or ends with every row; it never ends early like a whole result.
func TestKilledResultIsNotWhole(t *testing.T) {
	s := open(t).(*session)
	ctx := context.Background()
	n := parts(t, s, "MergeTree ORDER BY id")
	caught, whole := 0, 0
	tries := kills()
	for i := range tries {
		mark := fmt.Sprintf("killed_%s_%d", n, i)
		res, cur, err := db.ExecCursor(ctx, s, "SELECT id, pad /* "+mark+" */ FROM "+n, 100)
		if noRoom(err) { // others use the server too
			time.Sleep(time.Second)
			continue
		} else if err != nil || cur == nil {
			t.Fatal(err)
		}
		s.rows(ctx, "KILL QUERY WHERE query LIKE 'SELECT id, pad /* "+mark+" */%' ASYNC") // its own answer may be EOF
		time.Sleep(time.Duration(i%7) * time.Millisecond)
		got := len(res.Rows)
		for {
			page, err := cur.Next(ctx, 20000)
			if err != nil {
				if strings.Contains(err.Error(), "not complete") {
					caught++
				}
				break
			}
			got += len(page.Rows)
			if !page.Truncated {
				if whole++; got != 100000 {
					t.Fatalf("a killed query ended like a whole result with %d rows", got)
				}
				break
			}
		}
		cur.Close()
	}
	t.Logf("%d of %d ended early without an error of the server's, %d were whole", caught, tries, whole)
}

// kills is how often to try: about one killed query in twenty ends early without an error of the server's.
func kills() int {
	if n, err := strconv.Atoi(os.Getenv("MANYDB_KILLS")); err == nil {
		return n
	}
	return 60
}

// The same for an export, which reads the whole table in one go.
func TestKilledExportIsNotWhole(t *testing.T) {
	s := open(t).(*session)
	ctx := context.Background()
	n := parts(t, s, "MergeTree ORDER BY id")
	caught, tries := 0, kills()
	for i := range tries {
		got := 0
		err := s.StreamRows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: n, Kind: db.KindTable}}, func(res *db.Result) error {
			if got == 0 {
				s.rows(ctx, "KILL QUERY WHERE query LIKE 'SELECT * FROM `"+n+"`%' ASYNC")
				time.Sleep(time.Duration(i%7) * time.Millisecond)
			}
			got += len(res.Rows)
			return nil
		})
		if err == nil && got != 100000 {
			t.Fatalf("a killed export ended like a whole one with %d rows", got)
		}
		if err != nil && strings.Contains(err.Error(), "not complete") {
			caught++
		}
	}
	t.Logf("%d of %d ended early without an error of the server's", caught, tries)
}

// The count of the server's that starts the look into its log can be too high: a whole result stays one.
func TestWholeResults(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := padded(t, s, "MergeTree ORDER BY id", 10)
	for _, v := range []string{"SELECT DISTINCT id % 7 AS id FROM " + n + " ORDER BY id", "SELECT id FROM " + n + " LIMIT 10"} {
		if _, err := s.Exec(ctx, "CREATE OR REPLACE VIEW "+n+"_v AS "+v, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Exec(ctx, "DROP VIEW IF EXISTS "+n+"_v", 0) })
		want := 7
		if strings.Contains(v, "LIMIT") {
			want = 10
		}
		for _, q := range []string{"SELECT * FROM V", "SELECT * FROM V ORDER BY id", "SELECT * FROM V LIMIT 500"} {
			if res, err := s.Exec(ctx, strings.ReplaceAll(q, "V", n+"_v"), 0); err != nil || len(res.Rows) != want {
				t.Errorf("%s over %s: %v", q, v, err)
			}
		}
		if res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: n + "_v", Kind: db.KindView}, Limit: 500}); err != nil || len(res.Rows) != want {
			t.Errorf("the grid of %s: %v", v, err)
		}
	}
	table := regexp.MustCompile(`\bT\b`)
	// The LIMIT after arrayJoin is as high as the table has rows: with 90000 ClickHouse 24.8 itself answers 45000 rows now and then.
	for q, want := range map[string]int{
		"SELECT * FROM T": 100000, "SELECT * FROM T LIMIT 10 OFFSET 99995": 5, "SELECT * FROM T OFFSET 99990": 10, "SELECT * FROM T LIMIT 99995, 10": 5, "SELECT * FROM T WHERE id < 0": 0,
		"SELECT DISTINCT pad FROM T ORDER BY pad": 1, "SELECT id FROM T WHERE id < 5 UNION DISTINCT SELECT id FROM T WHERE id < 7": 7, "SELECT id FROM T INTERSECT SELECT id FROM T WHERE id < 7": 7,
		"(SELECT id FROM T LIMIT 5) UNION ALL (SELECT id FROM T LIMIT 6)": 11, "SELECT id, arrayJoin(range(id % 2)) FROM T ORDER BY pad, id": 50000, "SELECT id, arrayJoin(range(id % 2)) FROM T ORDER BY pad, id LIMIT 100000": 50000,
		"SELECT id FROM T ORDER BY id LIMIT 1 BY id % 7 LIMIT 500": 7, "SELECT id FROM T SETTINGS limit = 7": 7, "SELECT 'no limit' FROM T WHERE id < 3": 3, "SELECT id % 7 k, count() FROM T GROUP BY k WITH TOTALS": 7,
		"SELECT id FROM T LIMIT 3 SETTINGS max_threads = 1": 3, "SELECT id FROM T WHERE id < 3 -- limit 1": 3, "SHOW TABLES": -1, "EXPLAIN SELECT * FROM T": -1, "DESCRIBE TABLE T": 3,
	} {
		var res *db.Result
		err := inRoom(func() (err error) { res, err = s.Exec(ctx, table.ReplaceAllString(q, n), 0); return err })
		if err != nil || want >= 0 && len(res.Rows) != want {
			t.Errorf("%s: %v", q, err)
		}
	}
}
