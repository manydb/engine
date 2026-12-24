package db

import "strings"

// InsertRow is the row of values in the text of a planned INSERT, so that several of them can be written as one statement.
type InsertRow struct {
	Ref        ObjRef
	Vals       []KeyVal
	start, end int // of "(…)" in Statement.Text
}

// JoinsRow says that a and b are planned INSERTs which differ in their row of values only.
func JoinsRow(a, b Statement) bool {
	return a.Row != nil && b.Row != nil && a.Text[:a.Row.start] == b.Text[:b.Row.start] && a.Text[a.Row.end:] == b.Text[b.Row.end:]
}

// InsertInto is the text of a planned INSERT up to its VALUES, for a source of rows of another kind; ok is false when
// anything follows its row.
func InsertInto(st Statement) (into string, ok bool) {
	if st.Row == nil || st.Row.end != len(st.Text) {
		return "", false
	}
	return strings.CutSuffix(st.Text[:st.Row.start], "VALUES ")
}

// JoinRows writes planned INSERTs, each of which JoinsRow the first, as one statement: INSERT … VALUES (…), (…).
func JoinRows(d Dialect, stmts []Statement) Statement {
	if len(stmts) == 1 {
		return stmts[0]
	}
	first := stmts[0]
	return joinValues(d, first.Text[:first.Row.start], stmts, first.Text[first.Row.end:])
}

// JoinValues writes the rows of planned INSERTs behind another beginning: "INSERT INTO t (a, b) VALUES ".
func JoinValues(d Dialect, into string, stmts []Statement) Statement {
	return joinValues(d, into, stmts, "")
}

func joinValues(d Dialect, into string, stmts []Statement, end string) Statement {
	b := &builder{d: d}
	b.raw(into)
	for i, st := range stmts {
		if i > 0 {
			b.raw(", ")
		}
		b.row(st.Row.Vals)
	}
	b.raw(end)
	return Statement{Text: b.text.String(), Args: b.args, Display: b.disp.String()}
}

// ArgBytes is about how many bytes the values of a statement take.
func ArgBytes(st Statement) int {
	n := 0
	for _, a := range st.Args {
		switch x := a.(type) {
		case string:
			n += len(x)
		case []byte:
			n += len(x)
		}
		n += 8
	}
	return n
}

func (b *builder) row(vals []KeyVal) {
	b.raw("(")
	for i, kv := range vals {
		if i > 0 {
			b.raw(", ")
		}
		b.val(kv.Val)
	}
	b.raw(")")
}
