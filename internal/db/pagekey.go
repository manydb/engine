package db

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PageKey says where a page of a table begins, or ends, by the key of the row next to it. OFFSET n reads the n rows before
// a page again, and after an insert or a delete it names other rows; the key does neither. Result.Beside makes one,
// ReadPage reads by it.
type PageKey struct {
	Order []Sort // all that the rows are sorted by: the columns of a unique key that holds no NULL, in any order and direction
	Key   []any  // the values of these columns in the row next to the page
	Back  bool   // the page ends before that row, else it begins after it
}

// Walked is what ReadPage knows of a page it read by its PageKey.
type Walked struct {
	Offset int  `json:"offset"` // how many rows are before the page, as far as anybody counted; 0 only for the first page
	More   bool `json:"more"`   // rows follow the page
}

// Beside is where the page after this one begins or, with back, where the one before it ends. nil: only OFFSET finds it.
func (r *Result) Beside(back bool) *PageKey {
	if len(r.Order) == 0 || len(r.Rows) == 0 {
		return nil
	}
	n := len(r.Rows) - 1
	if back {
		n = 0
	}
	k := &PageKey{Order: r.Order, Back: back}
	for _, s := range r.Order {
		v, ok := r.keyValue(n, s.Column)
		if !ok {
			return nil
		}
		k.Key = append(k.Key, v)
	}
	return k
}

// keyValue is a cell of the key of row n, when its order can be asked for: not NULL, masked or rounded.
func (r *Result) keyValue(n int, col string) (any, bool) {
	if len(r.Docs) == len(r.Rows) { // the cell of an _id does not say its type, the document does
		var doc map[string]json.RawMessage
		if json.Unmarshal([]byte(r.Docs[n]), &doc) != nil || doc[col] == nil {
			return nil, false
		}
		id := string(doc[col])
		return id, !strings.Contains(id, Masked)
	}
	i := slices.IndexFunc(r.Columns, func(c ResultColumn) bool { return c.Name == col })
	if i < 0 || HoldsMasked(r.Rows[n][i]) {
		return nil, false
	}
	switch v := r.Rows[n][i].(type) {
	case int64, uint64, string, []byte, time.Time:
		return v, true
	}
	return nil, false
}

// walkTypes are the column types whose values, as Rows reads them, compare on the server in the order it sorts them in.
// Not here: floats (rounded), MySQL's ENUM and SET (sorted by number, compared as text), its DECIMAL (compared with a text
// as a double) and its TIMESTAMP (an hour comes twice a year).
var walkTypes = map[string][]string{
	"postgres": {"int2", "int4", "int8", "numeric", "text", "varchar", "bpchar", "uuid", "date", "timestamp", "timestamptz", "bytea"},
	"mysql":    {"tinyint", "smallint", "mediumint", "int", "bigint", "char", "varchar", "binary", "varbinary", "date", "datetime"},
	"sqlite":   {"integer", "int", "bigint", "smallint", "text", "varchar", "char"},
	"duckdb":   {"tinyint", "smallint", "integer", "bigint", "utinyint", "usmallint", "uinteger", "ubigint", "varchar", "uuid", "date", "timestamp"},
}

func walkable(dialect, typ string) bool {
	typ, _, _ = strings.Cut(strings.ToLower(typ), "(")
	typ = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(typ), "unsigned "), " unsigned"))
	return slices.Contains(walkTypes[dialect], typ)
}

// order is what BuildSelect sorts the rows of q by, but for a Tie.
func (q RowQuery) order(d Dialect) []Sort {
	sort := slices.Clip(q.Sort)
	// LIMIT/OFFSET over an unordered scan, or among rows that sort alike, shows a row twice or not at all: the key, or
	// the row's address, settles the order. It follows the last column's direction, so that an index on that column still serves both.
	if len(sort) == 0 || d.Name != "cql" {
		desc := len(sort) > 0 && sort[len(sort)-1].Desc
		for _, k := range q.Key {
			if !slices.ContainsFunc(q.Sort, func(s Sort) bool { return s.Column == k }) {
				sort = append(sort, Sort{Column: k, Desc: desc})
			}
		}
	}
	return sort
}

// KeyOrder is for the drivers: the order of q when that is the order of its Key alone, else nil. unique: the Key is one that the
// server enforces, without NULL. It drops a q.At that belongs to another order: the table has another key by now.
func (q *RowQuery) KeyOrder(d Dialect, unique bool) []Sort {
	order := q.order(d)
	if !unique || q.Limit <= 0 || len(q.Key) == 0 || len(order) != len(q.Key) {
		order = nil
	}
	if q.At != nil && (order == nil || !slices.Equal(q.At.Order, order) || len(q.At.Key) != len(order)) {
		q.At = nil
	}
	return order
}

// Ordered is for the drivers: it notes in the page r that was read for q that its rows are in order (see KeyOrder).
func (r *Result) Ordered(d Dialect, q RowQuery, order []Sort) {
	if q.At != nil {
		r.Walked = &Walked{}
	}
	for _, s := range order {
		i := slices.IndexFunc(r.Columns, func(c ResultColumn) bool { return c.Name == s.Column })
		if i < 0 || !walkable(d.Name, r.Columns[i].Type) {
			return
		}
	}
	r.Order = order
}

