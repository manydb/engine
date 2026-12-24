package duckdb

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// DuckDB plans every INSERT anew, about a millisecond a row, and reads a CSV file of the same rows in no time. A batch of
// planned INSERTs into one table goes in through such a file, whose columns are all text, so that each value is converted as
// its literal in the INSERT would be. When the tool refuses that, nothing of the batch is stored and the rows are sent one by
// one: the error is then that of the row at fault.

// bulkRows is from how many rows on that pays (a variable for the tests).
var bulkRows = 50

// oneByOne is what the script stops with at a table for which one INSERT of many rows can differ from many INSERTs.
const oneByOne = "manydb: one row at a time"

// bulk is the script that adds the rows of stmts and the file it reads, ok false when they are not such a batch.
func (c *cli) bulk(stmts []db.Statement) (script, file string, ok bool) {
	if len(stmts) < bulkRows {
		return "", "", false
	}
	into, ok := db.InsertInto(stmts[0])
	if !ok {
		return "", "", false
	}
	for _, st := range stmts[1:] {
		if !db.JoinsRow(stmts[0], st) {
			return "", "", false
		}
	}
	first := stmts[0].Row
	cols := make([]string, len(first.Vals))
	for i := range cols {
		if cols[i], ok = readAsKind(stmts, i); !ok {
			return "", "", false
		}
	}
	f, err := os.CreateTemp("", "manydb-import-*.csv") // only this user may read it
	if err != nil {
		return "", "", false
	}
	file = f.Name()
	longest, err := writeRows(f, stmts)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil || strings.ContainsAny(file, "*?[") { // DuckDB would take the name for a pattern
		os.Remove(file)
		return "", "", false
	}
	types := make([]string, len(cols))
	for i := range types {
		types[i] = fmt.Sprintf("'c%d': 'VARCHAR'", i)
	}
	ref := first.Ref
	schema := lit(ref.Schema)
	if ref.Schema == "" {
		schema = "current_schema()"
	}
	where := "database_name = current_database() AND lower(schema_name) = lower(" + schema + ") AND lower(table_name) = lower(" + lit(ref.Name) + ")"
	// a foreign key to the table itself is checked at the end of the statement, and a trigger can run once for it; a NULL of
	// the file, a text, becomes a union that holds NULL
	guard := "SELECT error(" + lit(oneByOne) + ") FROM duckdb_constraints() WHERE " + where + " AND constraint_type = 'FOREIGN KEY' AND lower(referenced_table) = lower(table_name)" +
		" UNION ALL SELECT error(" + lit(oneByOne) + ") FROM duckdb_columns() WHERE " + where + " AND regexp_matches(data_type, '^(UNION|VARIANT|GEOMETRY)')"
	if c.triggers {
		guard += " UNION ALL SELECT error(" + lit(oneByOne) + ") FROM duckdb_triggers() WHERE " + where
	}
	return "BEGIN TRANSACTION;\n" + one(guard) + one(into+"SELECT "+strings.Join(cols, ", ")+" FROM read_csv("+lit(file)+
		", auto_detect = false, header = false, delim = ',', quote = '\"', escape = '\"', new_line = '\\n', nullstr = '', allow_quoted_nulls = false"+
		", parallel = false, max_line_size = "+fmt.Sprint(max(longest+1, 2<<20))+", columns = {"+strings.Join(types, ", ")+"})") +
		"SELECT 1 AS " + stepCol + ";\nCOMMIT;\n", file, true
}

const jsonTail = "'::JSON" // of the expression that db.DuckDBNested writes

// textOf is how a value stands in the file, and how the column that holds it is read there. null: it has no kind.
func textOf(v any) (text, kind string, null, ok bool) {
	switch x := v.(type) {
	case db.Expr:
		s := string(x)
		if len(s) < len(jsonTail)+1 || s[0] != '\'' || !strings.HasSuffix(s, jsonTail) {
			return "", "", false, false
		}
		s = s[1 : len(s)-len(jsonTail)]
		text = strings.ReplaceAll(s, "''", "'")
		return text, "%s::JSON", false, strings.Count(s, "'") == 2*strings.Count(text, "'") // one literal and nothing else
	}
	switch x := sqlbase.ConvertArg(v).(type) {
	case nil:
		return "", "", true, true
	case string:
		return x, "%s", false, true
	case bool:
		return fmt.Sprint(x), "%s::BOOLEAN", false, true
	case []byte:
		return hex.EncodeToString(x), "from_hex(%s)", false, true
	}
	return "", "", false, false
}

// readAsKind is the expression that reads column i of the file, ok false when its values are not all of one kind.
func readAsKind(stmts []db.Statement, i int) (string, bool) {
	kind := ""
	for _, st := range stmts {
		_, k, null, ok := textOf(st.Row.Vals[i].Val)
		if !ok || !null && kind != "" && k != kind {
			return "", false
		}
		if !null {
			kind = k
		}
	}
	if kind == "" {
		kind = "%s"
	}
	return fmt.Sprintf(kind, fmt.Sprintf("c%d", i)), true
}

// writeRows writes every value in quotes, and a NULL as nothing. longest is the length of the longest record.
func writeRows(f *os.File, stmts []db.Statement) (longest int, err error) {
	var b strings.Builder
	for _, st := range stmts {
		from := b.Len()
		for i, kv := range st.Row.Vals {
			if i > 0 {
				b.WriteByte(',')
			}
			if text, _, null, _ := textOf(kv.Val); !null {
				b.WriteByte('"')
				b.WriteString(strings.ReplaceAll(text, `"`, `""`))
				b.WriteByte('"')
			}
		}
		b.WriteByte('\n')
		longest = max(longest, b.Len()-from)
	}
	_, err = f.WriteString(b.String())
	return longest, err
}

// runBulk runs stmts as one INSERT; done is false when they have to go one by one, and nothing is stored then.
func (c *cli) runBulk(ctx context.Context, stmts []db.Statement) (ran int, done bool, err error) {
	script, file, ok := c.bulk(stmts)
	if !ok {
		return 0, false, nil
	}
	defer os.Remove(file)
	out, err := c.run(ctx, script)
	if err == nil {
		return len(stmts), true, nil
	}
	var used errInUse
	if c.finished(out) == 0 && ctx.Err() == nil && !errors.As(err, &used) {
		return 0, false, nil
	}
	if c.finished(out) == 0 {
		return 0, true, err
	}
	if ctx.Err() != nil { // the tool was stopped somewhere in the COMMIT
		err = db.Unconfirmed(err)
	}
	return len(stmts) - 1, true, err
}
