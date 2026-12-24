package db

import (
	"strings"
	"testing"
)

func TestCheckAfter(t *testing.T) {
	ref := ObjRef{Name: "t"}
	upd := func(k, v any) Change {
		return Change{Kind: Update, ObjRef: ref, Key: []KeyVal{{Col: "id", Val: k}}, Set: []KeyVal{{Col: "a", Val: v}}}
	}
	del := func(k any) Change { return Change{Kind: Delete, ObjRef: ref, Key: []KeyVal{{Col: "id", Val: k}}} }
	st, err := PlanSQL(PG, []Change{upd(1, "x"), upd(1, "y"), del(2), del(3), upd(4, "z"), {Kind: Insert, ObjRef: ref}})
	if err != nil {
		t.Fatal(err)
	}
	// 1: the same row as before (rows without a key can be equal); 3: a cascade of the first delete may have removed it
	for i, want := range []bool{true, false, true, false, true, false} {
		if got := CheckAfter(st, i, 0) != nil; got != want {
			t.Errorf("statement %d: checked %v, want %v", i, got, want)
		}
		if CheckAfter(st, i, 1) != nil {
			t.Errorf("statement %d changed a row and was checked", i)
		}
	}
	if ck := st[0].Check; ck.Text != `SELECT COUNT(*) AS manydb_n FROM "t" WHERE "id" = $1` || len(ck.Args) != 1 {
		t.Errorf("%+v", ck)
	}
	if ch, _ := PlanSQL(ClickHouse, []Change{upd(1, "x")}); ch[0].Check != nil {
		t.Error("a ClickHouse mutation reports no count")
	}
}

func TestTypeValues(t *testing.T) {
	bit, boolean := map[string]string{"c": "bit(8)"}, map[string]string{"c": "BOOLEAN"}
	for _, c := range []struct {
		dialect string
		types   map[string]string
		in, out any
	}{
		{"mysql", bit, "6", uint64(6)}, {"mysql", bit, "010", uint64(10)}, {"mysql", bit, "0x1F", uint64(31)}, {"mysql", bit, "b'101'", uint64(5)},
		{"mysql", bit, "0b11", uint64(3)}, {"mysql", bit, "TRUE", uint64(1)}, {"mysql", bit, "false", uint64(0)}, {"mysql", bit, Null, Null},
		{"mysql", bit, Expr("c | 1"), Expr("c | 1")}, {"mysql", bit, uint64(7), uint64(7)}, {"mysql", map[string]string{"c": "varchar(9)"}, "6", "6"},
		{"sqlite", boolean, "true", int64(1)}, {"sqlite", boolean, "False", int64(0)}, {"sqlite", boolean, "1", "1"}, {"sqlite", map[string]string{"c": "TEXT"}, "true", "true"},
		{"postgres", boolean, "true", "true"},
	} {
		got, err := TypeValues(c.dialect, c.types, []KeyVal{{Col: "c", Val: c.in}})
		if err != nil || got[0].Val != c.out {
			t.Errorf("%s %v: %v %v, want %v", c.dialect, c.in, got, err, c.out)
		}
	}
	for _, bad := range []string{"abc", "", "b''", "-1", "12x"} {
		if _, err := TypeValues("mysql", bit, []KeyVal{{Col: "c", Val: bad}}); err == nil || !strings.Contains(err.Error(), "column c") {
			t.Errorf("%q for a BIT column: %v", bad, err)
		}
	}
}

func TestReturnsRows(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"sqlite", "INSERT INTO t VALUES (1) RETURNING *", true},
		{"sqlite", "INSERT INTO t(id,tx) VALUES (50,'returning'),(51,'b')", false},
		{"sqlite", "UPDATE t SET a = 1 -- RETURNING *", false},
		{"sqlite", `UPDATE t SET "returning" = 1, returning = 2 WHERE t.returning IS NULL`, false},
		{"mssql", "DELETE FROM t OUTPUT deleted.*", true},
		{"mssql", "INSERT INTO t OUTPUT\ninserted.id VALUES (1)", true},
		{"mssql", "INSERT INTO t VALUES ('OUTPUT x')", false},
		{"mssql", "UPDATE t SET output = 1", false},
	} {
		if got := ReturnsRows(c.dialect, c.stmt); got != c.want {
			t.Errorf("%s %q: %v", c.dialect, c.stmt, got)
		}
	}
}

// #438: a WITH answers with rows or with a count. Whatever it is, one that writes stays a write for safe mode and read_only.
func TestWithWrites(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		writes, reads bool
	}{
		{"mssql", "WITH c AS (SELECT * FROM t) UPDATE c SET v = 'q' WHERE id >= 2", true, false},
		{"mssql", "WITH c (a) AS (SELECT 1), d AS (SELECT 2 a) MERGE t USING c ON t.a = c.a WHEN MATCHED THEN DELETE;", true, false},
		{"mssql", "-- n\nWITH [c] AS (SELECT 1 a) INSERT INTO t SELECT a FROM c", true, false},
		{"mssql", "WITH c AS (SELECT 1 a) SELECT * INTO x FROM c", false, false},
		{"sqlite", "WITH c AS (SELECT 1 a) DELETE FROM t WHERE i = (SELECT a FROM c)", true, false},
		{"sqlite", "WITH RECURSIVE c(a) AS MATERIALIZED (SELECT 1) REPLACE INTO t SELECT a FROM c", true, false},
		{"sqlite", "WITH c AS (SELECT 1 a) DELETE FROM t RETURNING *", true, false},
		{"sqlite", "WITH c AS (SELECT 1 a) SELECT replace(a, 1, 2) FROM c", false, true},
		{"sqlite", "WITH c AS (SELECT 1 a) SELECT max(a) copy FROM c", false, false}, // rows, whatever IsReadOnly doubts
		{"duckdb", "WITH c AS (SELECT 1 a) DELETE FROM t WHERE i IN (FROM c)", true, false},
		{"duckdb", "WITH RECURSIVE c(a) USING KEY (a) AS (SELECT 1) FROM c", false, true},
		{"duckdb", "(WITH c AS (SELECT 1 a) SELECT * FROM c)", false, true},
		{"sqlite", "DELETE FROM t", false, false},
	} {
		if got := WithWrites(c.dialect, c.stmt); got != c.writes {
			t.Errorf("WithWrites(%s, %q) = %v", c.dialect, c.stmt, got)
		}
		if got := IsReadOnly(c.dialect, c.stmt); got != c.reads {
			t.Errorf("IsReadOnly(%s, %q) = %v", c.dialect, c.stmt, got)
		}
	}
}
