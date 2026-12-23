package db

// InsertRow is the row of values in the text of a planned INSERT, so that several of them can be written as one statement.
type InsertRow struct {
	Vals       []KeyVal
	start, end int // of "(…)" in Statement.Text
}

// JoinsRow says that a and b are planned INSERTs which differ in their row of values only.
func JoinsRow(a, b Statement) bool {
	return a.Row != nil && b.Row != nil && a.Text[:a.Row.start] == b.Text[:b.Row.start] && a.Text[a.Row.end:] == b.Text[b.Row.end:]
}

// JoinRows writes planned INSERTs, each of which JoinsRow the first, as one statement: INSERT … VALUES (…), (…).
func JoinRows(d Dialect, stmts []Statement) Statement {
	if len(stmts) == 1 {
		return stmts[0]
	}
	first := stmts[0]
	b := &builder{d: d}
	b.raw(first.Text[:first.Row.start])
	for i, st := range stmts {
		if i > 0 {
			b.raw(", ")
		}
		b.row(st.Row.Vals)
	}
	b.raw(first.Text[first.Row.end:])
	return Statement{Text: b.text.String(), Args: b.args, Display: b.disp.String()}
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
