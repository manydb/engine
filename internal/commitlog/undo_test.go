package commitlog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/store"
)

// commit sends changes the way both UIs do and returns the history entry they write.
func commit(t *testing.T, s db.Session, changes ...db.Change) store.HistoryEntry {
	t.Helper()
	stmts, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	r := Before(bg, s, changes, false)
	if err := s.Apply(bg, stmts); err != nil {
		t.Fatalf("%v\n%s", err, stmts[0].Shown())
	}
	r.After(bg, s)
	return store.HistoryEntry{Database: s.CurrentDatabase(), Source: "gui", Original: r.String()}
}

func dump(t *testing.T, s db.Session, table string) string {
	t.Helper()
	res, err := s.Rows(bg, db.RowQuery{ObjRef: db.ObjRef{Schema: s.CurrentSchema(), Name: table}})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%#v", res.Rows)
}

// undoOK undoes e and returns the warnings and the entry of the undo's own commit.
func undoOK(t *testing.T, s db.Session, e store.HistoryEntry) (string, store.HistoryEntry) {
	t.Helper()
	cs, warn, err := Undo(bg, s, e)
	if err != nil {
		t.Fatalf("%v\n%s", err, e.Original)
	}
	return strings.Join(warn, "\n"), commit(t, s, cs...)
}

func undoErr(t *testing.T, s db.Session, e store.HistoryEntry, want string) {
	t.Helper()
	if cs, _, err := Undo(bg, s, e); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("want an error with %q, got %v (%d changes)", want, err, len(cs))
	}
}

