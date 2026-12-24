package oracle

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	goora "github.com/sijms/go-ora/v2"
)

// go-ora reads the first 32 KB of a JSON value, and of a CLOB or BLOB that is checked to be JSON, and throws away the
// locator that the rest is read with. These are the types it leaves such a column with; it fetches any other LOB whole
// and names it LongVarChar or LongRaw.
const (
	jsonBlob = "OCIBlobLocator"
	jsonClob = "OCIClobLocator"
	daysType = "IntervalDS_DTY" // not cut by size: it loses the digits of a second after the sixth
	cutAfter = 0x8000
)

// wholeQuery reads the rows of query with every such column whole, "" when it has no such column. binary are the BLOBs
// among them, which keep their spelling; the others are JSON. With one >= 0 only that column is read, and no row.
// The columns have names of their own, because those of the query may be there twice.
func wholeQuery(query string, types []string, binary map[int]bool, one int) string {
	names, list, any := make([]string, len(types)), make([]string, len(types)), false
	for i, t := range types {
		names[i] = "c" + strconv.Itoa(i+1)
		list[i] = names[i]
		switch {
		case t == jsonBlob && binary[i]:
			list[i] = "TO_BLOB(" + names[i] + ")"
		case t == jsonBlob:
			list[i] = "JSON_SERIALIZE(" + names[i] + " RETURNING CLOB)"
		case t == jsonClob:
			list[i] = "TO_CLOB(" + names[i] + ")"
		case t == daysType:
			list[i] = "TO_CHAR(" + names[i] + ")"
		default:
			continue
		}
		any = true
	}
	if !any {
		return ""
	}
	end := ""
	if one >= 0 {
		list, end = list[one:one+1], " WHERE 1 = 0"
	}
	return "WITH manydb_q (" + strings.Join(names, ", ") + ") AS (\n" + strings.TrimRight(strings.TrimSpace(query), "; \t\r\n") + "\n) SELECT " + strings.Join(list, ", ") + " FROM manydb_q" + end
}

// whole runs the query of r again so that its JSON values come whole. Where Oracle does not take it as a subquery (FOR
// UPDATE, NEXTVAL, a LONG) r stays as it is, and Next refuses a value that was cut.
func (c *conn) whole(ctx context.Context, query string, args []driver.NamedValue, r *rows) error {
	names := r.DataSet.Columns()
	types, blobs := make([]string, len(names)), []int{}
	for i := range names {
		if types[i] = r.DataSet.ColumnTypeDatabaseTypeName(i); types[i] == jsonBlob {
			blobs = append(blobs, i)
		}
	}
	if wholeQuery(query, types, nil, -1) == "" {
		return nil
	}
	if r.p != nil { // what a function of the query printed must not be there twice
		r.printed = c.takeOutput(r.p.ctx)
	}
	run := func(text string) (*goora.DataSet, error) {
		again, err := c.query(ctx, text, args)
		d, _ := again.(*goora.DataSet)
		if err == nil && d != nil {
			return d, nil
		}
		if c.closed.Load() || ctx.Err() != nil {
			r.DataSet.Close()
			return nil, err
		}
		return nil, nil
	}
	binary := map[int]bool{}
	for _, i := range blobs { // the driver gives a JSON column and a BLOB that is checked to be JSON one name, but the first is no BLOB
		binary[i] = true
		d, err := run(wholeQuery(query, types, binary, i))
		if err != nil {
			return err
		}
		if binary[i] = d != nil; d != nil {
			d.Close()
		}
	}
	d, err := run(wholeQuery(query, types, binary, -1))
	if err != nil {
		return err
	}
	r.types, r.cut = types, true
	if d != nil {
		r.DataSet.Close()
		r.DataSet, r.names, r.printed = d, names, ""
		r.cut = false
		for i := range names { // the text of a VECTOR stays cut whatever is done to it
			r.cut = r.cut || slices.Contains([]string{jsonBlob, jsonClob}, d.ColumnTypeDatabaseTypeName(i))
		}
	}
	return nil
}

// cutValue says whether v, from a column that go-ora cuts, lacks its end.
func cutValue(v driver.Value) bool {
	switch x := v.(type) {
	case []byte:
		return len(x) == cutAfter && !json.Valid(x)
	case string:
		return (len(x) == cutAfter || len(utf16.Encode([]rune(x))) == cutAfter) && !json.Valid([]byte(x))
	}
	return false
}

func (r *rows) Columns() []string {
	if r.names != nil {
		return r.names
	}
	return r.DataSet.Columns()
}

func (r *rows) ColumnTypeDatabaseTypeName(i int) string {
	if r.types != nil {
		return r.types[i]
	}
	return r.DataSet.ColumnTypeDatabaseTypeName(i)
}

func (r *rows) Next(dest []driver.Value) (err error) {
	defer r.c.panicked(&err)
	if err := r.DataSet.Next(dest); err != nil || !r.cut {
		return err
	}
	for i, v := range dest {
		if (r.types[i] == jsonBlob || r.types[i] == jsonClob) && cutValue(v) {
			return fmt.Errorf("the driver reads only the first 32 KB of the value in column %s of this statement: select it as JSON_SERIALIZE(%[1]s RETURNING CLOB)", r.Columns()[i])
		}
	}
	return nil
}
