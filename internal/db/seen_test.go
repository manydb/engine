package db

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func seenPlan(t *testing.T, d Dialect, mode string, cols []Column, c Change) Statement {
	t.Helper()
	st, err := PlanSQL(d, WithSeen(CheckChanged(d.Name, mode, []Change{c}, cols)))
	if err != nil {
		t.Fatal(err)
	}
	return st[0]
}

func TestCheckChanged(t *testing.T) {
	cols := []Column{{Name: "id", Type: "integer", PK: true}, {Name: "total", Type: "numeric(10,2)"}, {Name: "note", Type: "text"}, {Name: "doc", Type: "json"}, {Name: "ssn", Type: "text"}, {Name: "big", Type: "text"}}
	was := []KeyVal{{"id", int64(2)}, {"total", "20.00"}, {"note", nil}, {"doc", `{"a": 1}`}, {"ssn", Masked}, {"big", strings.Repeat("x", seenLimit+1)}}
	ref := ObjRef{Name: "orders"}
	upd := Change{Kind: Update, ObjRef: ref, Key: was[:1], Set: []KeyVal{{"total", "21"}, {"note", "n"}}, Was: was}
	del := Change{Kind: Delete, ObjRef: ref, Key: was[:1], Was: was}
	for _, c := range []struct {
		mode string
		ch   Change
		want string
		seen []string
	}{
		{CheckOff, upd, `UPDATE "orders" SET "total" = '21', "note" = 'n' WHERE "id" = 2`, nil},
		{CheckEdited, upd, `UPDATE "orders" SET "total" = '21', "note" = 'n' WHERE "id" = 2` + "\n" + `  AND "total" = '20.00' AND "note" IS NULL`, []string{"total", "note"}},
		{CheckRow, upd, `UPDATE "orders" SET "total" = '21', "note" = 'n' WHERE "id" = 2` + "\n" + `  AND "total" = '20.00' AND "note" IS NULL AND CAST("doc" AS TEXT) = '{"a": 1}'  -- not checked for a change by someone else: ssn, big`, []string{"total", "note", "doc"}},
		{CheckEdited, del, `DELETE FROM "orders" WHERE "id" = 2` + "\n" + `  AND "total" = '20.00' AND "note" IS NULL AND CAST("doc" AS TEXT) = '{"a": 1}'  -- not checked for a change by someone else: ssn, big`, []string{"total", "note", "doc"}},
	} {
		st := seenPlan(t, PG, c.mode, cols, c.ch)
		if st.Shown() != c.want || !slices.Equal(st.Check.Seen, c.seen) {
			t.Errorf("%s: %s\nwant %s (%v)", c.mode, st.Shown(), c.want, st.Check.Seen)
		}
		if strings.Contains(st.Text, "--") {
			t.Errorf("the note is sent: %s", st.Text)
		}
	}
	if len(upd.Key) != 1 || upd.Seen != nil {
		t.Error("the change itself was changed")
	}
	ck := seenPlan(t, PG, CheckEdited, cols, upd).Check
	if want := `SELECT COUNT(*) AS manydb_n, COUNT(CASE WHEN "total" = $1 THEN 1 END) AS manydb_n1, COUNT(CASE WHEN "note" IS NULL THEN 1 END) AS manydb_n2 FROM "orders" WHERE "id" = $2`; ck.Text != want || len(ck.Args) != 2 || ck.Bad() != "manydb_n = 0 OR manydb_n1 < manydb_n OR manydb_n2 < manydb_n" {
		t.Errorf("%s %v %s", ck.Text, ck.Args, ck.Bad())
	}
	if err := ck.Judge([]int64{0, 0, 0}); err != ErrRowGone {
		t.Errorf("gone: %v", err)
	}
	if err := ck.Judge([]int64{1, 1, 1}); err != nil {
		t.Errorf("as it was: %v", err)
	}
	err := ck.Judge([]int64{1, 0, 1})
	if st := Stale(err); st == nil || !slices.Equal(st.Columns, []string{"total"}) || !errors.Is(err, ErrRowGone) || !strings.HasPrefix(err.Error(), "total of orders id=2 was changed by someone else") {
		t.Errorf("changed: %v", err)
	}
	for _, d := range []string{"clickhouse", "redis", "cql", "elasticsearch", "snowflake", "bigquery"} {
		if out := CheckChanged(d, CheckRow, []Change{upd}, cols); out[0].Seen != nil || out[0].Unseen != nil {
			t.Errorf("%s: its plan does not read them", d)
		}
	}
}

