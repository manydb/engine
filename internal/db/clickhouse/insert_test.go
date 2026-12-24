package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func inserts(ref db.ObjRef, n int, set func(i int) []db.KeyVal) []db.Change {
	out := make([]db.Change, n)
	for i := range out {
		out[i] = db.Change{Kind: db.Insert, ObjRef: ref, Set: set(i + 1)}
	}
	return out
}

func TestRowsOfOneInsert(t *testing.T) {
	ref := db.ObjRef{Name: "t"}
	row := func(i int) []db.KeyVal {
		kv := []db.KeyVal{{Col: "id", Val: i}, {Col: "s", Val: "x"}}
		return kv[:map[bool]int{true: 1, false: 2}[i == 4]] // the fourth row has other columns
	}
	stmts, err := db.PlanSQL(dialect, inserts(ref, 6, row))
	if err != nil {
		t.Fatal(err)
	}
	stmts = append(stmts, db.Statement{Text: "ALTER TABLE t DELETE WHERE id = 1"})
	var got []int
	for i := 0; i < len(stmts); i += got[len(got)-1] {
		got = append(got, sameInsert(stmts[i:]))
	}
	if !slices.Equal(got, []int{3, 1, 2, 1}) {
		t.Errorf("rows sent together: %v", got)
	}
	long := strings.Repeat("x", bytesPerInsert/2)
	if stmts, err = db.PlanSQL(dialect, inserts(ref, 3, func(int) []db.KeyVal { return []db.KeyVal{{Col: "s", Val: long}} })); err != nil {
		t.Fatal(err)
	}
	if n := sameInsert(stmts); n != 1 {
		t.Errorf("%d long rows in one INSERT", n)
	}
}

// TestIntegrationRowsGoTogether: every INSERT writes a data part of its own (#604).
func TestIntegrationRowsGoTogether(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	ref := db.ObjRef{Name: tmpTable(t, s, "id Int32, n Decimal(9,2), s String, at Nullable(DateTime), d Int32 DEFAULT id * 2, CONSTRAINT c CHECK id != 77")}
	count := func(q string) string {
		t.Helper()
		res, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatal(err)
		}
		return db.FormatValue(res.Rows[0][0])
	}
	apply := func(from int, bad map[int]db.KeyVal) ([]db.Statement, error) {
		t.Helper()
		stmts, err := s.Plan(inserts(ref, 200, func(i int) []db.KeyVal {
			kv := []db.KeyVal{{Col: "id", Val: fmt.Sprint(from + i)}, {Col: "n", Val: "1.50"}, {Col: "s", Val: "it's ? \\ é"}, {Col: "at", Val: "2024-01-02 03:04:05"}}
			if i%3 == 0 {
				kv[3].Val = db.Null
			}
			for j := range kv {
				if b, ok := bad[i]; ok && b.Col == kv[j].Col {
					kv[j] = b
				}
			}
			return kv
		}))
		if err != nil {
			t.Fatal(err)
		}
		return stmts, s.Apply(ctx, stmts)
	}
	if _, err := apply(1000, nil); err != nil {
		t.Fatal(err)
	}
	if got := count("SELECT count() FROM system.parts WHERE active AND database = currentDatabase() AND table = '" + ref.Name + "'"); got != "1" {
		t.Errorf("200 rows wrote %s data parts", got)
	}
	right := "SELECT countIf(n = 1.5 AND s = 'it''s ? \\\\ é' AND d = id * 2 AND isNull(at) = ((id - 1000) % 3 = 0)) FROM " + ref.Name
	if got := count(right); got != "200" {
		t.Errorf("%s of 200 rows are right", got)
	}
	for name, c := range map[string]struct {
		bad  map[int]db.KeyVal
		want []string
	}{
		"the first bad value counts": {map[int]db.KeyVal{137: {Col: "n", Val: "abc"}, 160: {Col: "id", Val: "xyz"}}, []string{"statement 137 of 200", "'abc'", "nothing of the 200 rows"}},
		"a constraint":               {map[int]db.KeyVal{42: {Col: "id", Val: "77"}}, []string{"statement 42 of 200", "violated"}},
	} {
		stmts, err := apply(5000, c.bad)
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: no %q in %.600s", name, w, err)
			}
		}
		if len(err.Error()) > 3000 {
			t.Errorf("%s: a message of %d bytes", name, len(err.Error()))
		}
		if saved := db.SavedChanges(stmts, err); saved != nil {
			t.Errorf("%s: saved %v", name, saved)
		}
		if got := count("SELECT count() FROM " + ref.Name); got != "200" {
			t.Errorf("%s: %s rows in the table", name, got)
		}
	}
}

// Rows that went in one at a time could go to any number of partitions; the server refuses more than 100 in one INSERT.
func TestIntegrationRowsOfManyPartitions(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpName()
	if _, err := s.Exec(ctx, "CREATE TABLE "+n+" (id Int32) ENGINE = MergeTree ORDER BY id PARTITION BY id", 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0) })
	stmts, err := s.Plan(inserts(db.ObjRef{Name: n}, 150, func(i int) []db.KeyVal { return []db.KeyVal{{Col: "id", Val: fmt.Sprint(i)}} }))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, stmts); err != nil {
		t.Fatal(err)
	}
}
