package clickhouse

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestStatementsThatAnswerRows(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, q := range []string{"CHECK TABLE customers", "FROM customers SELECT id", "SELECT $$it's; a$$"} {
		if res, err := s.Exec(ctx, q, 0); err != nil || !res.HasRows {
			t.Errorf("%s: %+v %v", q, res, err)
		}
	}
	if res, err := s.Exec(ctx, "-- c\nKILL QUERY WHERE query_id = 'none'", 0); err != nil || res.Message != "Nothing to stop" {
		t.Errorf("%+v %v", res, err)
	}
	if err := s.(db.ProcessLister).Kill(ctx, "none"); err == nil || !strings.Contains(err.Error(), "already ended") {
		t.Error(err)
	}
	if _, err := s.Exec(ctx, "SELECT 1 INTO OUTFILE 'x.csv'", 0); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("INTO OUTFILE: %v", err)
	}
	if res, err := s.Exec(ctx, "SELECT 1 AS a, 'x into outfile y' AS b", 0); err != nil || !res.HasRows {
		t.Errorf("%+v %v", res, err)
	}
}

func TestDictionaryRenameAndDrop(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpName()
	if _, err := s.Exec(ctx, "CREATE DICTIONARY "+n+" (id UInt64, name String) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 'customers')) LAYOUT(FLAT()) LIFETIME(0)", 0); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		op   db.AdminOp
		name string
	}{{db.OpRenameObject, n}, {db.OpDropObject, n + "_r"}} {
		st, err := s.PlanAdmin(step.op, db.ObjRef{Name: step.name, Kind: db.KindTable}, map[string]string{"new_name": n + "_r"})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v", step.op, err)
			s.Exec(ctx, "DROP DICTIONARY IF EXISTS "+n, 0)
		}
	}
}

func TestBrowseAggregateStates(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, total AggregateFunction(sum, UInt64), name String")
	if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, sumState(number), 'x' FROM numbers(5)", 0); err != nil {
		t.Fatal(err)
	}
	for _, cols := range [][]string{nil, {"total", "id"}} {
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: n}, Columns: cols, Sort: []db.Sort{{Column: "id"}}, Limit: 5})
		if err != nil {
			t.Errorf("%v: %v", cols, err)
			continue
		}
		for i, c := range res.Columns {
			if c.Name == "total" && res.Rows[0][i] != uint64(10) {
				t.Errorf("total = %v", res.Rows[0][i])
			}
		}
	}
}

// The client takes the type of a column apart where a panic cannot be caught: a table must not end the program.
func TestColumnTypesTheClientCannotRead(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for typ, c := range map[string][2]string{
		`Enum8('it\'s' = 1, 'b' = 2)`: {"'b'", "b"}, `Enum8('b' = 2, 'it\'s' = 1)`: {`'it\'s'`, "it's"}, `Nullable(Enum16('a\\' = 1, 'b)' = 2))`: {"'b)'", "b)"},
		`Array(Enum8('it\'s' = 1, 'b' = 2))`: {`['it\'s', 'b']`, `["it's","b"]`}, `Tuple(e Enum8('\'' = 1, 'b, c' = 2), n UInt8)`: {"('b, c', 1)", `{"e":"b, c","n":1}`},
		`Enum8('a, b = 3' = 1, '' = 2)`: {"'a, b = 3'", "a, b = 3"}, "Tuple(`a b` String, `c,d` UInt8)": {"('x', 1)", "('x',1)"},
	} {
		v := c[0]
		n := tmpTable(t, s, "id UInt32, c "+typ+", s String")
		if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, "+v+", 'old'", 0); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if _, err := s.Exec(ctx, "INSERT INTO "+n+" VALUES (1, "+v+", 'old')", 0); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: n}, Limit: 5})
		if err != nil || len(res.Rows) != 2 {
			t.Errorf("%s: %+v %v", typ, res, err)
			continue
		}
		if res.Rows[0][1] != c[1] {
			t.Errorf("%s shows %v, want %s", typ, res.Rows[0][1], c[1])
		}
		for _, q := range []string{"SELECT * FROM " + n, "select c from " + n + ";", "WITH x AS (SELECT * FROM " + n + ") SELECT * FROM x -- c", "FROM " + n + " SELECT c", "SELECT * FROM " + n + " FORMAT JSON", "(SELECT * FROM " + n + ")"} {
			if _, err := s.Exec(ctx, q, 5); err != nil && !strings.Contains(err.Error(), "cannot read column") && !strings.Contains(q, "FORMAT") {
				t.Errorf("%s: %v", q, err)
			}
		}
	}
	if res, err := s.Exec(ctx, "SELECT 1 AS a -- c", 0); err != nil || len(res.Rows) != 1 {
		t.Errorf("%+v %v", res, err)
	}
}
