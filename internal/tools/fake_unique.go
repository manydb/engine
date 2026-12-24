package tools

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
)

// draw is where fakeValue gets its numbers from: at random, or, when counting, from the digits of k. Every k below size gives
// another value then, and size is how many a type has.
type draw struct {
	*rand.Rand
	counting bool
	k, size  int64
}

const maxSize = 1 << 40

func (d *draw) IntN(n int) int {
	if !d.counting {
		return d.Rand.IntN(n)
	}
	if d.size = min(d.size, maxSize); int64(n) > maxSize/d.size {
		d.size = maxSize
	} else {
		d.size *= int64(n)
	}
	v := d.k % int64(n)
	d.k /= int64(n)
	return int(v)
}

// 32 random bits or more, as in a UUID, do not come twice.
func (d *draw) Uint32() uint32 { d.size = maxSize; return d.Rand.Uint32() }
func (d *draw) Uint64() uint64 { d.size = maxSize; return d.Rand.Uint64() }

// wide is n, or all when the values have to differ and need more room.
func (d *draw) wide(n, all int) int {
	if d.counting {
		return all
	}
	return n
}

// roomy is the number of values from which on one column is enough to tell the rows of a unique key apart.
const roomy = 1_000_000

// distinct makes the values of cols, whose keys (unique indexes, the primary key) have to be new in each row.
type distinct struct {
	cols             []int
	keys             []uniqueKey
	size, start, try int64
}

type uniqueKey struct {
	cols []int
	seen map[string]bool
}

var (
	prefixLen = regexp.MustCompile(`^\((\d+)\)`)
	sqlName   = regexp.MustCompile(`[\pL_][\pL\pN_$]*`)
)

// uniqueKeys are the columns of cols that have to differ from row to row: the primary key and each unique index. cols gets the
// length that an index looks at. A key that the server fills, or that a NULL or an expression keeps from being judged, is left
// out; missing names a field of a document that a unique index covers and that fake data leaves out.
func uniqueKeys(dialect string, cols []db.Column, idxs []db.Index, size func(int) (int64, bool)) (keys [][]int, missing string) {
	at := func(name string) int { return slices.IndexFunc(cols, func(c db.Column) bool { return c.Name == name }) }
	add := func(key []int, nice bool) { // nice: rows may share the key, so it is no reason to refuse any
		slices.Sort(key)
		key = slices.Compact(key)
		var own []int
		for _, i := range key {
			c := cols[i]
			if serverFills(dialect, c) {
				if !c.HasDef || strings.Contains(c.Default, "(") || c.Generated() || c.Default == "" {
					nice = true // it numbers the rows itself
				}
				continue // the same value in each row
			}
			if _, ok := size(i); !ok { // no value: NULL, or the field is left out
				return
			}
			own = append(own, i)
		}
		if len(own) > 0 && (!nice || slices.ContainsFunc(own, func(i int) bool { s, _ := size(i); return s >= roomy })) {
			keys = append(keys, own)
		}
	}
	var pk []int
	for i, c := range cols {
		if c.PK {
			pk = append(pk, i)
		}
	}
	add(pk, slices.ContainsFunc(pk, func(i int) bool { return cols[i].KeyNotUnique })) // ClickHouse
	for _, ix := range idxs {
		if !ix.Unique || ix.Primary {
			continue
		}
		var key []int
		left := ""
		for _, entry := range ix.Columns {
			i := at(entry)
			if i < 0 {
				base, rest := db.KeyPart(entry)
				if i = at(base); i >= 0 {
					if m := prefixLen.FindStringSubmatch(rest); m != nil {
						cols[i].Type = "varchar(" + m[1] + ")"
					}
				}
			}
			if i >= 0 {
				if _, ok := size(i); !ok && db.DocumentJSON(dialect) {
					left = entry
					continue
				}
				key = append(key, i)
				continue
			}
			if db.DocumentJSON(dialect) {
				left = entry
				continue
			}
			for _, w := range sqlName.FindAllString(entry, -1) { // lower(email)
				if i := at(w); i >= 0 {
					key = append(key, i)
				}
			}
		}
		if len(key) > 0 {
			add(key, false)
		} else if left != "" && ix.Condition == "" {
			missing = left
		}
	}
	return keys, missing
}

