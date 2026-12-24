package commitlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/guard"
)

var bg = context.Background()

// open is a real SQLite database behind the same guard both UIs use, after running setup.
func open(t *testing.T, mask []string, setup ...string) db.Session {
	t.Helper()
	conn := config.Connection{Name: "t", Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db"), Mask: mask}
	d, err := db.Lookup(conn.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(bg, conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, q := range setup {
		if _, err := s.Exec(bg, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if s, err = guard.Wrap(s, conn, guard.Options{}); err != nil {
		t.Fatal(err)
	}
	return s
}

func key(kv ...any) (out []db.KeyVal) {
	for i := 0; i < len(kv); i += 2 {
		out = append(out, db.KeyVal{Col: kv[i].(string), Val: kv[i+1]})
	}
	return out
}

func change(k db.ChangeKind, table string, key, set []db.KeyVal) db.Change {
	return db.Change{Kind: k, ObjRef: db.ObjRef{Name: table, Kind: db.KindTable}, Key: key, Set: set}
}

func TestValueRoundTrip(t *testing.T) {
	for _, v := range []any{nil, "", "NULL", "{\"i\":1}", "\xff\x00", true, false, int64(math.MinInt64), uint64(math.MaxUint64), 0.1, math.Inf(1),
		[]byte{}, []byte{0, 0xff}, time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.FixedZone("", 19800)),
		db.Day(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)), time.Time{}, db.Day(time.Time{}), db.Day(time.Date(10000, 2, 29, 0, 0, 0, 0, time.UTC)),
		db.Day(time.Date(5874897, 12, 31, 0, 0, 0, 0, time.UTC)), time.Date(294276, 12, 31, 23, 59, 59, 999999000, time.UTC)} {
		b, err := json.Marshal(value{v})
		if err != nil {
			t.Fatalf("%v: %v", v, err)
		}
		var got value
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if !same(v, got.v) || db.FormatValue(v) != db.FormatValue(got.v) || fmt.Sprintf("%T", v) != fmt.Sprintf("%T", got.v) {
			t.Errorf("%T %v came back as %T %v (%s)", v, v, got.v, got.v, b)
		}
	}
	for _, bad := range []string{`{}`, `{"q":"1"}`, `{"i":"x"}`, `{"d":"x"}`, `{"d":"2026-02-30"}`, `{"t":"12026-02-30T00:00:00Z"}`} {
		if json.Unmarshal([]byte(bad), new(value)) == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestBeforeReadsWholeRows(t *testing.T) {
	s := open(t, nil, "CREATE TABLE p (id INTEGER PRIMARY KEY, name TEXT, note TEXT, pic BLOB)",
		"INSERT INTO p VALUES (1,'ann',NULL,X'00ff'),(2,'bob','NULL',NULL),(3,'cy','c',NULL)",
		"CREATE TABLE c (a INTEGER, b TEXT, v TEXT, PRIMARY KEY (a,b))", "INSERT INTO c VALUES (1,'x','one'),(1,'y','two')")
	r := Before(bg, s, []db.Change{
		change(db.Delete, "p", key("id", int64(2)), nil),
		change(db.Update, "p", key("id", int64(1)), key("name", "X")),
		change(db.Insert, "p", nil, key("id", "9")),
		change(db.Update, "c", key("a", int64(1), "b", "y"), key("v", "X")),
		change(db.Delete, "p", key("id", int64(77)), nil),
	}, false)
	if len(r.Rows) != 5 || r.Rows[2].Op != opInsert || r.Rows[2].Before != nil {
		t.Fatalf("%s", r)
	}
	r.Rows = append(r.Rows[:2], r.Rows[3:]...)
	if b := r.Rows[0].Before; b["name"].v != "bob" || b["note"].v != "NULL" || len(b) != 4 {
		t.Errorf("deleted row %v", b)
	}
	if b := r.Rows[1].Before; b["name"].v != "ann" || b["note"].v != nil || !same(b["pic"].v, []byte{0, 0xff}) {
		t.Errorf("updated row %v", b)
	}
	if b := r.Rows[2].Before; b["v"].v != "two" {
		t.Errorf("composite key %v", b)
	}
	if x := r.Rows[3]; x.Before != nil || x.Note != noteMissing || x.Key["id"].v != int64(77) {
		t.Errorf("missing row %+v", x)
	}
	if Before(bg, s, nil, false).String() != "" {
		t.Error("nothing to log")
	}
}

func TestBeforeBinaryKeyAndManyRows(t *testing.T) {
	s := open(t, nil, "CREATE TABLE b (id BLOB PRIMARY KEY, v TEXT)", "INSERT INTO b VALUES (X'00ff','x')",
		"CREATE TABLE m (id INTEGER PRIMARY KEY, v TEXT)", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<600) INSERT INTO m SELECT i, 'v'||i FROM n")
	if r := Before(bg, s, []db.Change{change(db.Delete, "b", key("id", []byte{0, 0xff}), nil)}, false); r.Rows[0].Before["v"].v != "x" {
		t.Errorf("binary key: %s", r)
	}
	var cs []db.Change
	for i := range 600 {
		cs = append(cs, change(db.Delete, "m", key("id", int64(i+1)), nil))
	}
	r := Before(bg, s, cs, false)
	if len(r.Rows) != maxRows || r.More != 100 {
		t.Fatalf("%d rows, %d more", len(r.Rows), r.More)
	}
	for i, row := range r.Rows {
		if row.Before["v"].v != fmt.Sprintf("v%d", i+1) {
			t.Fatalf("row %d: %v", i, row.Before)
		}
	}
}

func TestBeforeKeepsMaskedValuesOut(t *testing.T) {
	s := open(t, []string{"p.email"}, "CREATE TABLE p (id INTEGER PRIMARY KEY, email TEXT, name TEXT)", "INSERT INTO p VALUES (1,'ann@x.io','ann')")
	r := Before(bg, s, []db.Change{change(db.Delete, "p", key("id", int64(1)), nil)}, false)
	if txt := r.String(); strings.Contains(txt, "ann@x.io") || strings.Contains(txt, guard.Masked) || !strings.Contains(txt, `"masked":["email"]`) {
		t.Fatalf("%s", txt)
	}
}

func TestBeforeWithoutAReadableRow(t *testing.T) {
	s := open(t, nil, "CREATE TABLE k (a TEXT, b TEXT)", "INSERT INTO k VALUES ('1','2')", "CREATE TABLE p (id INTEGER PRIMARY KEY)", "INSERT INTO p VALUES (1)")
	keyless := change(db.Delete, "k", key("a", "1", "b", "2"), nil)
	if r := Before(bg, s, []db.Change{keyless}, false); r.Rows[0].Note != noteNoKey || r.Rows[0].Key["b"].v != "2" {
		t.Errorf("keyless: %s", r)
	}
	one := []db.Change{change(db.Delete, "p", key("id", int64(1)), nil)}
	q := &counting{Session: s}
	if r := Before(bg, q, one, true); r.Rows[0].Note != noteTx || q.n != 0 {
		t.Errorf("inside a transaction nothing may be read: %s (%d reads)", r, q.n)
	}
	if r := Before(bg, &counting{Session: s, err: errors.New("gone")}, one, false); r.Rows[0].Note != noteUnread || r.Rows[0].Key["id"].v != int64(1) {
		t.Errorf("read error: %s", r)
	}
	if r := Before(bg, &counting{Session: s, caps: &db.Capabilities{Dialect: "mongo", Document: true}}, one, false); r.Rows[0].Note != noteEngine {
		t.Errorf("engine: %s", r)
	}
}

func TestStringStaysWholeJSON(t *testing.T) {
	r := &Record{Version: version}
	for range 10 {
		r.Rows = append(r.Rows, &Row{Op: "delete", Table: "t", Before: map[string]value{"v": {strings.Repeat("x", maxBytes/4)}}})
	}
	var got Record
	if s := r.String(); len(s) > maxBytes || json.Unmarshal([]byte(s), &got) != nil || len(got.Rows) != 3 || got.More != 7 {
		t.Errorf("%d bytes, %d rows, %d more", len(s), len(got.Rows), got.More)
	}
}

// counting counts the reads, and can fail them or pass for another engine.
type counting struct {
	db.Session
	n    int
	err  error
	caps *db.Capabilities
}

func (c *counting) Caps() db.Capabilities {
	if c.caps != nil {
		return *c.caps
	}
	return c.Session.Caps()
}

func (c *counting) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	if c.n++; c.err != nil {
		return nil, c.err
	}
	return c.Session.Rows(ctx, q)
}

func TestNestedMaskedValuesAreNotLogged(t *testing.T) {
	row := &Row{}
	m := map[string]value{}
	row.set(m, "address", `{"city":"`+db.Masked+`","zip":1}`)
	row.set(m, "age", int64(3))
	if len(m) != 1 || len(row.Masked) != 1 || row.Masked[0] != "address" {
		t.Errorf("%v %v", m, row.Masked)
	}
}