// A second delete finds no row when the first one took it along (a cascade), but a row that is there with other values is not deleted.
func TestCheckAfterEarlierDelete(t *testing.T) {
	cols := []Column{{Name: "id", Type: "integer", PK: true}, {Name: "a", Type: "text"}}
	del := func(id int64) Change {
		return Change{Kind: Delete, ObjRef: ObjRef{Name: "t"}, Key: []KeyVal{{"id", id}}, Was: []KeyVal{{"id", id}, {"a", "x"}}}
	}
	st, err := PlanSQL(PG, WithSeen(CheckChanged("postgres", CheckEdited, []Change{del(1), del(2)}, cols)))
	if err != nil {
		t.Fatal(err)
	}
	ck := CheckAfter(st, 1, 0)
	if ck == nil || ck.Judge([]int64{0, 0}) != nil || ck.Bad() != "manydb_n1 < manydb_n" {
		t.Errorf("%+v", ck)
	}
	if s := Stale(ck.Judge([]int64{1, 0})); s == nil || s.Change != 2 {
		t.Errorf("%+v", s)
	}
}

// What = alone would take for the same value.
func TestExactConditions(t *testing.T) {
	mssql, _ := DialectFor("mssql")
	sqlite, _ := DialectFor("sqlite")
	duck, _ := DialectFor("duckdb")
	for _, c := range []struct {
		d         Dialect
		typ       string
		val       any
		want, not string
	}{
		{MySQL, "varchar(20)", "Bob", "CONVERT(`c` USING utf8mb4) = CAST('Bob' AS BINARY)", ""},
		{MySQL, "decimal(20,4) unsigned", "1.0000", "`c` = CAST('1.0000' AS DECIMAL(20,4))", ""},
		{MySQL, "json", "[1]", "`c` = CAST('[1]' AS JSON)", ""},
		{MySQL, "point", "\\x00", "", "c"},
		{mssql, "varchar(20)", "Bob", "CAST([c] AS NVARCHAR(MAX)) + N'.' COLLATE Latin1_General_100_BIN2 = CAST('Bob' AS NVARCHAR(MAX)) + N'.'", ""},
		{mssql, "decimal(20,4)", "1.0000", "[c] = CAST('1.0000' AS decimal(20,4))", ""},
		{mssql, "money", "1.5000", "[c] = CAST('1.5000' AS money)", ""},
		{mssql, "int", int64(1), "[c] = 1", ""},
		{mssql, "xml", "<a/>", "", "c"},
		{mssql, "xml", nil, "[c] IS NULL", ""},
		{sqlite, "TEXT", "a", `"c" = 'a' COLLATE BINARY`, ""},
		{duck, "GEOMETRY", "x", "", "c"},
		{duck, "VARCHAR COLLATE NOCASE", "a", `"c" COLLATE POSIX = 'a'`, ""},
		{duck, "VARCHAR", "a", `"c" COLLATE POSIX = 'a'`, ""},
		{PG, "citext", "a", `CAST("c" AS TEXT) = 'a'`, ""},
		{PG, "integer[]", "{1}", `CAST("c" AS TEXT) = '{1}'`, ""},
		{PG, "character varying(20)", "a", `"c" = 'a'`, ""},
	} {
		st := seenPlan(t, c.d, CheckEdited, []Column{{Name: "id", Type: "int", PK: true}, {Name: "c", Type: c.typ}}, Change{Kind: Update, ObjRef: ObjRef{Name: "t"}, Key: []KeyVal{{"id", int64(1)}}, Set: []KeyVal{{"c", "new"}}, Was: []KeyVal{{"id", int64(1)}, {"c", c.val}}})
		if c.not != "" {
			if !strings.HasSuffix(st.Shown(), "-- not checked for a change by someone else: "+c.not) || len(st.Check.Seen) > 0 {
				t.Errorf("%s %s: %s", c.d.Name, c.typ, st.Shown())
			}
			continue
		}
		if _, cond, _ := strings.Cut(st.Shown(), "\n  AND "); cond != c.want {
			t.Errorf("%s %s: %s\nwant %s", c.d.Name, c.typ, cond, c.want)
		}
	}
}