// distinctOf puts keys that share a column together. The bigger ones come last, so that a key with a column that is unique
// already needs nothing more.
func distinctOf(keys [][]int, size func(int) (int64, bool), n int, seed int64) []*distinct {
	slices.SortStableFunc(keys, func(a, b []int) int { return cmp.Compare(len(a), len(b)) })
	var out []*distinct
	alone := map[int]bool{}
	for _, key := range keys {
		if slices.ContainsFunc(key, func(i int) bool { return alone[i] }) {
			continue
		}
		if i := slices.IndexFunc(key, func(i int) bool { s, _ := size(i); return s >= roomy }); i >= 0 {
			key = key[i : i+1]
		}
		if len(key) == 1 {
			alone[key[0]] = true
		}
		d := &distinct{cols: key, keys: []uniqueKey{{key, map[string]bool{}}}}
		out = slices.DeleteFunc(out, func(o *distinct) bool {
			if !slices.ContainsFunc(o.cols, func(i int) bool { return slices.Contains(d.cols, i) }) {
				return false
			}
			d.cols, d.keys = append(slices.Clone(d.cols), o.cols...), append(d.keys, o.keys...)
			slices.Sort(d.cols)
			d.cols = slices.Compact(d.cols)
			return true
		})
		out = append(out, d)
	}
	for _, d := range out {
		d.size = 1
		for _, i := range d.cols {
			s, _ := size(i)
			d.size = min(maxSize/d.size, s) * d.size
		}
		// a seeded offset keeps clear of the 1..N ids a table usually already has
		d.start = pkBase(min(d.size, 1<<31)-1, n, seed) + 1
	}
	return out
}

// next sets the columns of d in vals to values that no row has yet, false when there are none left.
func (d *distinct) next(vals []any, value func(i int, r *draw) any, rng *rand.Rand) bool {
	for ; d.try < min(d.size, 5*roomy); d.try++ {
		r := &draw{Rand: rng, counting: true, k: (d.start + d.try) % d.size, size: 1}
		for _, i := range d.cols {
			vals[i] = value(i, r)
		}
		is := make([]string, len(d.keys))
		used := false
		for j, k := range d.keys {
			is[j] = k.of(func(i int) any { return vals[i] })
			used = used || k.seen[is[j]]
		}
		if !used {
			for j, k := range d.keys {
				k.seen[is[j]] = true
			}
			d.try++
			return true
		}
	}
	return false
}

func (k uniqueKey) of(val func(i int) any) string {
	parts := make([]string, len(k.cols))
	for j, i := range k.cols {
		parts[j] = sameKey(val(i))
	}
	return strings.Join(parts, "\x00")
}

// sameKey is the same for two values that a unique index may take for one: it does not tell a from A or 1.50 from 1.5.
func sameKey(v any) string {
	if t, ok := v.(time.Time); ok {
		return strings.TrimSuffix(t.UTC().Format(time.DateTime), " 00:00:00")
	}
	s := strings.ToLower(strings.TrimRight(db.FormatValue(v), " "))
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	switch s {
	case "true":
		return "1"
	case "false":
		return "0"
	}
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' && s[13] == ':' { // a time as text
		s = s[:10] + " " + s[11:19]
	}
	return strings.TrimSuffix(s, " 00:00:00")
}

// maxTaken is how many rows of a table are read to see which values its unique keys have.
// shortcut: in a bigger table a value that is not among them can still be met, and the server refuses it.
const maxTaken = 50_000

// taken marks the values that the table has. What cannot be read is left to the server.
func taken(ctx context.Context, sess db.Session, ref db.ObjRef, cols []db.Column, ds []*distinct) {
	var names []string
	for _, d := range ds {
		for _, i := range d.cols {
			if !slices.Contains(names, cols[i].Name) {
				names = append(names, cols[i].Name)
			}
		}
	}
	if len(names) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := sess.Rows(ctx, db.RowQuery{ObjRef: ref, Columns: names, Limit: maxTaken})
	if err != nil {
		return
	}
	at := make([]int, len(cols))
	for i, c := range cols {
		at[i] = slices.IndexFunc(res.Columns, func(o db.ResultColumn) bool { return o.Name == c.Name })
	}
	for _, d := range ds {
		for _, k := range d.keys {
			if slices.ContainsFunc(k.cols, func(i int) bool { return at[i] < 0 }) {
				continue
			}
			for _, row := range res.Rows {
				k.seen[k.of(func(i int) any { return row[at[i]] })] = true
			}
		}
	}
}

// full is the error for a table that takes only rows more of the n that were asked for.
func (d *distinct) full(table string, cols []db.Column, rows, n int) error {
	names := make([]string, len(d.cols))
	for j, i := range d.cols {
		names[j] = cols[i].Name
	}
	what := "column " + names[0] + " has"
	if len(names) > 1 {
		what = "columns " + strings.Join(names, ", ") + " have"
	}
	room := fmt.Sprintf("only %d more", rows)
	if rows == 0 {
		room = "no more"
	}
	return fmt.Errorf("%d rows do not fit into %s: %s to be unique, and there are values for %s", n, table, what, room)
}
