package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func run(t *testing.T, s db.Session, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func save(s db.Session, ch ...db.Change) error {
	st, err := s.Plan(ch)
	if err != nil {
		return err
	}
	return s.Apply(ctx, st)
}

func one(t *testing.T, s db.Session, q string) any {
	t.Helper()
	r, err := s.Exec(ctx, q, 0)
	if err != nil || len(r.Rows) == 0 {
		t.Fatalf("%s: %+v %v", q, r, err)
	}
	return r.Rows[0][0]
}

// #64: a save of a row that is gone fails and leaves nothing behind; harmless saves pass.
func TestSaveOfMissingRowFails(t *testing.T) {
	s, _ := open(t, nil)
	upd := func(table, col string, key any, set, val string) db.Change {
		return db.Change{Kind: db.Update, ObjRef: db.ObjRef{Name: table}, Key: []db.KeyVal{{Col: col, Val: key}}, Set: []db.KeyVal{{Col: set, Val: val}}}
	}
	del := func(table string, key ...db.KeyVal) db.Change {
		return db.Change{Kind: db.Delete, ObjRef: db.ObjRef{Name: table}, Key: key}
	}
	pin, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []db.Session{s, pin} {
		if err := save(x, upd("authors", "id", int64(1), "bio", "changed"), upd("authors", "id", int64(99), "bio", "x")); !errors.Is(err, db.ErrRowGone) {
			t.Fatalf("update of a missing row: %v", err)
		}
		if err := save(x, del("authors", db.KeyVal{Col: "id", Val: int64(99)})); !errors.Is(err, db.ErrRowGone) {
			t.Fatalf("delete of a missing row: %v", err)
		}
	}
	pin.Close()
	if v := one(t, s, "SELECT bio FROM authors WHERE id = 1"); v != "none" {
		t.Fatalf("the failed save left %v", v)
	}
	run(t, s, "CREATE TRIGGER skip BEFORE UPDATE ON pair BEGIN SELECT RAISE(IGNORE); END",
		"CREATE TRIGGER v_upd INSTEAD OF UPDATE ON cheap_books BEGIN UPDATE books SET title = NEW.title, price = 50 WHERE id = OLD.id; END",
		"CREATE TABLE tree (id INTEGER PRIMARY KEY, up INTEGER REFERENCES tree(id) ON DELETE CASCADE)", "INSERT INTO tree VALUES (1, NULL), (2, 1)")
	for name, ch := range map[string][]db.Change{
		"same value":             {upd("authors", "id", int64(1), "bio", "none")},
		"trigger skips the row":  {upd("pair", "v", "a", "v", "z")},
		"view, row leaves it":    {upd("cheap_books", "id", int64(1), "title", "New")},
		"cascade was faster":     {del("tree", db.KeyVal{Col: "id", Val: int64(1)}), del("tree", db.KeyVal{Col: "id", Val: int64(2)})},
		"two equal rows, no key": {del("nokey", db.KeyVal{Col: "a", Val: "dup"}, db.KeyVal{Col: "b", Val: int64(1)}), del("nokey", db.KeyVal{Col: "a", Val: "dup"}, db.KeyVal{Col: "b", Val: int64(1)})},
	} {
		if err := save(s, ch...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// #65: the driver parses a date; the key has to be the text the table holds, whichever spelling that is.
func TestDateKeys(t *testing.T) {
	s, _ := open(t, nil)
	run(t, s, "CREATE TABLE ev (at DATETIME PRIMARY KEY, day DATE, v TEXT)")
	ref := db.ObjRef{Name: "ev"}
	for _, at := range []string{"2024-01-02 03:04:05", "2024-01-02T03:04:05Z", "2024-01-02 03:04:05.120", "2024-01-02 03:04", "2024-01-02", "2024-01-02 03:04:05+02:00",
		"2024-01-02T03:04:05.123456", "2024-01-02 03:04:05 +0000 UTC",
		"2024-01-02 03:04:05 +0200 CEST", "2024-01-02T03:04:05.5" + time.Date(2024, 1, 2, 0, 0, 0, 0, time.Local).Format("-07:00"), "not a date"} {
		run(t, s, "DELETE FROM ev", "INSERT INTO ev VALUES ('"+at+"', '2024-01-02', 'old')")
		grid, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, AsStored: true})
		if err != nil {
			t.Fatal(err)
		}
		if grid.Rows[0][0] != at || grid.Columns[0].Type != "DATETIME" || grid.Columns[1].Type != "DATE" {
			t.Errorf("grid shows %v %+v, the table holds %q", grid.Rows[0], grid.Columns, at)
		}
		editor, err := s.Exec(ctx, "SELECT * FROM ev", 0)
		if err != nil {
			t.Fatal(err)
		}
		for i, key := range []any{grid.Rows[0][0], editor.Rows[0][0]} {
			val := []string{"grid", "editor"}[i]
			if err := save(s, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "at", Val: key}, {Col: "day", Val: "2024-01-02"}}, Set: []db.KeyVal{{Col: "v", Val: val}}}); err != nil {
				t.Errorf("%q from the %s: %v", at, val, err)
			} else if got := one(t, s, "SELECT v FROM ev"); got != val {
				t.Errorf("%q from the %s: v = %v", at, val, got)
			}
		}
	}
	run(t, s, "DELETE FROM ev", "INSERT INTO ev VALUES ('2024-01-02', NULL, 'a'), ('2024-01-02 00:00:00', NULL, 'b')")
	if err := save(s, db.Change{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "at", Val: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)}}}); err == nil {
		t.Error("one time in two spellings: which row is meant is a guess")
	}
}

