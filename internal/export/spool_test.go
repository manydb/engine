package export

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// docStore hands out its batches as a document store does: each has the columns known before it and those its documents bring.
type docStore struct {
	db.Session
	batches []*db.Result
	fail    error
}

func (s *docStore) Caps() db.Capabilities { return db.Capabilities{Dialect: "mongo"} }
func (s *docStore) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	return []db.Column{{Name: "_id", PK: true}}, nil
}
func (s *docStore) StreamRows(_ context.Context, _ db.RowQuery, each func(*db.Result) error) error {
	for _, b := range s.batches {
		if err := each(b); err != nil {
			return err
		}
	}
	return s.fail
}

// A field that only a later document has is a column of the file, whatever the format, and every value is written as it
// would be without the detour over the temporary file.
func TestLateFields(t *testing.T) {
	at := time.Date(2024, 1, 2, 3, 4, 5, 6000000, time.UTC)
	first := []any{int64(0), "", at, []byte{}, 1.5, false, uint64(1 << 63), json.Number("1e400"), nil}
	cols := []db.ResultColumn{{Name: "_id", Type: "int64"}, {Name: "s", Type: "string"}, {Name: "t", Type: "date"}, {Name: "b", Type: "binData"}, {Name: "f", Type: "double"}, {Name: "ok", Type: "bool"}, {Name: "u", Type: "long"}, {Name: "n", Type: "decimal"}, {Name: "none", Type: "null"}}
	store := func() *docStore {
		return &docStore{batches: []*db.Result{
			{Columns: cols, Rows: [][]any{first}, Docs: []string{`{"_id":0}`}},
			{Columns: []db.ResultColumn{{Name: "phone", Type: "string"}, {Name: "_id", Type: "int64"}}, Rows: [][]any{{"555", int64(1)}}, Docs: []string{`{"_id":1,"phone":"555"}`}},
		}}
	}
	whole := &db.Result{Columns: append(append([]db.ResultColumn{}, cols...), db.ResultColumn{Name: "phone", Type: "string"}), Rows: [][]any{append(append([]any{}, first...), nil), {int64(1), nil, nil, nil, nil, nil, nil, nil, nil, "555"}}, Docs: []string{`{"_id":0}`, `{"_id":1,"phone":"555"}`}}
	for _, format := range []Format{"csv", "json", "xlsx", "parquet"} {
		dir := t.TempDir()
		f, err := os.Create(filepath.Join(dir, "out"))
		if err != nil {
			t.Fatal(err)
		}
		if err := Table(context.Background(), store(), db.ObjRef{Name: "c"}, db.FilterSet{}, Options{Format: format, Dialect: "mongo"}, f, nil); err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		f.Close()
		got, _ := os.ReadFile(f.Name())
		if left, _ := os.ReadDir(dir); len(left) != 1 {
			t.Errorf("%s left %v behind", format, left)
		}
		if format == "json" {
			if want := "[\n  {\"_id\":0},\n  {\"_id\":1,\"phone\":\"555\"}\n]\n"; string(got) != want {
				t.Errorf("json: %s", got)
			}
			continue
		}
		var want bytes.Buffer
		if err := Write(&want, whole, Options{Format: format, Dialect: "mongo", Table: "c"}); err != nil {
			t.Fatal(err)
		}
		if format != "xlsx" && !bytes.Equal(got, want.Bytes()) { // a workbook has the time it was made in it
			t.Errorf("%s:\n%s\nwant\n%s", format, got, want.Bytes())
		}
	}
	var b strings.Builder
	if err := Table(context.Background(), store(), db.ObjRef{Name: "c"}, db.FilterSet{}, Options{Format: "csv", Dialect: "mongo", Columns: []string{"_id"}}, &b, nil); err != nil || b.String() != "_id\n0\n1\n" {
		t.Errorf("chosen columns: %q %v", b.String(), err)
	}
	empty, broken := &docStore{batches: []*db.Result{{Columns: cols[:2]}}}, store()
	b.Reset()
	if err := Table(context.Background(), empty, db.ObjRef{Name: "c"}, db.FilterSet{}, Options{Format: "csv", Dialect: "mongo"}, &b, nil); err != nil || b.String() != "_id,s\n" {
		t.Errorf("an empty collection: %q %v", b.String(), err)
	}
	broken.fail = errors.New("lost")
	if err := Table(context.Background(), broken, db.ObjRef{Name: "c"}, db.FilterSet{}, Options{Format: "csv", Dialect: "mongo"}, &b, nil); !errors.Is(err, broken.fail) {
		t.Errorf("a read that broke off: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	many := store()
	many.batches[0].Rows = make([][]any, 2*pageSize)
	for i := range many.batches[0].Rows {
		many.batches[0].Rows[i] = first
	}
	n := 0
	if err := Table(ctx, many, db.ObjRef{Name: "c"}, db.FilterSet{}, Options{Format: "csv", Dialect: "mongo"}, &b, func(int64) {
		if n++; n == 2 {
			cancel()
		}
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}
