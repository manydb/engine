package db

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

// Masked is what a masked value reads as (see guard). NULL stays NULL, so "is it set" is still visible.
const Masked = "••••••"

// HoldsMasked says whether v is the placeholder or a document with it inside, at any depth. Such a value is not what the
// database holds, so it must not be written, compared or logged.
func HoldsMasked(v any) bool {
	if IsNull(v) {
		return false
	}
	s := FormatValue(v)
	switch v.(type) {
	case JSONValue, DocValue: // a text in quotes
		var t string
		if json.Unmarshal([]byte(s), &t) == nil {
			s = t
		}
	}
	if s == Masked {
		return true
	}
	t := strings.TrimSpace(s)
	if t == "" || t[0] != '{' && t[0] != '[' || !strings.Contains(t, Masked) && !strings.Contains(t, `\u`) {
		return false
	}
	var doc any
	if json.Unmarshal([]byte(t), &doc) != nil { // a document in another notation (a PostgreSQL array)
		return strings.Contains(t, Masked)
	}
	return holdsMasked(doc)
}

func holdsMasked(v any) bool {
	switch x := v.(type) {
	case string:
		return x == Masked
	case []any:
		for _, e := range x {
			if holdsMasked(e) {
				return true
			}
		}
	case map[string]any:
		for _, e := range x {
			if holdsMasked(e) {
				return true
			}
		}
	}
	return false
}

// Grown is what NewRows has to remember from one page of a result to the next. The zero value is for a fresh result.
type Grown struct {
	owed map[string]int // rows the result shows that its present run has not brought yet, by rowID
}

// NewRows picks the rows of a later read that belong below old, the rows a result already shows, so that those keep
// their place (pending edits point at them). fresh is the next page, or with rerun the whole statement from row 1
// read again. key holds the columns that identify a row: a row that is already there is left out, whatever moved in
// between. Without a key, or when its values do not tell the rows apart (a masked key), the next page is all new, and of
// a second run the rows that old does not hold as often: engines answer it in another order (ClickHouse always does), so
// what old holds beyond them comes on a later page and is left out there.
func (g Grown) NewRows(old, fresh [][]any, key []int, rerun bool) ([][]any, Grown) {
	noKey := func() ([][]any, Grown) {
		if rerun {
			g = Grown{make(map[string]int, len(old))}
			for _, r := range old {
				g.owed[rowID(r)]++
			}
		}
		return g.unseen(fresh)
	}
	if len(key) == 0 {
		return noKey()
	}
	have := make(map[string]bool, len(old)+len(fresh))
	id := func(r []any) (string, bool) {
		vals := make([]any, len(key))
		for i, c := range key {
			if c >= len(r) || IsNull(r[c]) || HoldsMasked(r[c]) {
				return "", false
			}
			vals[i] = r[c]
		}
		return rowID(vals), true
	}
	for _, r := range old {
		k, ok := id(r)
		if !ok || have[k] {
			return noKey()
		}
		have[k] = true
	}
	var out [][]any
	seen := make(map[string]bool, len(fresh))
	for _, r := range fresh {
		k, ok := id(r)
		if !ok || seen[k] {
			return noKey()
		}
		seen[k] = true
		if !have[k] {
			out = append(out, r)
		}
	}
	return out, Grown{}
}

// rowID is one text for the values of a row.
func rowID(vals []any) string {
	var b strings.Builder
	for _, v := range vals {
		if IsNull(v) {
			b.WriteString("-:")
			continue
		}
		t := FormatValue(v)
		fmt.Fprintf(&b, "%d:%s", len(t), t)
	}
	return b.String()
}

// unseen is fresh less what is owed, and what is owed after it.
func (g Grown) unseen(fresh [][]any) (out [][]any, left Grown) {
	if len(g.owed) == 0 {
		return fresh, Grown{}
	}
	g.owed = maps.Clone(g.owed) // the caller may have to keep the old account
	for _, r := range fresh {
		k := rowID(r)
		switch n := g.owed[k]; n {
		case 0:
			out = append(out, r)
		case 1:
			delete(g.owed, k)
		default:
			g.owed[k] = n - 1
		}
	}
	return out, g
}

// StartsWith says whether the rows of a second run begin with old, the ones of the first.
func StartsWith(rows, old [][]any) bool {
	if len(rows) < len(old) {
		return false
	}
	for i, r := range old {
		if rowID(r) != rowID(rows[i]) {
			return false
		}
	}
	return true
}

// NewDocs is Result.Docs for the rows NewRows picked out of res.
func NewDocs(res *Result, picked [][]any) []string {
	if len(res.Docs) != len(res.Rows) || len(picked) == 0 || len(picked[0]) == 0 {
		return nil
	}
	at := make(map[*any]string, len(res.Rows))
	for i, r := range res.Rows {
		if len(r) > 0 {
			at[&r[0]] = res.Docs[i]
		}
	}
	docs := make([]string, len(picked))
	for i, r := range picked {
		docs[i] = at[&r[0]]
	}
	return docs
}
