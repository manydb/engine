package clickhouse

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// #1073: a time that was read and goes into another row (data diff, a duplicated row) lost its fraction, and one before 1970 or
// after 2106 became another date.
func TestCopiedTimes(t *testing.T) {
	s, ctx := open(t), context.Background()
	name := tmpTable(t, s, "id Int64, a DateTime64(3), b DateTime64(9, 'America/New_York'), c Nullable(DateTime64(6)), d DateTime, e DateTime('Asia/Tokyo'), f Date32, txt String")
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	run("INSERT INTO " + name + ` VALUES (1, '2026-03-08 02:30:00.123', '2026-01-08 02:30:00.123456789', '2026-03-08 02:30:00.000001', '2026-03-08 02:30:01', '2026-03-08 02:30:01', '2026-03-08', ''),
		(2, '1900-01-01 00:00:00.001', '1969-12-31 18:59:59.5', '2299-12-30 23:59:59.999999', '1970-01-01 00:00:00', '2106-02-07 15:28:15', '1900-01-01', ''), (3, '2299-12-30 23:59:59.999', '1970-01-01 00:00:00', NULL, '2106-02-07 06:28:15', '1970-01-01 09:00:00', '2299-12-31', '')`)
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "id"}}})
	if err != nil {
		t.Fatal(err)
	}
	var changes []db.Change
	for _, r := range res.Rows {
		c := db.Change{Kind: db.Insert, ObjRef: ref}
		for i, col := range res.Columns {
			c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: r[i]})
		}
		c.Set[0].Val = r[0].(int64) + 10
		changes = append(changes, c)
	}
	// into columns of another zone, precision and type: the same moment, and as text what the grid shows
	r := res.Rows[0]
	changes = append(changes, db.Change{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: int64(20)}, {Col: "a", Val: r[2]}, {Col: "b", Val: r[1]}, {Col: "d", Val: r[5]}, {Col: "e", Val: r[1]}, {Col: "f", Val: r[1]}, {Col: "txt", Val: r[1]}}})
	st, err := s.Plan(changes)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatal(err)
	}
	const cols = "toString(a), toString(b), toString(c), toString(d), toString(e), toString(f), txt"
	want, got := run("SELECT "+cols+" FROM "+name+" WHERE id < 10 ORDER BY id"), run("SELECT "+cols+" FROM "+name+" WHERE id BETWEEN 10 AND 19 ORDER BY id")
	if fmt.Sprint(got.Rows) != fmt.Sprint(want.Rows) {
		t.Errorf("copied\n%v\nwant\n%v", got.Rows, want.Rows)
	}
	if got := fmt.Sprint(run("SELECT " + cols + " FROM " + name + " WHERE id = 20").Rows[0]); got != "[2026-01-08 07:30:00.123 2026-03-07 21:30:00.123000000 <nil> 2026-03-07 17:30:01 2026-03-08 11:30:00 2026-03-08 2026-03-08 02:30:00.123]" {
		t.Errorf("into other columns: %s", got)
	}
}