// A result shows the offset a date text has, also when it is the one of this machine, and the time of day in a DATE.
func TestDatesKeepOffsetAndTime(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("IST", 19800)
	defer func() { time.Local = old }()
	s, _ := open(t, nil)
	run(t, s, "CREATE TABLE off (id INTEGER PRIMARY KEY, at DATETIME, ts TIMESTAMP, day DATE)",
		"INSERT INTO off VALUES (1, '2024-01-02 03:04:05+05:30', '2024-01-02T03:04:05.125-02:00', '2024-01-02 03:04:05'), (2, '2024-01-02T03:04:05Z', '2024-01-02 03:04:05 +0200 CEST', '2024-01-02'), (3, '2024-01-02', NULL, '2024-01-02 00:00:00+05:30')")
	res, err := s.Exec(ctx, "SELECT at, ts, day FROM off ORDER BY id", 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"2024-01-02 03:04:05+05:30 | 2024-01-02 03:04:05.125-02:00 | 2024-01-02 03:04:05", "2024-01-02 03:04:05 | 2024-01-02 03:04:05+02:00 | 2024-01-02", "2024-01-02 00:00:00 | NULL | 2024-01-02 00:00:00+05:30"} {
		var got []string
		for _, v := range res.Rows[i] {
			got = append(got, db.FormatValue(v))
		}
		if g := strings.Join(got, " | "); g != want {
			t.Errorf("row %d: %s, want %s", i+1, g, want)
		}
	}
}

// Rows with AsStored keeps the filter, the order, the limit and the other columns of the plain query.
func TestRowsAsStored(t *testing.T) {
	s, _ := open(t, nil)
	q := db.RowQuery{ObjRef: db.ObjRef{Name: "books"}, Sort: []db.Sort{{Column: "published", Desc: true}}, Limit: 2, Offset: 0}
	plain, err := s.Rows(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.Rows[0][5].(time.Time); !ok {
		t.Errorf("exports rely on the parsed value: %T", plain.Rows[0][5])
	}
	q.AsStored = true
	got, err := s.Rows(ctx, q)
	if err != nil || len(got.Rows) != 2 || len(got.Columns) != len(plain.Columns) || got.Rows[0][5] != "2021-06-01 00:00:00" || got.Rows[1][5] != "2020-01-02 03:04:05" || got.Rows[0][7] != "gamma's" {
		t.Fatalf("%+v %v", got, err)
	}
	q.Columns = []string{"title", "published"}
	if got, err = s.Rows(ctx, q); err != nil || len(got.Columns) != 2 || got.Rows[1][1] != "2020-01-02 03:04:05" {
		t.Fatalf("%+v %v", got, err)
	}
}

// #66: a time written back is SQLite's text, not Go's "2024-01-02 03:04:05 +0000 UTC".
func TestTimesAreWrittenAsSQLiteText(t *testing.T) {
	s, _ := open(t, nil)
	run(t, s, "CREATE TABLE ev (id INTEGER PRIMARY KEY, at DATETIME, day DATE)")
	set := []db.KeyVal{{Col: "at", Val: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)}, {Col: "day", Val: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)}}
	if err := save(s, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: "ev"}, Set: set}); err != nil {
		t.Fatal(err)
	}
	if v := one(t, s, "SELECT at || '|' || day FROM ev"); v != "2024-01-02 03:04:05|2024-01-02" {
		t.Errorf("stored %v", v)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "UPDATE ev SET at = ?", Args: []any{time.Date(2024, 1, 2, 3, 4, 5, 120e6, time.FixedZone("", 7200))}}}); err != nil {
		t.Fatal(err)
	}
	if v := one(t, s, "SELECT at || '' FROM ev"); v != "2024-01-02 03:04:05.12+02:00" {
		t.Errorf("stored %v", v)
	}
}

