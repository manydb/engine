package sqlbase

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// steps is a Backend with a table of n rows, id = address, that notes how many rows it was asked for.
type steps struct {
	n, wideFrom, most int
	wide              string
	limits            []int
}

var walkRe = regexp.MustCompile(`(?s)(?:> \$?(\d+).*)?LIMIT (\d+)`)

func (b *steps) Query(ctx context.Context, text string, args []any, _ int) (*db.Result, error) {
	m := walkRe.FindStringSubmatch(text)
	limit, _ := strconv.Atoi(m[2])
	after := -1
	if m[1] != "" {
		after, _ = strconv.Atoi(m[1])
	}
	b.limits = append(b.limits, limit)
	if b.most > 0 && limit > b.most {
		return nil, ErrLongAnswer
	}
	res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: walkCol}, {Name: "id"}, {Name: "v"}}}
	for i := after + 1; i < b.n && len(res.Rows) < limit; i++ {
		v := "x"
		if b.wideFrom > 0 && i >= b.wideFrom {
			v = b.wide
		}
		res.Rows = append(res.Rows, []any{int64(i), int64(i), v})
	}
	return res, nil
}
func (b *steps) Run(context.Context, []db.Statement, bool) (int, error) { return 0, nil }
func (b *steps) Ping(context.Context) error                             { return nil }
func (b *steps) Close() error                                           { return nil }

// #931: the steps of an export grow where the engine says so, and every row is handed out once, in pages of StreamBatch.
func TestWalkSteps(t *testing.T) {
	d, _ := db.DialectFor("duckdb")
	stop := errors.New("stop")
	for _, c := range []struct {
		name    string
		b       steps
		rows    int
		stopAt  int
		want    []int
		wantErr error
	}{
		{name: "one step for each page", b: steps{n: 3500}, want: []int{1000, 1000, 1000, 1000}},
		{name: "growing", b: steps{n: 200_000}, rows: 50_000, want: []int{1000, 4000, 16000, 50000, 50000, 50000, 50000}},
		{name: "an even end", b: steps{n: 5000}, rows: 50_000, want: []int{1000, 4000, 16000}},
		{name: "empty", b: steps{}, rows: 50_000, want: []int{1000}},
		{name: "smaller when the rows get wide", b: steps{n: 8000, wideFrom: 1500, wide: strings.Repeat("w", 8<<10)}, rows: 50_000, want: []int{1000, 4000, 1000, 1000, 1000, 1000}},
		{name: "too long an answer", b: steps{n: 8000, most: 4000}, rows: 50_000, want: []int{1000, 4000, 16000, 1000, 1000, 1000, 1000}},
		{name: "the reader stops", b: steps{n: 8000}, rows: 50_000, stopAt: 2, want: []int{1000, 4000}, wantErr: stop},
	} {
		s := New(&Engine{Dialect: d, Caps: db.Capabilities{Dialect: "duckdb"}, WalkBy: func(context.Context, *Session, db.ObjRef) string { return "rowid" }, WalkRows: c.rows}, config.Connection{}, &c.b, "", "", "")
		next, pages := 0, 0
		err := s.StreamRows(context.Background(), db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, func(res *db.Result) error {
			if len(res.Rows) > db.StreamBatch || len(res.Columns) != 2 {
				t.Fatalf("%s: a page of %d rows and %d columns", c.name, len(res.Rows), len(res.Columns))
			}
			for _, r := range res.Rows {
				if r[0] != int64(next) {
					t.Fatalf("%s: row %v in place of %d", c.name, r[0], next)
				}
				next++
			}
			if pages++; pages == c.stopAt {
				return stop
			}
			return nil
		})
		if !errors.Is(err, c.wantErr) || c.wantErr == nil && (err != nil || next != c.b.n) || pages == 0 {
			t.Errorf("%s: %d rows in %d pages, %v", c.name, next, pages, err)
		}
		if !slices.Equal(c.b.limits, c.want) {
			t.Errorf("%s: read %v, want %v", c.name, c.b.limits, c.want)
		}
	}
}
