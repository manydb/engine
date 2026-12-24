package duckdb

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
)

// Texts that a script read line by line can damage, each beside the one it would become.
var oddTexts = []string{"x\r\ny", "x\ny", "x\ry", "xy", "x\r\r\ny", "x\r\n\r\ny", "x\n\ny", "x\r\n", "x\n", "x", "\r\nx", "\nx", " x", "x ", "x\ty", "x y",
	`x\r\ny`, `x\ny`, "x\\\r\ny", "x\\\ny", "x'\r\n;\n--", "x'\n;\n--", "x\x00y", "x\x00", "x\x00\r\ny", "x\u2028y", "x\u2029y", "x\u0085y", "x\x1ay", "x\x1by", "\ufeffx", "é", "e\u0301",
	"\r\n.quit\r\n", "\n.quit\n", "$$\r\n$$", "$1\r\n:a", ""}

func short(v any) string { return fmt.Sprintf("%.40q", v) }

// A row is found, changed and deleted by the key it shows, and no other row is.
func TestTextKeepsEveryByte(t *testing.T) {
	s := open(t, false)
	for _, ddl := range []string{"k VARCHAR PRIMARY KEY, n INTEGER, v VARCHAR, b BLOB", "k VARCHAR, n INTEGER, v VARCHAR, b BLOB"} { // by its key, and by all of its values
		if _, err := s.Exec(ctx, "CREATE OR REPLACE TABLE odd ("+ddl+")", 0); err != nil {
			t.Fatal(err)
		}
		ref := db.ObjRef{Name: "odd"}
		apply := func(ch ...db.Change) {
			t.Helper()
			st, err := s.Plan(ch)
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Fatalf("%.300s", err)
			}
		}
		rows := func(f ...db.Filter) [][]any {
			t.Helper()
			r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: f}, Sort: []db.Sort{{Column: "n"}}})
			if err != nil {
				t.Fatalf("%.300s", err)
			}
			return r.Rows
		}
		var ins []db.Change
		for i, k := range oddTexts {
			ins = append(ins, db.Change{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "k", Val: k}, {Col: "n", Val: int64(i)}, {Col: "v", Val: k}, {Col: "b", Val: []byte(k + "\xff\x00\r\n")}}})
		}
		apply(ins...)
		want := rows()
		if len(want) != len(oddTexts) {
			t.Fatalf("%d rows", len(want))
		}
		for i, k := range oddTexts {
			if want[i][0] != k || want[i][2] != k || !bytes.Equal(want[i][3].([]byte), []byte(k+"\xff\x00\r\n")) {
				t.Errorf("stored %s, shown %s %s %s", short(k), short(want[i][0]), short(want[i][2]), short(want[i][3]))
			}
			if !strings.ContainsAny(k, "\r\x00") || strings.Contains(ddl, "PRIMARY") {
				continue
			}
			if got := rows(db.Filter{Enabled: true, Column: "k", Op: "=", Value: k}); len(got) != 1 || got[0][1] != int64(i) {
				t.Errorf("filter = %s: %d rows", short(k), len(got))
			}
		}
		key := func(r []any) (out []db.KeyVal) {
			for i, c := range []string{"k", "n", "v", "b"} {
				if strings.Contains(ddl, "PRIMARY") && i > 0 || c == "n" { // n tells the rows apart: it is no part of the key here
					continue
				}
				out = append(out, db.KeyVal{Col: c, Val: r[i]})
			}
			return out
		}
		check := func(what string) {
			t.Helper()
			got := rows()
			if len(got) != len(want) {
				t.Fatalf("after %s: %d rows, want %d", what, len(got), len(want))
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], want[i]) {
					t.Errorf("after %s: row %q, want %q", what, got[i], want[i])
				}
			}
		}
		var up, del []db.Change
		for i := range want { // each gets a value of its own: a statement that hits another row shows
			v := fmt.Sprintf("%d\r\n", i)
			up = append(up, db.Change{Kind: db.Update, ObjRef: ref, Key: key(want[i]), Set: []db.KeyVal{{Col: "v", Val: v}}})
			want[i][2] = v
		}
		apply(up...)
		check("update")
		var left [][]any
		for i := range want {
			if i%2 == 0 {
				del = append(del, db.Change{Kind: db.Delete, ObjRef: ref, Key: key(want[i])})
			} else {
				left = append(left, want[i])
			}
		}
		apply(del...)
		want = left
		check("delete")
	}
}

func TestLongTextKeepsEveryByte(t *testing.T) {
	s := open(t, false)
	if _, err := s.Exec(ctx, "CREATE TABLE odd (k VARCHAR PRIMARY KEY)", 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: "odd"}
	texts := []string{strings.Repeat("long\r\n", 200_000), strings.Repeat("long\n", 200_000), strings.Repeat("one line ", 200_000)}
	var ch []db.Change
	for _, k := range texts {
		ch = append(ch, db.Change{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "k", Val: k}}})
	}
	ch = append(ch, db.Change{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "k", Val: texts[0]}}})
	st, err := s.Plan(ch)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatalf("%.300s", err)
	}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "k"}}})
	if err != nil || len(r.Rows) != 2 || r.Rows[0][0] != texts[1] || r.Rows[1][0] != texts[2] {
		t.Errorf("%d rows, %v", len(r.Rows), err)
	}
}

func TestTypedTextKeepsEveryByte(t *testing.T) {
	s := open(t, false)
	r, err := s.Exec(ctx, "SELECT length('a\r\nb') AS a, length($$a\r\nb$$) AS b, length(E'a\\\\\r\nb') AS c,\r\n length('a\x00b') AS d -- it's\r\n", 0)
	if err != nil || fmt.Sprint(r.Rows) != "[[4 4 5 3]]" {
		t.Errorf("%+v %v", r, err)
	}
	if _, err := s.Exec(ctx, "SELECT 1 AS \"a\r\nb\"", 0); err == nil {
		t.Error("a name that the tool changes was taken")
	}
}

// Every format that can hold a text brings it back.
func TestExportAndImportKeepEveryByte(t *testing.T) {
	s := open(t, false)
	do := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%.200s: %.300v", q, err)
		}
		return r
	}
	do("CREATE TABLE a (n INTEGER, k VARCHAR)")
	var ch []db.Change
	for i, k := range oddTexts {
		ch = append(ch, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: "a"}, Set: []db.KeyVal{{Col: "n", Val: int64(i)}, {Col: "k", Val: k}}})
	}
	st, err := s.Plan(ch)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"sql", "json", "parquet", "csv"} {
		do("CREATE OR REPLACE TABLE b (n INTEGER, k VARCHAR)")
		if f == "csv" { // a file with a NUL is taken for no text
			do("DELETE FROM a WHERE contains(k, chr(0))")
		}
		var out bytes.Buffer
		if err := export.Table(ctx, s, db.ObjRef{Name: "a"}, db.FilterSet{}, export.Options{Format: export.Format(f), Dialect: "duckdb", Table: "b"}, &out, nil); err != nil {
			t.Fatal(err)
		}
		if err := importer.Run(ctx, s, &out, importer.Options{Source: importer.Source(f), Header: true, Table: db.ObjRef{Name: "b"}}, nil); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if r := do("SELECT a.k, b.k AS got FROM a LEFT JOIN b USING (n) WHERE a.k IS DISTINCT FROM b.k"); len(r.Rows) > 0 {
			t.Errorf("%s: %q", f, r.Rows)
		}
	}
}
