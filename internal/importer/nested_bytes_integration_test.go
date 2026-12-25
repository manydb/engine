package importer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

// engine#1129: a text in an array, a map or a tuple of ClickHouse need not be UTF-8. It has its bytes after every trip: through a file of
// each format, in a copy of the row, and in the row itself when another cell is edited or one of these is typed over with itself.
// engine#1158: so has a text that the client could take for a parameter of a query.
func TestNestedTextKeepsBytes(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	ctx := context.Background()
	d, err := db.Lookup(config.ClickHouse)
	if err != nil {
		t.Fatal(err)
	}
	conn := config.Connection{Driver: config.ClickHouse, Host: "127.0.0.1", Port: 59000, User: "manydb", Password: "manydb", Database: "manydb"}
	s, err := d.Open(ctx, conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const from, to = "qa8_f_nested_from", "qa8_f_nested_to"
	drop := func() {
		query(t, s, "DROP TABLE IF EXISTS "+from)
		query(t, s, "DROP TABLE IF EXISTS "+to)
	}
	drop()
	defer drop()
	const form = " (id Int64, a Array(String), m Map(String, String), t Tuple(a String, B Array(Nullable(String))), l Array(Tuple(x FixedString(3), n UInt64)), s String) ENGINE = MergeTree ORDER BY id"
	query(t, s, "CREATE TABLE "+from+form)
	query(t, s, "CREATE TABLE "+to+form)
	query(t, s, "INSERT INTO "+from+` SELECT 1, ['é', 'it''s {a:b}'], map('k', 'v', 'b', '"'), ('x', ['y', NULL]), [('abc', 18446744073709551615)], 'old'
		UNION ALL SELECT 2, ['a', unhex('61ff62'), '\\x00ff', '\\x61ff62', '', '{a:b}'], map('k', unhex('ff'), unhex('fe'), '\\x00ff', 'z', ''), (unhex('61ff62'), [unhex('ff'), NULL, '\\x00ff', '']), [(unhex('61ff62'), 1)], 'old'
		UNION ALL SELECT 3, ['\\x00ff'], map('\\x00ff', '\\x00ff'), ('\\x00ff', ['\\x00ff']), [], 'old'
		UNION ALL SELECT 4, [], map(), ('', []), [], ''
		UNION ALL SELECT 5, ['{a:b}'], map('k', '{a:b}', '{c:d}', 'it''s \\\\{e:f} \\? \\\\? ? $1 @x', '{', ':}'), ('{a:b}', ['{a:b}']), [], 'old'`)
	const hexes = ` arrayMap(x -> hex(x), a), arrayMap(x -> hex(x), mapKeys(mapSort(m))), arrayMap(x -> hex(x), mapValues(mapSort(m))), hex(t.a), arrayMap(x -> hex(x), t.B), arrayMap(x -> (hex(x.1), x.2), l), hex(s) FROM `
	hexOf := func(table, where string) string {
		var out []string
		for _, r := range query(t, s, "SELECT toString(tuple(id)),"+hexes+table+where+" ORDER BY id").Rows {
			out = append(out, fmt.Sprint(r...))
		}
		return strings.Join(out, "\n")
	}
	want := hexOf(from, "")
	if strings.Count(want, "61FF62") != 3 {
		t.Fatalf("the rows are not what this test is about: %s", want)
	}
	res := query(t, s, "SELECT * FROM "+from+" ORDER BY id")
	for i, cell := range []string{`["a","\u005c\u007861ff62","\\x00ff","\\x61ff62","","{a:b}"]`, `{"k":"\u005c\u0078ff","z":"","\u005c\u0078fe":"\\x00ff"}`,
		`{"B":["\u005c\u0078ff",null,"\\x00ff",""],"a":"\u005c\u007861ff62"}`, `[{"n":1,"x":"\u005c\u007861ff62"}]`} {
		if res.Rows[1][i+1] != cell {
			t.Errorf("the cell is %v, want %s", res.Rows[1][i+1], cell)
		}
	}

	for _, format := range []export.Format{"csv", "json", "parquet", "sql", "xlsx"} {
		var file bytes.Buffer
		var notes []string
		o := export.Options{Format: format, Dialect: s.Caps().Lexer(), Note: func(n string) { notes = append(notes, n) }}
		if format == "sql" {
			o.Table = to
		}
		if err := export.Table(ctx, s, db.ObjRef{Name: from, Kind: db.KindTable}, db.FilterSet{}, o, &file, nil); err != nil {
			t.Errorf("%s: %v", format, err)
			continue
		}
		note := `Written as \x and hex digits, because the text is not UTF-8: a (1 value), m (1 value), t (1 value), l (1 value)`
		if format == "sql" {
			note = ""
		} else if format != "parquet" && format != "xlsx" && (!utf8.Valid(file.Bytes()) || strings.Contains(file.String(), "\uFFFD")) {
			t.Errorf("%s: the file does not hold the bytes: %s", format, file.String())
		}
		if strings.Join(notes, "|") != note {
			t.Errorf("%s: notes %q", format, notes)
		}
		if format == "xlsx" { // no import
			continue
		}
		text := file.String()
		query(t, s, "TRUNCATE TABLE "+to)
		if format == "sql" {
			text = strings.ReplaceAll(text, from, to)
		}
		if err := Run(ctx, s, strings.NewReader(text), Options{Source: Source(format), Header: true, Table: db.ObjRef{Name: to, Kind: db.KindTable}, Driver: config.ClickHouse}, nil); err != nil {
			t.Errorf("%s: %v\n%.2000s", format, err, text)
			continue
		}
		if got := hexOf(to, ""); got != want {
			t.Errorf("%s\n got %s\nwant %s", format, got, want)
		}
	}

	ref := db.ObjRef{Name: to, Kind: db.KindTable}
	apply := func(c db.Change) {
		t.Helper()
		c.ObjRef = ref
		st, err := s.Plan([]db.Change{c})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Error(err)
		}
	}
	query(t, s, "TRUNCATE TABLE "+to)
	query(t, s, "INSERT INTO "+to+" SELECT * FROM "+from)
	for _, r := range query(t, s, "SELECT * FROM "+to+" ORDER BY id").Rows {
		var row []db.KeyVal
		for i, c := range res.Columns {
			row = append(row, db.KeyVal{Col: c.Name, Val: r[i]})
		}
		apply(db.Change{Kind: db.Update, Key: row, Set: append(slices.Clone(row[1:5]), db.KeyVal{Col: "s", Val: "new"})})
		row[5].Val = "new"
		dup := slices.Clone(row)
		dup[0].Val = r[0].(int64) + 10
		apply(db.Change{Kind: db.Insert, Set: dup})
		apply(db.Change{Kind: db.Update, Key: row, Set: []db.KeyVal{{Col: "s", Val: r[5]}}})
		row[5].Val = "new"
		row[0].Val = dup[0].Val
		apply(db.Change{Kind: db.Update, Key: row, Set: []db.KeyVal{{Col: "s", Val: r[5]}}})
	}
	if got := hexOf(to, " WHERE id < 10"); got != want {
		t.Errorf("after the edits\n got %s\nwant %s", got, want)
	}
	query(t, s, "TRUNCATE TABLE "+from)
	query(t, s, "INSERT INTO "+from+" SELECT * REPLACE (id - 10 AS id) FROM "+to+" WHERE id > 10")
	if got := hexOf(from, ""); got != want {
		t.Errorf("the copies\n got %s\nwant %s", got, want)
	}

	for i, c := range res.Columns[1:5] { // the row is found by what its cell shows
		f := db.FilterSet{Filters: []db.Filter{{Column: c.Name, Op: "=", Value: db.FormatValue(res.Rows[1][i+1]), Enabled: true}}}
		found, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: f, Limit: 10})
		if err != nil || len(found.Rows) != 2 {
			t.Errorf("filter on %s: %+v %v", c.Name, found, err)
		}
	}
	del := []db.KeyVal{}
	for i, c := range res.Columns {
		del = append(del, db.KeyVal{Col: c.Name, Val: res.Rows[1][i]})
	}
	apply(db.Change{Kind: db.Delete, Key: del})
	if n := query(t, s, "SELECT count() FROM "+to+" WHERE id = 2").Rows[0][0]; fmt.Sprint(n) != "0" {
		t.Errorf("the row is still there")
	}
}
