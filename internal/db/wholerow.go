package db

import (
	"slices"
	"strconv"
	"strings"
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
