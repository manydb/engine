package oracle

import (
	"errors"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// one opens a table of one row (K, V) for a test.
func one(t *testing.T, s db.Session, typ, value string) db.ObjRef {
	t.Helper()
	s.Exec(ctx, "DROP TABLE STUFF PURGE", 0)
	for _, q := range []string{"CREATE TABLE stuff (k " + typ + " NOT NULL, v VARCHAR2(9))", "INSERT INTO stuff VALUES (" + value + ", 'old')"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
}

// An edit addresses its row by the key as it was read.
func TestIntegrationEditByEveryKeyType(t *testing.T) {
	s := open(t, nil)
	for typ, v := range map[string]string{"DATE": "TO_DATE('2024-02-29 13:14:15', 'YYYY-MM-DD HH24:MI:SS')", "TIMESTAMP(9)": "TIMESTAMP '2024-05-06 07:08:09.123456789'", "TIMESTAMP": "TIMESTAMP '2024-05-06 07:08:09.5'",
		"TIMESTAMP WITH LOCAL TIME ZONE": "TIMESTAMP '2024-05-06 07:08:09.5 +00:00'", "TIMESTAMP WITH TIME ZONE": "TIMESTAMP '2024-05-06 07:08:09.5 -03:00'",
		"RAW(16)": "HEXTORAW('00FF')", "NUMBER": "0.1234567890123456789012345678901234567", "BINARY_FLOAT": "0.1", "CHAR(5)": "'ab'"} {
		ref := one(t, s, typ, v)
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
		if err != nil {
			t.Fatal(err)
		}
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "K", Val: res.Rows[0][0]}}, Set: []db.KeyVal{{Col: "V", Val: "new"}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v", typ, err)
		}
		if res, _ := s.Rows(ctx, db.RowQuery{ObjRef: ref}); res.Rows[0][1] != "new" {
			t.Errorf("%s: the save said it worked and changed nothing", typ)
		}
	}
}

// What is typed into a cell is what the cell shows afterwards.
func TestIntegrationTypedValueComesBack(t *testing.T) {
	s := open(t, nil)
	for _, c := range []struct{ typ, start, typed string }{
		{"TIMESTAMP WITH LOCAL TIME ZONE", "SYSTIMESTAMP", "2025-01-01 01:02:03.5"}, {"TIMESTAMP WITH TIME ZONE", "SYSTIMESTAMP", "2025-01-01 01:02:03.500000 -03:00"},
		{"TIMESTAMP(9)", "SYSTIMESTAMP", "2025-01-01 01:02:03.123456"}, {"TIMESTAMP(6)", "SYSTIMESTAMP", "2025-01-01 01:02:03"}, {"BLOB", "HEXTORAW('00')", `\xcafe`}, {"RAW(9)", "HEXTORAW('00')", `\xcafe`},
		{"JSON", "'{}'", `{"a":[1,"x"]}`}, {"BOOLEAN", "true", "false"}, {"BINARY_FLOAT", "1", "0.1"}, {"XMLTYPE", "XMLTYPE('<a/>')", "<b>1</b>"},
	} {
		ref := one(t, s, c.typ, c.start)
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "V", Val: "old"}}, Set: []db.KeyVal{{Col: "K", Val: c.typed}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v", c.typ, err)
			continue
		}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
		if err != nil {
			t.Errorf("%s: %v", c.typ, err)
		} else if got := strings.TrimSpace(db.FormatValue(res.Rows[0][0])); got != c.typed {
			t.Errorf("%s: typed %s, shows %s", c.typ, c.typed, got)
		}
	}
}

func TestIntegrationNegativeOffset(t *testing.T) {
	s := open(t, nil)
	ref := one(t, s, "TIMESTAMP WITH TIME ZONE", "SYSTIMESTAMP")
	st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "K", Val: "2025-01-01 01:02:03 -03:00"}, {Col: "V", Val: "typed"}}}})
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(ctx, "SELECT TO_CHAR(k, 'HH24:MI TZH:TZM') FROM stuff WHERE v = 'typed'", 0)
	if err != nil || res.Rows[0][0] != "01:02 -03:00" {
		t.Errorf("%v %v", res, err)
	}
}

// go-ora fails, or waits for ever, on a row whose XMLTYPE is NULL.
func TestIntegrationNullXML(t *testing.T) {
	s := open(t, nil)
	ref := one(t, s, "XMLTYPE", "XMLTYPE('<a>1</a>')")
	for _, q := range []string{"ALTER TABLE stuff MODIFY (k NULL)", "INSERT INTO stuff VALUES (NULL, 'n')", "INSERT INTO stuff VALUES (NULL, NULL)"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, cols := range [][]string{nil, {"V", "K"}} {
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Columns: cols, Limit: 10})
		if err != nil || len(res.Rows) != 3 {
			t.Errorf("%v: %+v %v", cols, res, err)
		}
	}
}

func TestIntegrationSaveOfAGoneRow(t *testing.T) {
	s := open(t, nil)
	ref := one(t, s, "DATE", "DATE '2024-02-29'")
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "K", Val: time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)}}, Set: []db.KeyVal{{Col: "V", Val: "x"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("%v", err)
	}
}

// The hour that comes twice: the same wall clock with two offsets.
func TestIntegrationRegionZoneInTheRepeatedHour(t *testing.T) {
	s := open(t, nil)
	for v, want := range map[string]string{"CEST": "2024-10-27 02:30:00.000000 +02:00", "CET": "2024-10-27 02:30:00.000000 +01:00"} {
		ref := one(t, s, "TIMESTAMP WITH TIME ZONE", "TIMESTAMP '2024-10-27 02:30:00 Europe/Berlin "+v+"'")
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
		if err != nil || res.Rows[0][0] != want {
			t.Fatalf("%s: %+v %v", v, res, err)
		}
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "K", Val: res.Rows[0][0]}}, Set: []db.KeyVal{{Col: "V", Val: "new"}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestIntegrationTimestampFormat(t *testing.T) {
	s := open(t, nil)
	res, err := s.Exec(ctx, "SELECT TO_CHAR(CAST(TIMESTAMP '2024-05-06 07:08:09' AS TIMESTAMP(0))) FROM dual", 0)
	if err != nil || res.Rows[0][0] != "2024-05-06 07:08:09.000000" {
		t.Errorf("%+v %v", res, err)
	}
	// nine digits survive as a key and as a typed value
	ref := one(t, s, "TIMESTAMP(9)", "TIMESTAMP '2024-05-06 07:08:09.123456789'")
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "K", Val: time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)}}, Set: []db.KeyVal{{Col: "K", Val: "2025-01-01 00:00:00.987654321"}}}})
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatal(err)
	}
	if res, _ = s.Exec(ctx, "SELECT TO_CHAR(k, 'YYYY FF9') FROM stuff", 0); res.Rows[0][0] != "2025 987654321" {
		t.Errorf("%v", res.Rows)
	}
}
