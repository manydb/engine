package duckdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// #921: a batch that goes in through a file stores what the same INSERTs one by one store.
func TestBulkStoresWhatSingleRowsStore(t *testing.T) {
	s := open(t, false)
	ctx := context.Background()
	exec := func(q string) {
		t.Helper()
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	cols := []struct {
		name, typ string
		vals      []any
	}{
		{"txt", "VARCHAR", []any{"", " a ", "a,b", `say "hi"`, "it's", "l1\nl2", "l1\r\nl2\r", `back\slash \N`, "NULL", "é 漢 🙂", "\ufeffx", "#c", "nul\x00byte", strings.Repeat("long ", 600_000), db.Null, nil, db.Empty}},
		{"n", "INTEGER", []any{"1", "-5", " 7 ", "1e3", nil}},
		{"h", "HUGEINT", []any{"170141183460469231731687303715884105727", nil}},
		{"dec", "DECIMAL(12,2)", []any{"1.005", "-0.1", "9999999999.99", nil}},
		{"f", "FLOAT", []any{"0.1", "nan", "-inf", "3.4e38", nil}},
		{"d", "DOUBLE", []any{"0.1", "1e-300", "inf", nil}},
		{"b", "BOOLEAN", []any{true, false, nil}},
		{"bt", "BOOLEAN", []any{"true", "f", "1", nil}},
		{"bi", "INTEGER", []any{true, false}},
		{"bytes", "BLOB", []any{[]byte{0, 255, '"', '\n', '\\'}, []byte{}, nil}},
		{"btxt", "BLOB", []any{`a\x00b`, "plain", nil}},
		{"dt", "DATE", []any{"2026-01-31", "infinity", nil}},
		{"ti", "TIME", []any{"10:11:12.123456", nil}},
		{"ts", "TIMESTAMP", []any{"2026-01-31 10:11:12.123456", "2026-01-31T10:11:12", nil}},
		{"tz", "TIMESTAMPTZ", []any{"2026-01-31 10:11:12+05:30", nil}},
		{"iv", "INTERVAL", []any{"1 day 2 hours", nil}},
		{"u", "UUID", []any{"A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11", nil}},
		{"bits", "BIT", []any{"0101", nil}},
		{"e", "ENUM('x','y z')", []any{"x", "y z", nil}},
		{"j", "JSON", []any{`{"a": [1, null, "q\"\n"]}`, "5", "null", `"x"`, nil}},
		{"li", "INTEGER[]", []any{"[1, 2, null]", "[]", nil}},
		{"ls", "VARCHAR[]", []any{`["a\nb", "it's", "q\"q", null]`, "[]", nil}},
		{"lt", "VARCHAR[]", []any{"[a, b c]", nil}},
		{"st", "STRUCT(a INTEGER, b VARCHAR)", []any{`{"a": 1, "b": "x, y"}`, `{"a": null, "b": ""}`, nil}},
		{"m", "MAP(VARCHAR, INTEGER)", []any{`{"k": 1, "l": null}`, nil}},
	}
	defs := []string{"id INTEGER", "seq BIGINT DEFAULT nextval('sq')"}
	for _, c := range cols {
		defs = append(defs, dialect.Quote(c.name)+" "+c.typ)
	}
	exec("CREATE SEQUENCE sq")
	answers := map[string][][]any{}
	var list []string
	for _, tbl := range []string{"single", "bulk"} {
		exec("CREATE TABLE " + tbl + " (" + strings.Join(defs, ", ") + ")")
		var changes []db.Change
		for i := 0; i < 300; i++ {
			set := []db.KeyVal{{Col: "id", Val: fmt.Sprint(i)}}
			for _, c := range cols {
				v := c.vals[i%len(c.vals)]
				if x, long := v.(string); long && len(x) > 1000 && i > 20 {
					v = "short"
				}
				set = append(set, db.KeyVal{Col: c.name, Val: v})
			}
			changes = append(changes, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Schema: "main", Name: tbl}, Set: set})
		}
		stmts, err := s.Plan(changes)
		if err != nil {
			t.Fatal(err)
		}
		b := sqlbase.Base(s).B.(*cli)
		if tbl == "single" {
			old := bulkRows
			bulkRows = 1 << 30
			err = s.Apply(ctx, stmts)
			bulkRows = old
		} else {
			n, done, rerr := b.runBulk(ctx, stmts)
			if err = rerr; !done || n != len(stmts) {
				t.Fatalf("not sent as one statement: %d, %v, %v", n, done, err)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		list = []string{"id", "seq - (SELECT min(seq) FROM " + tbl + ")"}
		for _, c := range cols {
			q := dialect.Quote(c.name)
			if c.typ == "JSON" {
				list = append(list, "md5("+q+"::VARCHAR)")
				continue
			}
			list = append(list, q+" IS NULL", "md5("+q+"::VARCHAR)")
		}
		res, err := s.Exec(ctx, "SELECT "+strings.Join(list, ", ")+" FROM "+tbl+" ORDER BY rowid", 0)
		if err != nil {
			t.Fatal(err)
		}
		answers[tbl] = res.Rows
	}
	if len(answers["bulk"]) != 300 {
		t.Fatalf("%d rows", len(answers["bulk"]))
	}
	for i := range answers["single"] {
		for j, v := range answers["single"][i] {
			if !reflect.DeepEqual(v, answers["bulk"][i][j]) {
				t.Errorf("row %d, %s: one by one %v, as a batch %v", i, list[j], v, answers["bulk"][i][j])
			}
		}
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// What a batch cannot do, or what fails in it, ends as it does row by row.
func TestBulkFallsBackToSingleRows(t *testing.T) {
	s := open(t, false)
	ctx := context.Background()
	exec := func(q string) {
		t.Helper()
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(tbl string, n int, val func(i int) any) []db.Statement {
		t.Helper()
		var changes []db.Change
		for i := 0; i < n; i++ {
			changes = append(changes, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Schema: "main", Name: tbl}, Set: []db.KeyVal{{Col: "id", Val: fmt.Sprint(i)}, {Col: "v", Val: val(i)}}})
		}
		stmts, err := s.Plan(changes)
		if err != nil {
			t.Fatal(err)
		}
		return stmts
	}
	count := func(tbl string) int64 {
		t.Helper()
		res, err := s.Exec(ctx, "SELECT count(*) FROM "+tbl, 0)
		if err != nil {
			t.Fatal(err)
		}
		return sqlbase.Int(res.Rows[0][0])
	}
	exec("CREATE TABLE a (id INTEGER PRIMARY KEY, v INTEGER)")
	err := s.Apply(ctx, rows("a", 200, func(i int) any {
		if i == 120 {
			return "x"
		}
		return fmt.Sprint(i)
	}))
	if err == nil || !strings.Contains(err.Error(), "statement 121 (") || !strings.Contains(err.Error(), "'x'") || count("a") != 0 {
		t.Errorf("a bad value: %v, %d rows", err, count("a"))
	}
	// a row that names itself is refused on its own, and would pass in a statement of many rows if the check came at its end
	exec("CREATE TABLE self (id INTEGER PRIMARY KEY, v INTEGER REFERENCES self (id))")
	chain := rows("self", 200, func(i int) any {
		if i == 0 {
			return nil
		}
		return fmt.Sprint(i - 1)
	})
	if _, done, err := sqlbase.Base(s).B.(*cli).runBulk(ctx, chain); done || err != nil {
		t.Errorf("a table with a key to itself takes a batch: %v", err)
	}
	if err := s.Apply(ctx, chain); err != nil || count("self") != 200 {
		t.Errorf("a chain: %v, %d rows", err, count("self"))
	}
	exec("CREATE TABLE un (id INTEGER, v UNION(n INTEGER, s VARCHAR))")
	if err := s.Apply(ctx, rows("un", 100, func(i int) any { return []any{nil, "x"}[i%2] })); err != nil || count("un WHERE v IS NULL") != 50 {
		t.Errorf("a union: %v, %d NULLs", err, count("un WHERE v IS NULL"))
	}
	if sqlbase.Base(s).B.(*cli).triggers {
		exec("CREATE TABLE tr (id INTEGER, v INTEGER)")
		exec("CREATE TABLE seen (n INTEGER)")
		if _, err := s.Exec(ctx, "CREATE TRIGGER g AFTER INSERT ON tr FOR EACH STATEMENT INSERT INTO seen VALUES (1)", 0); err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, rows("tr", 100, func(int) any { return "1" })); err != nil || count("tr") != 100 || count("seen") != 100 {
			t.Errorf("a trigger: %v, %d rows, ran %d times", err, count("tr"), count("seen"))
		}
	}
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Apply(stop, rows("a", 200, func(int) any { return "1" })); err == nil || count("a") != 0 {
		t.Errorf("cancelled: %v, %d rows", err, count("a"))
	}
	if os.Getuid() != 0 { // no place for the file: the rows go one by one
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "none"))
		t.Setenv("TMP", filepath.Join(t.TempDir(), "none"))
		if err := s.Apply(ctx, rows("a", 100, func(int) any { return "1" })); err != nil || count("a") != 100 {
			t.Errorf("without a temporary folder: %v, %d rows", err, count("a"))
		}
	}
}

func TestBulkKeepsTheOrder(t *testing.T) {
	s := open(t, false)
	ctx := context.Background()
	for _, q := range []string{"CREATE SEQUENCE sq", "CREATE TABLE o (id INTEGER, v VARCHAR, seq BIGINT DEFAULT nextval('sq'))"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	var changes []db.Change
	for i := 0; i < 10_000; i++ {
		changes = append(changes, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: "o"}, Set: []db.KeyVal{{Col: "id", Val: fmt.Sprint(i)}, {Col: "v", Val: strings.Repeat("x", i%700)}}})
	}
	stmts, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	if n, done, err := sqlbase.Base(s).B.(*cli).runBulk(ctx, stmts); !done || err != nil || n != 10_000 {
		t.Fatalf("%d, %v, %v", n, done, err)
	}
	res, err := s.Exec(ctx, "SELECT count(*), count(*) FILTER (WHERE rowid = id AND seq = id + 1 AND length(v) = id % 700) FROM o", 0)
	if err != nil || sqlbase.Int(res.Rows[0][0]) != 10_000 || sqlbase.Int(res.Rows[0][1]) != 10_000 {
		t.Errorf("%v, %v", res, err)
	}
}
