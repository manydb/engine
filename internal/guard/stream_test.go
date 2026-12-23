package guard

import (
	"context"
	"errors"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

type streamStub struct{ *stub }

func (s streamStub) StreamRows(_ context.Context, _ db.RowQuery, each func(*db.Result) error) error {
	for range 2 {
		if err := each(s.clone()); err != nil {
			return err
		}
	}
	return s.err
}

func TestStreamRowsIsMasked(t *testing.T) {
	st := pgStub()
	st.res = people()
	conn := config.Connection{Name: "c", ReadOnly: true, Mask: []string{"email", "users.api_token"}}
	s, err := Wrap(streamStub{st}, conn, Options{})
	if err != nil {
		t.Fatal(err)
	}
	q := db.RowQuery{ObjRef: db.ObjRef{Name: "users"}}
	n := 0
	if err := db.StreamRows(ctx, s, q, func(r *db.Result) error {
		n++
		if r.Rows[0][1] != Masked || r.Rows[0][3] != Masked || r.Rows[0][2] != "Ann" {
			t.Errorf("batch %d: %v", n, r.Rows[0])
		}
		return nil
	}); err != nil || n != 2 {
		t.Errorf("%d batches, %v", n, err)
	}
	q.Filters.Filters = []db.Filter{{Column: db.RawColumn, Value: "dblink_exec('x','DROP TABLE t') IS NULL", Enabled: true}}
	if err := db.StreamRows(ctx, s, q, func(*db.Result) error { return nil }); err == nil {
		t.Error("a filter that writes was sent")
	}
	if s, err = Wrap(pgStub(), conn, Options{}); err != nil {
		t.Fatal(err)
	}
	if err := db.StreamRows(ctx, s, db.RowQuery{}, nil); !errors.Is(err, db.ErrNoStream) {
		t.Errorf("a driver without it: %v", err)
	}
}
