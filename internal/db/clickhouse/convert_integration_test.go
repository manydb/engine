package clickhouse

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

// change plans a change of the table's columns like the structure editor does and applies it.
func change(t *testing.T, s db.Session, table string, edit func([]db.Column)) ([]db.Statement, error) {
	t.Helper()
	ctx := context.Background()
	cols, err := s.Columns(ctx, db.ObjRef{Name: table, Kind: db.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	old := &db.TableDef{Name: table, Columns: cols}
	nw := &db.TableDef{Name: table, Columns: append([]db.Column(nil), cols...)}
	edit(nw.Columns)
	st, err := s.PlanTable(old, nw)
	if err != nil {
		t.Fatal(err)
	}
	return st, s.Apply(ctx, st)
}

func shape(t *testing.T, s db.Session, table string) string {
	t.Helper()
	cols, err := s.Columns(context.Background(), db.ObjRef{Name: table, Kind: db.KindTable})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, c := range cols {
		b.WriteString(c.Name + " " + c.Type + " " + c.Default + ", ")
	}
	return b.String()
}

func readAll(t *testing.T, s db.Session, table string, rows int) {
	t.Helper()
	res, err := s.Rows(context.Background(), db.RowQuery{ObjRef: db.ObjRef{Name: table, Kind: db.KindTable}, Limit: 10})
	if err != nil || len(res.Rows) != rows {
		t.Fatalf("the table cannot be read: %v", err)
	}
}

// A change of type that some value cannot follow is refused before anything is sent, the rename before it included.
func TestTypeChangeThatTheDataCannotFollow(t *testing.T) {
	s := open(t)
	n := tmpTable(t, s, "id UInt32, a Nullable(Int32), s String DEFAULT 'x', big Int64, al String ALIAS s")
	if _, err := s.Exec(context.Background(), "INSERT INTO "+n+" (id, a, s, big) VALUES (1, 5, '5', 1), (2, NULL, 'abc', 2)", 0); err != nil {
		t.Fatal(err)
	}
	was := shape(t, s, n)
	for name, c := range map[string]struct {
		edit func([]db.Column)
		want string
	}{
		"not null":            {func(c []db.Column) { c[1].Nullable = false }, "Cannot convert NULL"},
		"not null, renamed":   {func(c []db.Column) { c[1].Name, c[1].Nullable = "b", false }, "Cannot convert NULL"},
		"type":                {func(c []db.Column) { c[2].Type = "Int32" }, "Cannot parse string 'abc' as Int32"},
		"text to NULL":        {func(c []db.Column) { c[2].Type, c[2].Nullable = "Int32", true }, "abc, which would become NULL"},
		"the second of three": {func(c []db.Column) { c[3].Type, c[2].Type = "String", "Date" }, "Date"},
	} {
		st, err := change(t, s, n, c.edit)
		if err == nil || db.MayBePartial(s, st, err) || !strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if now := shape(t, s, n); now != was {
			t.Fatalf("%s: the table changed: %s", name, now)
		}
		readAll(t, s, n, 2)
	}
	if _, err := change(t, s, n, func(c []db.Column) {
		c[1].Type, c[3].Type, c[2].Nullable = "Nullable(String)", "String", true
	}); err != nil {
		t.Errorf("a change that fits: %v", err)
	}
	readAll(t, s, n, 2)
}

// What fails all the same, because a value came in between, is taken back; and a table that is already unreadable can
// be repaired in the structure editor.
func TestFailedTypeChangeIsTakenBack(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	n := tmpTable(t, s, "id UInt32, a Nullable(Int32), s String DEFAULT 'x'")
	st, err := change(t, s, n, func(c []db.Column) { c[1].Nullable, c[1].Default = false, "7" }) // no row yet: it fits
	if err != nil {
		t.Fatal(err)
	}
	if _, err := change(t, s, n, func(c []db.Column) {
		c[1].Type, c[1].Nullable, c[1].Default, c[1].HasDef = "Nullable(Int32)", true, "", false
	}); err != nil {
		t.Fatal(err)
	}
	was := shape(t, s, n)
	if _, err := s.Exec(ctx, "INSERT INTO "+n+" VALUES (1, NULL, 'abc')", 0); err != nil {
		t.Fatal(err)
	}
	conv := *st[0].Convert
	st[0].Convert = &conv
	conv.Ref.Name = "system_none" // the look before the change finds nothing to try
	if err := s.Apply(ctx, st); err == nil || !strings.Contains(err.Error(), "old type back") {
		t.Errorf("%v", err)
	}
	if now := shape(t, s, n); now != was {
		t.Errorf("%s, was %s", now, was)
	}
	readAll(t, s, n, 1)

	if _, err := s.Exec(ctx, "ALTER TABLE "+n+" MODIFY COLUMN s Int32", 0); err == nil {
		t.Fatal("the server took it")
	}
	if _, err := change(t, s, n, func(c []db.Column) { c[2].Type = "String" }); err != nil {
		t.Errorf("repair: %v", err)
	}
	readAll(t, s, n, 1)
}