// after is the condition for the rows on the asked side of k, in the server's own order.
func (k *PageKey) after(d Dialect, param func(col string, v any) string) string {
	op := func(i int) string {
		if k.Order[i].Desc != k.Back {
			return " < "
		}
		return " > "
	}
	name := func(i int) string { return d.Quote(k.Order[i].Column) }
	last := len(k.Order) - 1
	if last == 0 {
		return name(0) + op(0) + param(k.Order[0].Column, k.Key[0])
	}
	mixed := slices.ContainsFunc(k.Order, func(s Sort) bool { return s.Desc != k.Order[0].Desc })
	if d.Name != "mysql" && !mixed { // MySQL uses no index for the start of a row comparison, the others none for the long form
		names, vals := make([]string, last+1), make([]string, last+1)
		for i := range k.Order {
			names[i], vals[i] = name(i), param(k.Order[i].Column, k.Key[i])
		}
		return "(" + strings.Join(names, ", ") + ")" + op(0) + "(" + strings.Join(vals, ", ") + ")"
	}
	var b strings.Builder
	for i := range k.Order {
		c := k.Order[i].Column
		b.WriteString("(" + name(i) + op(i) + param(c, k.Key[i]))
		if i < last {
			b.WriteString(" OR " + name(i) + " = " + param(c, k.Key[i]) + " AND ")
		}
	}
	return b.String() + strings.Repeat(")", last+1)
}

// ReadPage is sess.Rows for one page of a table. With q.At the page is found by that key, and q.Offset is only the number of
// its first row; where the engine cannot do that (or no longer: the key has changed) it is the page at q.Offset, and
// Walked is nil. The same q names the same page each time, whatever was added or deleted before it.
func ReadPage(ctx context.Context, sess Session, q RowQuery) (*Result, error) {
	if q.At == nil || q.Limit <= 0 {
		q.At = nil
		return sess.Rows(ctx, q)
	}
	limit := q.Limit
	q.Limit++ // the row too many says whether there are more
	res, err := sess.Rows(ctx, q)
	q.Limit = limit
	if err != nil && ctx.Err() == nil { // a server that takes no such condition still has the page
		q.At = nil
		if plain, perr := sess.Rows(ctx, q); perr == nil {
			return plain, nil
		}
	}
	if err != nil {
		return nil, err
	}
	more := len(res.Rows) > limit
	docs := len(res.Docs) == len(res.Rows)
	if more {
		res.Rows = res.Rows[:limit]
		if docs {
			res.Docs = res.Docs[:limit]
		}
	}
	if res.Walked == nil {
		return res, nil
	}
	if !q.At.Back {
		res.Walked.Offset, res.Walked.More = max(1, q.Offset), more
		return res, nil
	}
	if !more && len(res.Rows) < limit { // the start of the table, and fewer rows than were counted before it
		q.At, q.Offset = nil, 0
		if res, err = sess.Rows(ctx, q); err == nil {
			res.Walked = &Walked{More: len(res.Rows) >= limit}
		}
		return res, err
	}
	slices.Reverse(res.Rows)
	if docs {
		slices.Reverse(res.Docs)
	}
	res.Walked.More = true
	if more { // rows were added before it: it is not the first page yet
		res.Walked.Offset = max(1, q.Offset)
	}
	return res, nil
}

// pageKeyJSON is a PageKey as Text writes it. A value is its type and its text.
type pageKeyJSON struct {
	O []Sort
	K []keyJSON
	B bool `json:",omitempty"`
}

type keyJSON struct {
	T string `json:",omitempty"` // i, u, b, t, d (a day); "" is a string
	V []byte
}

// Text is k for a client that sends it back with ParsePageKey, "" for nil.
func (k *PageKey) Text() string {
	if k == nil {
		return ""
	}
	out := pageKeyJSON{O: k.Order, B: k.Back}
	for _, v := range k.Key {
		j := keyJSON{V: []byte(FormatValue(v))}
		switch x := v.(type) {
		case int64:
			j.T = "i"
		case uint64:
			j.T = "u"
		case []byte:
			j.T, j.V = "b", x
		case time.Time:
			if j.T = "t"; IsDay(x) {
				j.T = "d"
			}
			j.V = []byte(x.Format(time.RFC3339Nano))
		case string:
			j.V = []byte(x)
		}
		out.K = append(out.K, j)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// ParsePageKey reads what Text wrote. "" is nil, and so is a text it does not know: the page is then found by its offset.
func ParsePageKey(text string) *PageKey {
	var in pageKeyJSON
	if text == "" || json.Unmarshal([]byte(text), &in) != nil || len(in.K) == 0 || len(in.K) != len(in.O) {
		return nil
	}
	k := &PageKey{Order: in.O, Back: in.B}
	for _, j := range in.K {
		var v any
		var err error
		switch s := string(j.V); j.T {
		case "":
			v = s
		case "i":
			v, err = strconv.ParseInt(s, 10, 64)
		case "u":
			v, err = strconv.ParseUint(s, 10, 64)
		case "b":
			v = j.V
		case "t", "d":
			var t time.Time
			if t, err = time.Parse(time.RFC3339Nano, s); j.T == "d" {
				t = Day(t)
			}
			v = t
		default:
			return nil
		}
		if err != nil {
			return nil
		}
		k.Key = append(k.Key, v)
	}
	return k
}
