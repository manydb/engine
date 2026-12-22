package db

import (
	"fmt"
	"strings"
)

// Masked is what a masked value reads as (see guard). NULL stays NULL, so "is it set" is still visible.
const Masked = "••••••"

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
			if c >= len(r) || IsNull(r[c]) || r[c] == Masked {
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
