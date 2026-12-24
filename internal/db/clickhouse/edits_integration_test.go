package clickhouse

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// editFirst reads the only row of a table and plans an update of it, as the grids do: keyed on every value shown.
func editFirst(t *testing.T, s db.Session, table string, set ...db.KeyVal) error {
	t.Helper()
	ref := db.ObjRef{Name: table, Kind: db.KindTable}
	res, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref, Limit: 1})
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	var key []db.KeyVal
	for i, c := range res.Columns {
		key = append(key, db.KeyVal{Col: c.Name, Val: res.Rows[0][i]})
	}
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: key, Set: set}})
	if err != nil {
		t.Fatal(err)
	}
	return s.Apply(context.Background(), st)
}

// A row is matched on every value it shows, so each type has to compare equal to itself.
func TestEditRowOfEveryType(t *testing.T) {
	s := open(t)
	for typ, v := range map[string]string{
		"DateTime64(3, 'Asia/Tokyo')": "'2024-05-06 07:08:09.123'", "DateTime64(9)": "'2024-05-06 07:08:09.123456789'", "Nullable(DateTime64(6))": "'2024-05-06 07:08:09.123456'",
		"DateTime": "'2024-05-06 07:08:09'", "Date": "'2024-02-29'", "Date32": "'1925-01-01'", "Float32": "0.1", "Float64": "nan", "Nullable(Float64)": "0.1", "Decimal(76, 20)": "1.5", "Int256": "-5",
		"Array(String)": `['a\'b', 'c"d\\', '<x>']`, "Array(UInt8)": "[1, 2]", "Array(DateTime)": "['2024-05-06 07:08:09']", "Array(Date)": "['2024-05-06']", "Array(Decimal(10, 2))": "[1.10]",
		"Map(String, UInt64)": "map('k', 18446744073709551615, 'a', 2)", "Map(UInt8, String)": "map(1, 'x')", "Tuple(b UInt64, a String)": "(1, 'z')", "Array(Tuple(UInt8, String))": "[(1, 'z')]", "Point": "(1.5, 2.5)",
	} {
		n := tmpTable(t, s, "id UInt32, c "+typ+", s String")
		if _, err := s.Exec(context.Background(), "INSERT INTO "+n+" SELECT 1, "+v+", 'old'", 0); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if err := editFirst(t, s, n, db.KeyVal{Col: "s", Val: "new"}); err != nil {
			t.Errorf("%s: %v", typ, err)
			continue
		}
		if res, err := s.Exec(context.Background(), "SELECT s FROM "+n, 0); err != nil || res.Rows[0][0] != "new" {
			t.Errorf("%s: the save said it worked and the row still has %v (%v)", typ, res.Rows, err)
		}
	}
}

func TestEditContainerCellAsShown(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, a Array(String), m Map(String, UInt64), d Array(Decimal(10, 2))")
	if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, ['x'], map('k', 1), [1.5]", 0); err != nil {
		t.Fatal(err)
	}
	if err := editFirst(t, s, n, db.KeyVal{Col: "a", Val: `["x", "it's \\ \"y\""]`}, db.KeyVal{Col: "m", Val: `{"k":18446744073709551615}`}, db.KeyVal{Col: "d", Val: `["1.5","2.25"]`}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(ctx, "SELECT a, m, d FROM "+n, 0)
	if err != nil || res.Rows[0][0] != `["x","it's \\ \"y\""]` || res.Rows[0][1] != `{"k":18446744073709551615}` || res.Rows[0][2] != `["1.5","2.25"]` {
		t.Errorf("%v %v", res, err)
	}
}

func TestEditOfAMissingRowFails(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, s String")
	ref := db.ObjRef{Name: n, Kind: db.KindTable}
	st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: "1"}}},
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: uint64(5)}, {Col: "s", Val: "gone"}}, Set: []db.KeyVal{{Col: "s", Val: "x"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("a save that hits no row: %v", err)
	}
	if res, _ := s.Exec(ctx, "SELECT count() FROM "+n, 0); res.Rows[0][0] != uint64(0) {
		t.Errorf("%v rows, the batch was half applied", res.Rows[0][0])
	}
}

// A failed mutation stays on the server and fails every later one of its table.
func TestFailedEditDoesNotBlockTheTable(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, s String, n Int32")
	if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, 'zz', 0", 0); err != nil {
		t.Fatal(err)
	}
	if err := editFirst(t, s, n, db.KeyVal{Col: "n", Val: db.Expr("toInt32(s)")}); err == nil || !strings.Contains(err.Error(), "ended the failed mutation") {
		t.Fatalf("%v", err)
	}
	if err := editFirst(t, s, n, db.KeyVal{Col: "s", Val: "5"}); err != nil {
		t.Errorf("the next edit: %v", err)
	}
	if res, err := s.Exec(ctx, "SELECT s, n FROM "+n, 0); err != nil || res.Rows[0][0] != "5" || res.Rows[0][1] != int64(0) {
		t.Errorf("%v %v: the failed change came back", res.Rows, err)
	}
}

// A mutation goes on when nobody waits for it: a save that gave up must not read as one that did not happen.
func TestEditThatOutlivesItsDeadline(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, pad String")
	if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT number, repeat(toString(number), 20) FROM numbers(3000000)", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "OPTIMIZE TABLE "+n+" FINAL", 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: n, Kind: db.KindTable}
	key := []db.KeyVal{{Col: "id", Val: uint64(2)}, {Col: "pad", Val: strings.Repeat("2", 20)}}
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "pad", Val: "new"}}}})
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // give up once the server has the change
		for short.Err() == nil {
			if res, _ := s.Exec(ctx, "SELECT 1 FROM system.mutations WHERE table = '"+n+"'", 0); res != nil && len(res.Rows) == 1 {
				cancel()
			}
		}
	}()
	err = s.Apply(short, st)
	if err == nil {
		t.Skip("the server was faster")
	}
	if !strings.Contains(err.Error(), "will apply it") || !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	for range 100 {
		if res, _ := s.Exec(ctx, "SELECT pad FROM "+n+" WHERE id = 2", 0); res != nil && res.Rows[0][0] == "new" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Error("the message promised a change that did not come")
}

// #392: a Date is shown without a time, and what is shown finds the row, is edited, copied into a new row and exported.
func TestDateAsShown(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, d Date, e Nullable(Date32), l LowCardinality(String), a Array(Date)")
	if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, '2024-02-29', '1925-01-01', 'x', ['2024-02-29']", 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: n, Kind: db.KindTable}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	row := res.Rows[0]
	if d, e := db.FormatValue(row[1]), db.FormatValue(row[2]); d != "2024-02-29" || e != "1925-01-01" {
		t.Errorf("shown as %s and %s", d, e)
	}
	for i, col := range []string{"d", "e"} {
		for _, op := range []string{"=", "IN", "Contains"} {
			r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: db.FormatValue(row[i+1]), Enabled: true}}}})
			if err != nil || len(r.Rows) != 1 {
				t.Errorf("%s %s: %+v %v", col, op, r, err)
			}
		}
	}
	st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: 2}, {Col: "d", Val: row[1]}, {Col: "e", Val: row[2]}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("a copy of the row: %v", err)
	}
	if r, err := s.Exec(ctx, "SELECT count() FROM "+n+" WHERE d = '2024-02-29' AND e = '1925-01-01'", 0); err != nil || r.Rows[0][0] != uint64(2) {
		t.Errorf("%+v %v", r, err)
	}
}
