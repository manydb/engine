package db

import (
	"encoding/json"
	"fmt"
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

// NewRows picks the rows of a later read that belong below old, the rows a result already shows, so that those keep
// their place (pending edits point at them). fresh is the next page, or with rerun the whole statement from row 1
// read again. key holds the columns that identify a row: a row that is already there is left out, whatever moved in
// between. Without a key, or when its values do not tell the rows apart (a masked key), the position decides.
func NewRows(old, fresh [][]any, key []int, rerun bool) [][]any {
	byPlace := fresh
	if rerun {
		byPlace = fresh[min(len(old), len(fresh)):]
	}
	if len(key) == 0 {
		return byPlace
	}
	have := make(map[string]bool, len(old)+len(fresh))
	id := func(r []any) (string, bool) {
		var b strings.Builder
		for _, c := range key {
			if c >= len(r) || IsNull(r[c]) || HoldsMasked(r[c]) {
				return "", false
			}
			v := FormatValue(r[c])
			fmt.Fprintf(&b, "%d:%s", len(v), v)
		}
		return b.String(), true
	}
	for _, r := range old {
		k, ok := id(r)
		if !ok || have[k] {
			return byPlace
		}
		have[k] = true
	}
	var out [][]any
	seen := make(map[string]bool, len(fresh))
	for _, r := range fresh {
		k, ok := id(r)
		if !ok || seen[k] {
			return byPlace
		}
		seen[k] = true
		if !have[k] {
			out = append(out, r)
		}
	}
	return out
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