func exec(t *testing.T, s db.Session, q string) {
	t.Helper()
	if _, err := s.Exec(context.Background(), q, 0); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

const people = "CREATE TABLE p (id INTEGER PRIMARY KEY, name TEXT, note TEXT DEFAULT 'd', pic BLOB, len INTEGER GENERATED ALWAYS AS (length(name)) VIRTUAL)"

func TestUndoRestoresEveryKindOfChange(t *testing.T) {
	s := open(t, nil, people, "INSERT INTO p(id,name,note,pic) VALUES (1,'ann',NULL,X'00ff'),(2,'bob','NULL',NULL),(3,'cy','c',NULL)")
	before := dump(t, s, "p")
	e := commit(t, s,
		change(db.Delete, "p", key("id", int64(2)), nil),
		change(db.Update, "p", key("id", int64(1)), key("name", "X", "note", "now set", "pic", db.Null)),
		change(db.Update, "p", key("id", int64(3)), key("id", "30")), // the key itself
		change(db.Insert, "p", nil, key("id", "2", "name", "new two")),
		change(db.Insert, "p", nil, key("id", "9", "name", "nine")))
	after := dump(t, s, "p")
	warn, back := undoOK(t, s, e)
	if got := dump(t, s, "p"); got != before {
		t.Errorf("undo left\n%s\nwant\n%s", got, before)
	}
	if strings.Contains(warn, "changed since") || !strings.HasPrefix(warn, "Only the rows deleted") || Done("x", []string{warn}) != "commit undone: x" {
		t.Errorf("warnings %q", warn)
	}
	if undoOK(t, s, back); dump(t, s, "p") != after {
		t.Error("an undo is a commit like any other and can be undone")
	}
}

func TestUndoWarnsAboutNewerChanges(t *testing.T) {
	setup := []string{people, "INSERT INTO p(id,name) VALUES (1,'ann'),(2,'bob'),(3,'cy')"}
	s := open(t, nil, setup...)
	e := commit(t, s, change(db.Update, "p", key("id", int64(1)), key("name", "X")), change(db.Update, "p", key("id", int64(2)), key("name", "Y")),
		change(db.Delete, "p", key("id", int64(3)), nil), change(db.Insert, "p", nil, key("id", "9", "name", "nine")))
	exec(t, s, "UPDATE p SET note = 'other column' WHERE id = 1")
	if _, warn, _ := Undo(bg, s, e); strings.Contains(strings.Join(warn, "\n"), "since the commit") {
		t.Errorf("a column the undo leaves alone is no conflict: %q", warn)
	}
	exec(t, s, "UPDATE p SET name = 'newer' WHERE id IN (1, 9)")
	exec(t, s, "DELETE FROM p WHERE id = 2")
	exec(t, s, "INSERT INTO p(id,name) VALUES (3,'again')")
	cs, w, err := Undo(bg, s, e)
	warn := strings.Join(w, "\n")
	for _, want := range []string{"Only a part of this commit can be undone: 2 of 4 changed rows cannot be put back", "p row id=1 has changed since the commit (name). Undo overwrites", "p row id=9 has changed since the commit (name, len). Undo deletes", "p row id=2 no longer exists", "p row id=3 exists again"} {
		if !strings.Contains(warn, want) {
			t.Errorf("missing %q in %q", want, warn)
		}
	}
	if err != nil || len(cs) != 2 {
		t.Errorf("%v %v", cs, err)
	}
	if got := Done("1 updated, 1 deleted", w); got != "commit undone in part: 1 updated, 1 deleted; 2 of 4 changed rows cannot be put back and stay as they are now" {
		t.Errorf("said %q", got)
	}
	s = open(t, nil, setup...)
	e = commit(t, s, change(db.Update, "p", key("id", int64(1)), key("name", "X")))
	undoOK(t, s, e)
	undoErr(t, s, e, "already has its old values")
}

func TestUndoRefusals(t *testing.T) {
	s := open(t, []string{"p.note"}, people, "INSERT INTO p(id,name,note) VALUES (1,'ann','secret'),(2,'bob','x')", "CREATE TABLE k (a TEXT)", "INSERT INTO k VALUES ('1')")
	undoErr(t, s, commit(t, s, change(db.Insert, "p", nil, key("name", "auto"))), "its key was generated")
	undoErr(t, s, commit(t, s, change(db.Insert, "p", nil, key("id", db.Expr("40+2"), "name", "x"))), "set by an expression")
	undoErr(t, s, commit(t, s, change(db.Delete, "k", key("a", "1"), nil)), "no unique key")
	undoErr(t, s, commit(t, s, change(db.Update, "p", key("id", int64(1)), key("note", "typed"))), "column note is masked")
	undoErr(t, s, commit(t, s, change(db.Delete, "p", key("id", int64(1)), nil)), "column note is masked")
	ok := commit(t, s, change(db.Update, "p", key("id", int64(2)), key("name", "X")))
	for _, c := range []struct {
		edit func(*store.HistoryEntry)
		want string
	}{
		{func(e *store.HistoryEntry) { e.Database = "elsewhere" }, `"elsewhere"`},
		{func(e *store.HistoryEntry) { e.Source = "editor" }, "committed from a grid"},
		{func(e *store.HistoryEntry) { e.Original = "" }, "log_original_values"},
		{func(e *store.HistoryEntry) { e.Original = "update p,id\n,1\n" }, "older version"},
		{func(e *store.HistoryEntry) { e.Original = `{"v":9,"rows":[]}` }, "format 9"},
		{func(e *store.HistoryEntry) { e.Original = `{"v":1,"rows":[null]}` }, "no rows"},
		{func(e *store.HistoryEntry) { e.Original = `{"v":1,"more":3,"rows":[]}` }, "too large to undo: 3"},
		{func(e *store.HistoryEntry) { e.Original = `{"v":1,"rows":[{"op":"boom","table":"p"}]}` }, "unknown change"},
	} {
		e := ok
		c.edit(&e)
		undoErr(t, s, e, c.want)
	}
	undoOK(t, s, ok) // the mask on another column is no obstacle
}

type slowSess struct{ db.Session }

func (s slowSess) Columns(ctx context.Context, _ db.ObjRef) ([]db.Column, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The log gives up on a slow server rather than hold the commit up, and the undo says so.
func TestUndoSaysTheReadWasSlow(t *testing.T) {
	s := open(t, nil, people, "INSERT INTO p(id,name) VALUES (1,'ann')")
	ctx, cancel := context.WithTimeout(bg, 10*time.Millisecond)
	defer cancel()
	r := Before(ctx, slowSess{s}, []db.Change{change(db.Update, "p", key("id", int64(1)), key("name", "x"))}, false)
	e := store.HistoryEntry{Database: s.CurrentDatabase(), Source: "gui", Original: r.String()}
	if _, _, err := Undo(bg, s, e); err == nil || !strings.Contains(err.Error(), noteSlow) {
		t.Errorf("err = %v", err)
	}
}

// #66: SQLite keeps dates as text in many spellings, and an undo puts back the one that was there.
func TestUndoRestoresDateText(t *testing.T) {
	s := open(t, nil, "CREATE TABLE d (at DATETIME PRIMARY KEY, day DATE, v TEXT)",
		"INSERT INTO d VALUES ('2024-01-02 03:04:05', '2024-01-02', 'a'), ('2024-01-02T03:04:06Z', '2024-01-02', 'b'), ('2024-01-02 03:04', NULL, 'c')")
	text := func() string {
		res, err := s.Exec(bg, "SELECT at || '|' || coalesce(day, '-') || '|' || v FROM d ORDER BY v", 0)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(res.Rows)
	}
	before := text()
	e := commit(t, s, change(db.Delete, "d", key("at", "2024-01-02 03:04:05"), nil), change(db.Delete, "d", key("at", "2024-01-02T03:04:06Z"), nil),
		change(db.Update, "d", key("at", "2024-01-02 03:04"), key("v", "x")))
	undoOK(t, s, e)
	if got := text(); got != before {
		t.Errorf("got  %s\nwant %s", got, before)
	}
}
