package mongo

import (
	"context"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
	"manydb/internal/export"
)

func fillDocs(t *testing.T, s *session, ctx context.Context, n int) db.ObjRef {
	t.Helper()
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	dec, _ := bson.ParseDecimal128("12345.6789")
	for from := 0; from < n; from += 10000 {
		var docs []any
		for i := from; i < min(from+10000, n); i++ {
			d := bson.D{{Key: "_id", Value: i}, {Key: "s", Value: "=a,\"b\"\n" + strconv.Itoa(i)}, {Key: "l", Value: int64(math.MaxInt64) - int64(i)}, {Key: "f", Value: float64(i) / 7}, {Key: "dec", Value: dec}, {Key: "b", Value: i%2 == 0},
				{Key: "at", Value: time.UnixMilli(int64(i) * 86400123)}, {Key: "oid", Value: bson.ObjectID{1, 2, byte(i)}}, {Key: "bin", Value: bson.Binary{Data: []byte{0, 255, byte(i), byte(i >> 8)}}}, {Key: "o", Value: bson.D{{Key: "k", Value: i}, {Key: "a", Value: bson.A{1, nil, "x"}}}},
				{Key: "re", Value: bson.Regex{Pattern: "^a", Options: "i"}}, {Key: "ts", Value: bson.Timestamp{T: uint32(i), I: 1}}, {Key: "g", Value: i % 5}, {Key: "a.b", Value: -i}}
			if i%3 == 0 {
				d = append(d, bson.E{Key: "null", Value: nil})
			}
			if i > 1700 { // after the sample and the first batch
				d = append(d, bson.E{Key: "late", Value: "secret"})
			}
			docs = append(docs, d)
		}
		if _, err := c.InsertMany(ctx, docs); err != nil {
			t.Fatal(err)
		}
	}
	return db.ObjRef{Name: name, Kind: db.KindTable}
}

func TestIntegrationStreamRows(t *testing.T) {
	s, ctx := open(t)
	const n = 2500
	ref := fillDocs(t, s, ctx, n)
	read := func(q db.RowQuery) (ids []int, batches []int) {
		t.Helper()
		if err := db.StreamRows(ctx, s, q, func(r *db.Result) error {
			batches = append(batches, len(r.Rows))
			at := col(r, "_id")
			for _, row := range r.Rows {
				id, _ := strconv.Atoi(db.FormatValue(row[at]))
				ids = append(ids, id)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	some := db.FilterSet{Filters: []db.Filter{{Column: "g", Op: "=", Value: "3", Enabled: true}}}
	for _, c := range []struct {
		q              db.RowQuery
		n, batches     int
		first, seconds int
	}{
		{db.RowQuery{Limit: 5, Offset: 5, Sort: []db.Sort{{Column: "_id"}}}, n, 3, 0, 1},
		{db.RowQuery{Sort: []db.Sort{{Column: "f", Desc: true}}, Filters: some, Columns: []string{"_id", "g"}}, n / 5, 1, 2498, 2493},
		{db.RowQuery{Sort: []db.Sort{{Column: "a.b"}}}, n, 3, 2499, 2498},
	} {
		c.q.ObjRef = ref
		if ids, batches := read(c.q); len(ids) != c.n || len(batches) != c.batches || ids[0] != c.first || ids[1] != c.seconds {
			t.Errorf("%+v: %d documents in batches %v", c.q, len(ids), batches)
		}
	}
	if ids, batches := read(db.RowQuery{ObjRef: db.ObjRef{Name: ref.Name + "_none"}}); len(ids) != 0 || len(batches) != 1 {
		t.Errorf("an empty collection: batches %v", batches)
	}

	full, calls := errors.New("disk full"), 0
	if err := s.StreamRows(ctx, db.RowQuery{ObjRef: ref}, func(*db.Result) error { calls++; return full }); !errors.Is(err, full) || calls != 1 {
		t.Errorf("%v after %d batches", err, calls)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows := 0
	if err := s.StreamRows(cctx, db.RowQuery{ObjRef: ref}, func(r *db.Result) error { rows += len(r.Rows); cancel(); return nil }); !errors.Is(err, context.Canceled) || rows != db.StreamBatch {
		t.Errorf("cancelled: %v after %d documents", err, rows)
	}
	// an error of the server in the middle
	f := db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Value: `{"$expr": {"$gte": [{"$divide": [1, {"$subtract": ["$_id", 2400]}]}, -5]}}`, Enabled: true}}}
	if err := s.StreamRows(ctx, db.RowQuery{ObjRef: ref, Filters: f, Sort: []db.Sort{{Column: "_id"}}}, func(*db.Result) error { return nil }); err == nil || !strings.Contains(err.Error(), "divide") {
		t.Errorf("a read that failed: %v", err)
	}
}

// One read writes the file that pages wrote, with a value of every type and a field that comes late.
func TestIntegrationExportOneReadLikePages(t *testing.T) {
	s, ctx := open(t)
	size := 2500
	if v, _ := strconv.Atoi(os.Getenv("MANYDB_TEST_STREAM_ROWS")); v > 0 { // for a look at the time a big collection takes
		size = v
	}
	ref := fillDocs(t, s, ctx, size)
	some := db.FilterSet{Filters: []db.Filter{{Column: "g", Op: "=", Value: "3", Enabled: true}}}
	for _, c := range []struct {
		o  export.Options
		fs db.FilterSet
	}{{export.Options{Format: "csv"}, db.FilterSet{}}, {export.Options{Format: "json"}, db.FilterSet{}}, {export.Options{Format: "sql"}, db.FilterSet{}}, {export.Options{Format: "json", Columns: []string{"o", "s"}}, some}} {
		c.o.Dialect = s.Caps().Dialect
		var files [2]string
		for i, x := range []db.Session{s, struct{ db.Session }{s}} {
			var b strings.Builder
			start := time.Now()
			if err := export.Table(ctx, x, ref, c.fs, c.o, &b, nil); err != nil {
				t.Fatal(c.o, err)
			}
			t.Logf("%s, %d columns, %s: %v", c.o.Format, len(c.o.Columns), []string{"one read", "pages"}[i], time.Since(start))
			files[i] = b.String()
		}
		if files[0] != files[1] || len(files[0]) < 1000 {
			t.Errorf("%v: one read writes another file than pages (%d and %d bytes)", c.o, len(files[0]), len(files[1]))
		}
		if n := strings.Count(files[0], "secret"); len(c.o.Columns) == 0 && n != size-1701 {
			t.Errorf("%s: the late field is in the file %d times, want %d", c.o.Format, n, size-1701)
		}
	}
}
