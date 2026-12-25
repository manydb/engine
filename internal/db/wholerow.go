package db

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// WholeRows finds rows that were read with some columns only (cols, values in the order of cols) in full, the same page read with
// all of them. at[i] is the row of full that rows[i] is, or -1 when none has its values any more, or several have that differ in
// the columns that were left out.
func WholeRows(cols []string, rows [][]any, full *Result) (at []int) {
	at = make([]int, len(rows))
	place := make([]int, len(cols))
	for i, c := range cols {
		place[i] = slices.IndexFunc(full.Columns, func(f ResultColumn) bool { return f.Name == c })
	}
	id := func(row []any, place []int) string {
		var b strings.Builder
		for i := range cols {
			var v any
			if place == nil {
				v = row[i]
			} else if place[i] >= 0 { // a document field that no row holds is no column: NULL, as in the other read
				v = row[place[i]]
			}
			if IsNull(v) {
				b.WriteString("-")
			} else {
				b.WriteString(strconv.Quote(FormatValue(v)))
			}
		}
		return b.String()
	}
	found := map[string]int{}
	for i, r := range full.Rows {
		k := id(r, place)
		j, twice := found[k]
		if twice && (j < 0 || !slices.EqualFunc(full.Rows[j], r, func(a, b any) bool { return IsNull(a) == IsNull(b) && FormatValue(a) == FormatValue(b) })) {
			i = -1
		}
		found[k] = i
	}
	for i, r := range rows {
		j, ok := found[id(r, nil)]
		if !ok {
			j = -1
		}
		at[i] = j
	}
	return at
}

// EqualFilter is the filter column = value. A filter's value is text, which every server converts to the column's type;
// numbers and binary keys are written into the condition instead, as the text of a binary value is not the value. DynamoDB's
// raw condition is no SQL, and its filter knows the type of a key.
func EqualFilter(dialect string, kv KeyVal) Filter {
	d, _ := DialectFor(dialect)
	lit := ""
	switch v := kv.Val.(type) {
	case int64, uint64:
		lit = FormatValue(v)
	case string:
		if _, ok := shownNotUTF8(v); ok && (dialect == "sqlite" || dialect == "clickhouse") { // as a filter it finds the text of those bytes too
			lit = d.Literal(v)
		}
	case []byte:
		switch h := hex.EncodeToString(v); dialect {
		case "mysql", "sqlite":
			lit = "X'" + h + "'"
		case "mssql":
			lit = "0x" + h
		case "oracle":
			lit = "HEXTORAW('" + h + "')"
		case "duckdb":
			lit = "from_hex('" + h + "')"
		}
	}
	if lit != "" && dialect != "partiql" {
		return Filter{Column: RawColumn, Value: d.Quote(kv.Col) + " = " + lit, Enabled: true}
	}
	return Filter{Column: kv.Col, Op: "=", Value: FormatValue(kv.Val), Enabled: true}
}

// RestColumns says whether the table has columns that a result with the columns shown leaves out. The columns of documents
// are only a sample, so there it always may.
func RestColumns(caps Capabilities, cols []Column, shown []ResultColumn) bool {
	return caps.Document || slices.ContainsFunc(cols, func(c Column) bool {
		return !slices.ContainsFunc(shown, func(s ResultColumn) bool { return s.Name == c.Name })
	})
}

// WholeColumns is the RowQuery.Columns that reads all of cols but the Derived ones: their names when one is INVISIBLE, because
// SELECT * leaves it out, else none.
func WholeColumns(cols []Column) []string {
	if !LeavesOut(cols) {
		return nil
	}
	var names []string
	for _, c := range cols {
		if !c.Derived() {
			names = append(names, c.Name)
		}
	}
	return names
}

// LeavesOut says whether SELECT * leaves out a column that a whole row needs.
func LeavesOut(cols []Column) bool {
	return slices.ContainsFunc(cols, func(c Column) bool { return c.Invisible && !c.Derived() })
}

// ReadWhole reads rows of a query on one table again, by the table's key and with all of its columns; shown are the names of
// the columns that rows have. at is as for WholeRows: -1 for a row that is gone, or no longer has the values it was read with.
func ReadWhole(ctx context.Context, sess Session, ref ObjRef, cols []Column, shown []string, rows [][]any) (full *Result, at []int, err error) {
	var key []string
	var place []int
	for _, c := range cols {
		if c.RowKey() {
			key, place = append(key, c.Name), append(place, slices.Index(shown, c.Name))
		}
	}
	if len(key) == 0 || slices.Contains(place, -1) {
		return nil, nil, errors.New("the key of the rows is not known")
	}
	step := 1
	if len(key) == 1 { // k = 1 OR k = 2 ... : a filter set joins its filters one way only, so not with a composite key
		step = 100
	}
	dialect := sess.Caps().Dialect
	full = &Result{HasRows: true}
	for from := 0; from < len(rows); from += step {
		part := rows[from:min(from+step, len(rows))]
		fs := FilterSet{Or: step > 1}
		for _, r := range part {
			for i, k := range key {
				fs.Filters = append(fs.Filters, EqualFilter(dialect, KeyVal{Col: k, Val: r[place[i]]}))
			}
		}
		res, err := sess.Rows(ctx, RowQuery{ObjRef: ref, Filters: fs, Columns: WholeColumns(cols), Limit: len(part) + 1, Key: key, AsStored: true})
		if err != nil {
			return nil, nil, err
		}
		full.add(res)
	}
	id := func(row []any, place []int) string {
		parts := make([]string, len(place))
		for i, p := range place {
			parts[i] = strconv.Quote(FormatValue(row[p]))
		}
		return strings.Join(parts, ",")
	}
	in := func(name string) int {
		return slices.IndexFunc(full.Columns, func(f ResultColumn) bool { return f.Name == name })
	}
	fullKey, fullShown, found := make([]int, len(key)), make([]int, len(shown)), map[string]int{}
	for i, k := range key {
		fullKey[i] = in(k)
	}
	for i, c := range shown {
		fullShown[i] = in(c)
	}
	if !slices.Contains(fullKey, -1) {
		for i, r := range full.Rows {
			found[id(r, fullKey)] = i
		}
	}
	at = make([]int, len(rows))
	for i, r := range rows {
		j, ok := found[id(r, place)]
		for c, p := range fullShown {
			var now any // a document field that no row holds is no column: NULL
			if ok && p >= 0 {
				now = full.Rows[j][p]
			}
			_, parsed := r[c].(time.Time)
			_, text := now.(string) // SQLite: a query gives a date where AsStored gives the text of it, so those two are not compared
			ok = ok && IsNull(now) == IsNull(r[c]) && (parsed && text || FormatValue(now) == FormatValue(r[c]))
		}
		if at[i] = j; !ok {
			at[i] = -1
		}
	}
	return full, at, nil
}

// add puts the rows of more below those of r. Pages of documents can have other columns.
func (r *Result) add(more *Result) {
	place := make([]int, len(more.Columns))
	for i, c := range more.Columns {
		if place[i] = slices.IndexFunc(r.Columns, func(h ResultColumn) bool { return h.Name == c.Name }); place[i] < 0 {
			place[i], r.Columns = len(r.Columns), append(r.Columns, c)
			for j := range r.Rows {
				r.Rows[j] = append(r.Rows[j], nil)
			}
		}
	}
	for i, row := range more.Rows {
		out := make([]any, len(r.Columns))
		for j, v := range row {
			out[place[j]] = v
		}
		r.Rows = append(r.Rows, out)
		if i < len(more.Docs) {
			r.Docs = append(r.Docs, more.Docs[i])
		}
	}
}