// #89, #94
func TestBooleanAndAffectedCount(t *testing.T) {
	s, _ := open(t, nil)
	run(t, s, "CREATE TABLE f (id INTEGER PRIMARY KEY, ok BOOLEAN, tx TEXT)")
	r, err := s.Exec(ctx, "INSERT INTO f(id, tx) VALUES (50, 'returning'), (51, 'b')", 0)
	if err != nil || r.Affected != 2 || r.Message != "2 rows affected" {
		t.Errorf("%+v %v", r, err)
	}
	ref := db.ObjRef{Name: "f"}
	if err := save(s, db.Change{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(50)}}, Set: []db.KeyVal{{Col: "ok", Val: "true"}, {Col: "tx", Val: "true"}}}); err != nil {
		t.Fatal(err)
	}
	if v := one(t, s, "SELECT typeof(ok) || typeof(tx) || (SELECT count(*) FROM f WHERE ok) FROM f WHERE id = 50"); v != "integertext1" {
		t.Errorf("stored as %v", v)
	}
}

// #70: BEGIN without a pinned connection ends with its statement, also on the one connection of a :memory: database.
func TestUnpinnedBeginDoesNotBlockSaves(t *testing.T) {
	file, _ := open(t, nil)
	mem, err := drv{}.Open(ctx, config.Connection{Name: "m", Driver: config.SQLite, Database: ":memory:"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	run(t, mem, "CREATE TABLE authors (id INTEGER PRIMARY KEY, bio TEXT)", "INSERT INTO authors VALUES (1, 'none')")
	for name, s := range map[string]db.Session{"file": file, "memory": mem} {
		run(t, s, "BEGIN")
		if err := save(s, db.Change{Kind: db.Update, ObjRef: db.ObjRef{Name: "authors"}, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "bio", Val: "saved"}}}); err != nil {
			t.Errorf("%s: %v", name, err)
		} else if v := one(t, s, "SELECT bio FROM authors WHERE id = 1"); v != "saved" {
			t.Errorf("%s: %v", name, v)
		}
	}
}

// #71: every row is on exactly one page, whatever the sorted column repeats.
func TestSortedPagesShowEveryRowOnce(t *testing.T) {
	s, _ := open(t, nil)
	run(t, s, "CREATE TABLE p (id INTEGER PRIMARY KEY, kind INTEGER, pad TEXT)", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) INSERT INTO p SELECT i, i * 7 % 3, 'x' FROM n")
	got, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "p"}, Sort: []db.Sort{{Column: "kind", Desc: true}}, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(got.Rows); i++ {
		if a, b := got.Rows[i-1], got.Rows[i]; a[1] == b[1] && a[0].(int64) <= b[0].(int64) {
			t.Fatalf("rows %d and %d sort alike and are not in key order: %v %v", i-1, i, a, b)
		}
	}
}

// #438: a WITH that writes says how many rows it changed, as the same statement without the WITH does.
func TestWithWritesCount(t *testing.T) {
	s, _ := open(t, nil)
	run(t, s, "CREATE TABLE w (i INTEGER)")
	for _, c := range []struct {
		stmt     string
		affected int64
		rows     int
	}{
		{"WITH c(a) AS (VALUES (1), (2), (3)) INSERT INTO w SELECT a FROM c", 3, 0},
		{"WITH c AS (SELECT 1 a) UPDATE w SET i = i + 10 WHERE i > (SELECT a FROM c)", 2, 0},
		{"WITH c AS (SELECT 99 a) DELETE FROM w WHERE i = (SELECT a FROM c)", 0, 0},
		{"WITH c AS (SELECT 1 a) DELETE FROM w WHERE i = (SELECT a FROM c) RETURNING i", 0, 1},
		{"WITH c AS (SELECT 1 a) SELECT i copy FROM w, c", 0, 2},
	} {
		r, err := s.Exec(ctx, c.stmt, 0)
		if err != nil || r.Affected != c.affected || len(r.Rows) != c.rows || r.HasRows != (c.rows > 0) {
			t.Errorf("%s: %+v %v", c.stmt, r, err)
		}
	}
}

// #932: SQLite reads a text up to a NUL byte, and its driver answers one without a statement with no result.
func TestNulByteAloneIsNoCrash(t *testing.T) {
	s, _ := open(t, nil)
	for _, text := range []string{"\x00", "\x00select 1"} {
		if res, err := s.Exec(context.Background(), text, 10); err != nil || res.Affected != 0 {
			t.Errorf("%q: %+v, %v", text, res, err)
		}
	}
}
