package tools

import (
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
)

// DiffSort is the order in which a data diff reads both tables. The rows are matched by key in memory, so any order will do:
// Cassandra sorts only inside one partition, and its rows stay in the order of their tokens.
func DiffSort(dialect string, key []string) (sort []db.Sort) {
	if dialect == "cql" {
		return nil
	}
	for _, k := range key {
		sort = append(sort, db.Sort{Column: k})
	}
	return sort
}

// cqlSide is one table of a cqlDiff. A static column belongs to the partition, not to a row, so it is kept apart.
type cqlSide struct {
	rows, partitions *db.Result
	bare             map[string]bool // rows with nothing but their key
	static           map[string]bool // partitions with a static value
}

// cqlDiff is dataDiff for Cassandra, where a statement finds a row only by its whole primary key. Nothing is taken back when a
// statement is refused, so the deletes go last.
func cqlDiff(from, to *db.Result, pk []string, cols []db.Column, left *Unseen) (_ []db.Change, dup bool, err error) {
	key := primaryKey(cols)
	if len(pk) != len(key) || slices.ContainsFunc(key, func(k string) bool { return !slices.Contains(pk, k) }) {
		return nil, false, fmt.Errorf("Cassandra finds a row only by its whole primary key (%s): leave the key columns empty", strings.Join(key, ", "))
	}
	var partition, static, counters []string
	for _, c := range cols {
		switch c.Extra {
		case "static":
			static = append(static, c.Name)
		case "partition key":
			partition = append(partition, c.Name)
		}
		if c.Type == "counter" {
			counters = append(counters, c.Name)
		}
	}
	a, err := splitStatic(from, key, partition, static)
	if err != nil {
		return nil, false, err
	}
	b, err := splitStatic(to, key, partition, static)
	if err != nil {
		return nil, false, err
	}
	changes, _, err := dataDiff(a.partitions, b.partitions, partition, left)
	if err != nil {
		return nil, false, err
	}
	var out, deletes []db.Change
	gone := map[string]bool{} // deleted as a whole: without its rows a partition still has its static values
	for _, c := range changes {
		p := keyName(partition, c.Key)
		switch {
		case c.Kind == db.Delete && a.static[p]:
			gone[p] = true
			deletes = append(deletes, c)
		case c.Kind == db.Update, c.Kind == db.Insert && b.static[keyName(partition, c.Set)]:
			out = append(out, c)
		}
	}
	if changes, dup, err = dataDiff(a.rows, b.rows, key, left); err != nil {
		return nil, false, err
	}
	for _, c := range changes {
		switch {
		case c.Kind != db.Delete:
			out = append(out, c)
			if c.Kind == db.Update && b.bare[keyName(key, c.Key)] { // a row made by an UPDATE ends with its last value
				out = append(out, db.Change{Kind: db.Insert, Set: c.Key})
			}
		case !gone[keyName(partition, c.Key)]:
			deletes = append(deletes, c)
		}
	}
	if out = left.settle(append(out, deletes...)); len(out) > 0 && len(counters) > 0 {
		return nil, false, fmt.Errorf("the tables differ, but %s is a counter: Cassandra cannot set one to a value, so there is no plan that makes them the same", strings.Join(counters, ", "))
	}
	return out, dup, nil
}

// splitStatic takes the static columns out of the rows of r. A partition that has only those reads as a row whose clustering
// columns are NULL.
func splitStatic(r *db.Result, key, partition, static []string) (s cqlSide, err error) {
	s = cqlSide{&db.Result{}, &db.Result{}, map[string]bool{}, map[string]bool{}}
	var row, part []int // the columns of a row and of a partition
	for i, c := range r.Columns {
		if !slices.Contains(static, c.Name) {
			row, s.rows.Columns = append(row, i), append(s.rows.Columns, c)
		}
		if slices.Contains(static, c.Name) || slices.Contains(partition, c.Name) {
			part, s.partitions.Columns = append(part, i), append(s.partitions.Columns, c)
		}
	}
	for _, k := range key {
		if !slices.ContainsFunc(r.Columns, func(c db.ResultColumn) bool { return c.Name == k }) {
			return s, fmt.Errorf("both tables need the primary key column %s", k)
		}
	}
	pick := func(v []any, is []int) (out []any) {
		for _, i := range is {
			out = append(out, v[i])
		}
		return out
	}
	seen := map[string]string{}
	for _, v := range r.Rows {
		var kv []db.KeyVal
		null, bare := "", true
		for i, c := range r.Columns {
			kv = append(kv, db.KeyVal{Col: c.Name, Val: v[i]})
			switch {
			case slices.Contains(static, c.Name):
			case !slices.Contains(key, c.Name):
				bare = bare && v[i] == nil
			case v[i] == nil:
				null = c.Name
			}
		}
		if p, own := keyName(partition, kv), pick(v, part); len(static) > 0 {
			text := keyName(static, kv)
			if was, ok := seen[p]; !ok {
				seen[p] = text
				s.partitions.Rows = append(s.partitions.Rows, own)
				s.static[p] = slices.ContainsFunc(kv, func(x db.KeyVal) bool { return x.Val != nil && slices.Contains(static, x.Col) })
			} else if was != text {
				return s, fmt.Errorf("%s: static in the first table and not in the second, where a partition has several values", strings.Join(static, ", "))
			}
		}
		if null != "" {
			if !bare || len(static) == 0 || slices.Contains(partition, null) {
				return s, fmt.Errorf("a row has no value for the primary key column %s, so the tables cannot be compared", null)
			}
			continue // only static values
		}
		s.rows.Rows = append(s.rows.Rows, pick(v, row))
		if bare {
			s.bare[keyName(key, kv)] = true
		}
	}
	return s, nil
}

// keyName is one text for the values of the columns names in kv.
func keyName(names []string, kv []db.KeyVal) string {
	var out []string
	for _, n := range names {
		for _, v := range kv {
			if v.Col == n {
				out = append(out, cellText(v.Val))
			}
		}
	}
	return strings.Join(out, "\x01")
}
