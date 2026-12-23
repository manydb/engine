package export

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"manydb/internal/db"
)

// streamer reads its rows in one go; Rows must not be asked.
type streamer struct {
	pager
	key   bool
	fail  error // after the first batch
	sort  []db.Sort
	batch int
}

func (s *streamer) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	return []db.Column{{Name: "id", PK: s.key}}, nil
}

func (s *streamer) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	s.sort = q.Sort
	if s.batch == 0 {
		return db.ErrNoStream
	}
	for at := 0; at == 0 || at < s.n; at += s.batch {
		if at > 0 && s.fail != nil {
			return s.fail
		}
		r, _ := s.pager.Rows(ctx, db.RowQuery{Offset: at, Limit: s.batch})
		if s.calls--; each(r) != nil {
			return errors.New("each failed")
		}
	}
	return nil
}

func TestTableInOneRead(t *testing.T) {
	run := func(s *streamer) (string, int64, error) {
		var b bytes.Buffer
		var last int64
		err := Table(context.Background(), s, db.ObjRef{Name: "t"}, db.FilterSet{}, Options{Format: "csv"}, &b, func(n int64) { last = n })
		return b.String(), last, err
	}
	s := &streamer{pager: pager{n: 2500}, batch: db.StreamBatch}
	if out, last, err := run(s); err != nil || last != 2500 || strings.Count(out, "\n") != 2501 || s.calls != 0 || len(s.sort) != 0 {
		t.Errorf("without a key: err=%v last=%d pages=%d sort=%v", err, last, s.calls, s.sort)
	}
	s = &streamer{pager: pager{n: 5}, batch: db.StreamBatch, key: true}
	if _, _, err := run(s); err != nil || len(s.sort) != 1 {
		t.Errorf("with a key: err=%v sort=%v", err, s.sort)
	}
	s = &streamer{batch: db.StreamBatch}
	if out, _, err := run(s); err != nil || out != "id\n" {
		t.Errorf("an empty table has its header: %q %v", out, err)
	}
	cut := errors.New("server closed the connection")
	s = &streamer{pager: pager{n: 2500}, batch: db.StreamBatch, fail: cut}
	if _, _, err := run(s); !errors.Is(err, cut) || s.calls != 0 {
		t.Errorf("a read that ends early is an error, and not gone on with in pages: %v, %d pages", err, s.calls)
	}
	s = &streamer{pager: pager{n: 2500}}
	if out, _, err := run(s); err != nil || strings.Count(out, "\n") != 2501 || s.calls != 3 {
		t.Errorf("a table that cannot be read in one go is paged: %v, %d pages", err, s.calls)
	}
}
