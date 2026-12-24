package mysql

import (
	"context"
	"reflect"
	"testing"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// #392: a FLOAT is shown as 1.1, not as the 64-bit number next to it, and a row keyed on one is still found.
func TestIntegrationFloatValues(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := tempTable(t, s) // values of six digits: the server's text protocol sends no more of a FLOAT
	exec(t, s, "CREATE TABLE "+name+" (f FLOAT NOT NULL, d DOUBLE, n INT, PRIMARY KEY (f))")
	exec(t, s, "INSERT INTO "+name+" VALUES (1.1, 1.1, 1), (1234.5, 1e300, 2), (-0.3, 0.1, 3)")
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	read := func() [][]any {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "n"}}, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows
	}
	rows := read()
	if rows[0][0] != 1.1 || rows[0][1] != 1.1 || rows[1][0] != 1234.5 || rows[2][0] != -0.3 {
		t.Errorf("shown as %v", rows)
	}
	var changes []db.Change
	for _, r := range rows {
		changes = append(changes, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "f", Val: r[0]}}, Set: []db.KeyVal{{Col: "n", Val: "7"}}})
	}
	st, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	for _, r := range read() {
		if r[2] != int64(7) {
			t.Errorf("the row was not found by its key: %v", r)
		}
	}
}

// #474: without bound values the server sends text, in which a FLOAT has six digits. Then 16777216 was shown as 16777200
// and no row had such a key.
func TestIntegrationFloatKeepsItsDigits(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+" (f FLOAT NOT NULL, n INT, PRIMARY KEY (f))")
	exec(t, s, "INSERT INTO "+name+" VALUES (16777216, 1), (0.12345678, 2), (1234567.8, 3), (1.1, 4), (3.4028234e38, 5)")
	want := []any{16777216.0, 0.12345678, 1234567.75, 1.1, 3.4028235e38}
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	check := func(how string, rows [][]any, err error) {
		t.Helper()
		if err != nil || len(rows) != len(want) {
			t.Fatalf("%s: %v %v", how, rows, err)
		}
		for i, r := range rows {
			if sqlbase.Short(float32(r[0].(float64))) != sqlbase.Short(float32(want[i].(float64))) {
				t.Errorf("%s: %v, want %v", how, r[0], want[i])
			}
		}
	}
	q := db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "n"}}, Limit: 10}
	r, err := s.Rows(ctx, q)
	check("table", r.Rows, err)
	rows := r.Rows
	q.Filters = db.FilterSet{Filters: []db.Filter{{Column: "n", Op: ">", Value: "0", Enabled: true}}}
	r, err = s.Rows(ctx, q)
	check("filtered", r.Rows, err)
	q.Filters = db.FilterSet{}
	var streamed [][]any
	err = s.StreamRows(ctx, q, func(r *db.Result) error { streamed = append(streamed, r.Rows...); return nil })
	check("export", streamed, err)
	r, err = s.Exec(ctx, "SELECT * FROM "+name+" ORDER BY n", 0)
	check("editor", r.Rows, err)
	r, cur, err := s.ExecCursor(ctx, "SELECT * FROM "+name+" ORDER BY n", 2)
	if err != nil {
		t.Fatal(err)
	}
	if cur != nil {
		more, err := cur.Next(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		cur.Close()
		check("editor, in pages", append(r.Rows, more.Rows...), nil)
	}
	pinned, err := s.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	r, err = pinned.Rows(ctx, q)
	check("pinned", r.Rows, err)

	var changes []db.Change
	for _, r := range rows {
		changes = append(changes, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "f", Val: r[0]}}, Set: []db.KeyVal{{Col: "n", Val: "7"}}})
	}
	st, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if r := exec(t, s, "SELECT COUNT(*) FROM "+name+" WHERE n = 7"); r.Rows[0][0] != int64(5) {
		t.Errorf("%v rows changed", r.Rows[0][0])
	}
	var open int
	if err := s.db().QueryRow("SELECT COUNT(*) FROM performance_schema.prepared_statements_instances WHERE SQL_TEXT LIKE ?", "%"+name+"%").Scan(&open); err == nil && open > 0 {
		t.Errorf("%d prepared statements left open", open)
	}
}

// A table with a FLOAT is read with a prepared statement. Every other type has to come out as it does from text.
func TestIntegrationPreparedReadsAlike(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+name+` (id INT PRIMARY KEY, ti TINYINT, tu TINYINT UNSIGNED, su SMALLINT UNSIGNED, mu MEDIUMINT UNSIGNED, iu INT UNSIGNED ZEROFILL, bi BIGINT, bu BIGINT UNSIGNED,
		b1 BIT(1), b9 BIT(9), dc DECIMAL(30,10), db DOUBLE, y YEAR, d DATE, dt DATETIME, d6 DATETIME(6), ts TIMESTAMP NULL, tm TIME, t3 TIME(3), c CHAR(5), v VARCHAR(20), tx TEXT, bn BINARY(4), bl BLOB,
		e ENUM('a','b'), st SET('x','y'), j JSON, g POINT)`)
	exec(t, s, "INSERT INTO "+name+` VALUES (1, -1, 200, 65535, 16777215, 4294967295, -9223372036854775808, 18446744073709551615, 1, 300, 12345678901234567890.0123456789, 1e300, 2024, '2024-02-29',
		'2024-01-02 03:04:05', '2024-01-02 03:04:05.000600', '2024-01-02 03:04:05', '-838:59:59', '01:02:03.450', 'é', '漢字', 'x''y', 'ab', x'00ff', 'b', 'x,y', '{"a": [1, 2.50]}', POINT(1, 2)),
		(2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0.1, NULL, NULL, '1000-01-01 00:00:00', '9999-12-31 23:59:59.999999', NULL, '00:00:00', '100:00:00', '', '', '', '', '', 'a', '', 'null', NULL),
		(3, 127, 5, 5, 5, 5, 5, 5, NULL, NULL, 0.5, -1.7976931348623157e308, 1901, '9999-12-31', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)
	text := "SELECT * FROM " + name + " ORDER BY id"
	plain, err := s.query(ctx, text, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := s.query(context.WithValue(ctx, exactKey{}, true), text, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain.Columns, prepared.Columns) {
		t.Errorf("columns\n%+v\n%+v", plain.Columns, prepared.Columns)
	}
	for i := range plain.Rows {
		for k, c := range plain.Columns {
			if a, b := plain.Rows[i][k], prepared.Rows[i][k]; !reflect.DeepEqual(a, b) {
				t.Errorf("row %d, %s %s: %T %v as text, %T %v prepared", i+1, c.Name, c.Type, a, a, b, b)
			}
		}
	}
}
