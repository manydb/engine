package importer

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/export"
)

// A SQLite column takes any value in any row. The file holds the bytes of each, says what they were, and the import gives
// the rows back.
func TestParquetMixedColumn(t *testing.T) {
	d, err := db.Lookup(config.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ctx, dir := context.Background(), t.TempDir()
	s, err := d.Open(ctx, config.Connection{Driver: config.SQLite, Database: filepath.Join(dir, "t.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const form = ` (id INTEGER PRIMARY KEY, b BLOB, bad TEXT, plain TEXT, bin BLOB, at DATETIME, ok BOOLEAN, j JSON)`
	const seen = `SELECT id, typeof(b), hex(b), typeof(bad), hex(bad), typeof(plain), hex(plain), typeof(bin), hex(bin), typeof(at), hex(at), typeof(ok), hex(ok), typeof(j), hex(j) FROM `
	rows := func(q string) (out []string) {
		for _, r := range query(t, s, q).Rows {
			out = append(out, fmt.Sprint(r...))
		}
		return out
	}
	for name, more := range map[string]string{
		"few":  "",
		"many": `INSERT INTO m (id, b) WITH RECURSIVE n (i) AS (SELECT 100 UNION ALL SELECT i + 1 FROM n WHERE i < 12000) SELECT i, CASE i % 4 WHEN 0 THEN 't' || i WHEN 1 THEN CAST('b' || i AS BLOB) WHEN 2 THEN i END FROM n`, // through the temporary file
	} {
		t.Run(name, func(t *testing.T) {
			for _, q := range []string{`DROP TABLE IF EXISTS m`, `DROP TABLE IF EXISTS copy`, `CREATE TABLE m` + form, `CREATE TABLE copy` + form,
				`INSERT INTO m VALUES (1, 'text', 'é', 'é', x'00ff', '2024-01-02 03:04:05', 1, '{"a":1}'), (2, '', '', '', x'', x'fe', x'ff', CAST(x'22ff22' AS TEXT)), (3, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`,
				`INSERT INTO m (id, b, bad) VALUES (4, x'74657874', CAST(x'61ff62' AS TEXT)), (5, x'00ff', 'x'), (6, CAST(x'61ff' AS TEXT), 'x'), (7, 5, 'x'), (8, 1.5, 'x'), (9, 2.0, 'x'), (10, '\x00ff', '\x00ff'), (11, '5', '5'), (12, x'', 'x')`,
				more} {
				if q != "" {
					query(t, s, q)
				}
			}
			file := filepath.Join(dir, name+".parquet")
			f, err := os.Create(file)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var notes []string
			o := export.Options{Format: "parquet", Dialect: s.Caps().Lexer(), Note: func(n string) { notes = append(notes, n) }}
			if err := export.Table(ctx, s, db.ObjRef{Name: "m", Kind: db.KindTable}, db.FilterSet{}, o, f, nil); err != nil {
				t.Fatal(err)
			}
			if len(notes) != 1 || !strings.HasSuffix(notes[0], ": b, bad, at, ok, j") {
				t.Errorf("notes %q", notes)
			}
			if err := Run(ctx, s, f, Options{Source: "parquet", Table: db.ObjRef{Name: "copy", Kind: db.KindTable}, Driver: config.SQLite}, nil); err != nil {
				t.Fatal(err)
			}
			want, got := rows(seen+"m ORDER BY id"), rows(seen+"copy ORDER BY id")
			if len(want) != len(got) {
				t.Fatalf("%d rows, want %d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("row %d\n got %s\nwant %s", i+1, got[i], want[i])
				}
			}
			if _, err := exec.LookPath("duckdb"); err != nil {
				return // a reader that is not ours
			}
			var types, hexes []string
			for _, c := range asDuckDB(t, file, "DESCRIBE SELECT * FROM FILE") {
				types = append(types, fmt.Sprint(c["column_type"]))
			}
			if !slices.Equal(types, []string{"BIGINT", "BLOB", "BLOB", "VARCHAR", "BLOB", "BLOB", "BLOB", "BLOB"}) {
				t.Errorf("types in the file: %v", types)
			}
			for _, r := range asDuckDB(t, file, "SELECT id, coalesce(hex(b), 'NULL') AS b, coalesce(hex(bad), 'NULL') AS bad FROM FILE ORDER BY id") {
				hexes = append(hexes, fmt.Sprint(r["id"], r["b"], r["bad"]))
			}
			// hex() of a number is that of its text
			for i, r := range query(t, s, "SELECT id, ifnull(hex(b), 'NULL'), CASE WHEN bad IS NULL THEN 'NULL' ELSE hex(bad) END, b IS NULL FROM m ORDER BY id").Rows {
				b := r[1]
				if r[3] == int64(1) {
					b = "NULL"
				}
				if r[0] == int64(9) { // 2.0
					b = "32"
				}
				if want := fmt.Sprint(fmt.Sprint(r[0]), b, r[2]); hexes[i] != want {
					t.Fatalf("DuckDB reads %s, want %s", hexes[i], want)
				}
			}
		})
	}
}

// What another program did to the file must not give a value the kind of another row.
func TestParquetMixedNoteThatDoesNotFit(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "b"}}, Rows: [][]any{{"a"}, {[]byte{0xff}}}}
	var file, cut strings.Builder
	if err := export.Write(&file, res, export.Options{Format: "parquet"}); err != nil {
		t.Fatal(err)
	}
	f, err := parquet.OpenFile(strings.NewReader(file.String()), int64(file.Len()))
	if err != nil {
		t.Fatal(err)
	}
	note, _ := f.Lookup(export.MixedKey)
	w := parquet.NewWriter(&cut, f.Schema(), parquet.KeyValueMetadata(export.MixedKey, note))
	if _, err := w.WriteRows([]parquet.Row{{parquet.ByteArrayValue([]byte{0xff}).Level(0, 1, 0)}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, rows := all(t, strings.NewReader(cut.String())); len(rows) != 1 || fmt.Sprintf("%T", rows[0][0]) != "[]uint8" {
		t.Errorf("%#v", rows)
	}
	if _, rows := all(t, strings.NewReader(file.String())); cell(rows[0][0], Options{NullAs: "a"}) != db.Null || fit(rows[0][0], "text", "postgres", Options{}) != "a" || fmt.Sprint(fit(rows[0][0], "bytea", "postgres", Options{})) != "[97]" {
		t.Errorf("%#v", rows)
	}
}
