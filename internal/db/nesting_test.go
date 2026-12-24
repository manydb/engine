package db

import (
	"os"
	"strings"
	"testing"
)

// No statement may fill the stack: that ends the program and nothing can recover from it (#627).
func TestDeepStatements(t *testing.T) {
	const n = 150_000
	for _, c := range []struct {
		name, dialect, stmt string
		deep                bool // refused
	}{
		{"parentheses", "postgres", strings.Repeat("(", n) + "select 1" + strings.Repeat(")", n), true},
		{"subqueries", "mysql", strings.Repeat("(select * from ", n) + "t" + strings.Repeat(") x", n), true},
		{"open", "duckdb", "select " + strings.Repeat("(", n), true},
		{"marks", "sqlite", strings.Repeat(BOM, 2_000_000) + "select 1", false},
		{"comments", "postgres", strings.Repeat("/*", n) + strings.Repeat("*/", n) + "select 1", false},
		{"calls", "mongo", "db" + strings.Repeat("()", n), true},
		{"members", "mongo", "db" + strings.Repeat(".a", n) + ".find()", true},
		{"indexes", "mongo", "db.a.find()" + strings.Repeat("[0]", n), true},
		{"templates", "mongo", "db" + strings.Repeat("``", n), true},
		{"sum", "mongo", "db.a.find({a: 1" + strings.Repeat("+1", n) + "})", true},
		{"in a loop", "mongo", "for (;;) { db" + strings.Repeat("()", n) + " }; 1", true},
		{"lists", "mongo", "db.a.find(" + strings.Repeat("[", n) + strings.Repeat("]", n) + ")", true},
		{"documents", "mongo", "db.a.find(" + strings.Repeat("{a:", n) + "1" + strings.Repeat("}", n) + ")", true},
	} {
		Split(c.dialect, c.stmt)
		read := IsReadOnly(c.dialect, c.stmt)
		EditableSelect(c.stmt, c.dialect)
		ResultSources(c.dialect, c.stmt, []string{"a"})
		MongoResultSources(c.stmt, func(string) bool { return false })
		MongoPlainDocument(c.stmt)
		if deep := TooDeep(c.dialect, c.stmt, true) != nil; deep != c.deep || deep && read && c.dialect == "mongo" {
			t.Errorf("%s: too deep %v, taken for a read %v", c.name, deep, read)
		}
	}
	list := "db.a.insertMany([" + strings.Repeat(`{a: 1.5, b: [1, "(,"], c: {d: -2}}, `, 100_000) + "])"
	if err := TooDeep("mongo", list, true); err != nil {
		t.Errorf("a long list is not deep: %v", err)
	}
	if s := Split("sqlite", BOM+BOM+"select 1; select 2"); len(s) != 2 || s[0].Start != 6 || s[1].Text != "select 2" {
		t.Errorf("marks: %+v", s)
	}
}

// A panic in what reads a statement costs the answer to this one, and its stack is in the crash log.
func TestPanicIsAnAnswer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dir)
	RegisterReadOnly("broken", func(string) bool { panic("a slip") })
	defer delete(readOnlyExtra, "broken")
	if IsReadOnly("broken", "select 1") {
		t.Error("a statement that could not be judged is no read")
	}
	if b, err := os.ReadFile(dir + "/manydb/crash.log"); err != nil || !strings.Contains(string(b), "a slip") {
		t.Errorf("crash log: %q %v", b, err)
	}
}
