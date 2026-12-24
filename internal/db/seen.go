package db

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Values of the setting table.check_changed: what a save of edited rows compares with the row as it was loaded.
const (
	CheckOff    = "off"    // the key only
	CheckEdited = "edited" // the columns that the edit changes; of a deleted row, all that were loaded
	CheckRow    = "row"    // all columns that were loaded
)

// Seen is a loaded value that a statement compares with the column, so that it changes the row only while that is still there.
type Seen struct {
	KeyVal
	Type     string
	JSONText bool // see Column
}

// seenLimit is the longest value that is sent along to be compared.
const seenLimit = 32 << 10

// CheckChanged fills Change.Seen of updates and deletes from the rows they were made on (Change.Was), as the setting mode says.
// cols are the columns of the table. Change.Unseen names what should be compared and cannot be.
func CheckChanged(dialect, mode string, changes []Change, cols []Column) []Change {
	if mode != CheckEdited && mode != CheckRow || !checksChanged(dialect) {
		return changes
	}
	of := make(map[string]Column, len(cols))
	for _, c := range cols {
		of[c.Name] = c
	}
	out := slices.Clone(changes)
	for i := range out {
		c := &out[i]
		if c.Kind == Insert {
			continue
		}
		in := func(kvs []KeyVal, name string) bool {
			return slices.ContainsFunc(kvs, func(kv KeyVal) bool { return kv.Col == name })
		}
		done := map[string]bool{}
		for _, kv := range c.Was {
			if done[kv.Col] || in(c.Key, kv.Col) || c.Kind == Update && mode == CheckEdited && !in(c.Set, kv.Col) {
				continue
			}
			done[kv.Col] = true
			if canCompare(dialect, of[kv.Col], kv.Val) {
				c.Seen = append(c.Seen, Seen{kv, of[kv.Col].Type, of[kv.Col].JSONText})
			} else {
				c.Unseen = append(c.Unseen, kv.Col)
			}
		}
	}
	return out
}

// checksChanged: the engines whose Plan reads Change.Seen. ClickHouse matches a row on all of its values as it is, and Redis
// compares what an edit touches by itself.
func checksChanged(dialect string) bool {
	switch dialect {
	case "postgres", "mysql", "sqlite", "duckdb", "mssql", "oracle", "mongo", "partiql":
		return true
	}
	return false
}

var (
	// types of PostgreSQL whose = finds exactly the value; every other one is compared by the server's text, which is what was read
	pgExact    = regexp.MustCompile(`(?i)^(smallint|integer|bigint|numeric|decimal|real|double precision|boolean|text|character varying|character|name|uuid|date|time|timestamp|bytea|inet|cidr|macaddr8?|oid)\b[^\[]*$`)
	mysqlText  = regexp.MustCompile(`(?i)^((var)?char|(tiny|medium|long)?text|enum|set)\b`)
	mysqlExact = regexp.MustCompile(`(?i)^((tiny|small|medium|big)?int|integer|bit|bool|boolean|decimal|float|double|date|datetime|timestamp|time|year|json|uuid|inet[46]|(var)?binary|(tiny|medium|long)?blob)\b`)
	mssqlText  = regexp.MustCompile(`(?i)^n?(var)?char\b`)
	mssqlExact = regexp.MustCompile(`(?i)^((tiny|small|big)?int|bit|decimal|numeric|(small)?money|float|real|date|datetime2?|smalldatetime|datetimeoffset|time|uniqueidentifier|(var)?binary)\b`)
	oraExact   = regexp.MustCompile(`(?i)^(NUMBER|FLOAT|BINARY_FLOAT|BINARY_DOUBLE|N?VARCHAR2|N?CHAR|DATE|TIMESTAMP|RAW|N?CLOB)\b`)
	duckExact  = regexp.MustCompile(`(?i)^(U?(TINY|SMALL|BIG|HUGE)?INT(EGER)?|DOUBLE|FLOAT|DECIMAL|BOOLEAN|DATE|TIME\w*|INTERVAL|UUID|BLOB|BIT|JSON|VARCHAR|ENUM)\b`)
	typeHead   = regexp.MustCompile(`(?i)^(decimal|numeric|money|smallmoney)\s*(\([\d\s,]*\))?`)
)

// canCompare: the value can be compared with the column so that only the same value is equal.
func canCompare(dialect string, col Column, v any) bool {
	if HoldsMasked(v) {
		return false
	}
	switch x := v.(type) {
	case string:
		if len(x) > seenLimit {
			return false
		}
	case []byte:
		if len(x) > seenLimit {
			return false
		}
	}
	switch dialect {
	case "mysql":
		return IsNull(v) || mysqlText.MatchString(col.Type) || mysqlExact.MatchString(col.Type)
	case "mssql":
		return IsNull(v) || mssqlText.MatchString(col.Type) || mssqlExact.MatchString(col.Type)
	case "oracle": // an empty LOB is read as NULL
		return col.Shown == "" && oraExact.MatchString(col.Type)
	case "duckdb":
		return IsNull(v) || isNestedDuck(col.Type) || duckExact.MatchString(col.Type)
	case "postgres":
		return col.Type != ""
	}
	return true
}

// WithSeen puts the values to compare behind the key, where a driver gives them the form that a comparison needs, as it does with
// the values of a row that has no key. The SQL drivers call it first in Plan; a second call does nothing.
func WithSeen(changes []Change) []Change {
	if !slices.ContainsFunc(changes, func(c Change) bool { return len(c.Seen) > c.held }) {
		return changes
	}
	out := slices.Clone(changes)
	for i := range out {
		c := &out[i]
		if c.held > 0 {
			continue
		}
		c.Key = slices.Clone(c.Key)
		for _, s := range c.Seen {
			c.Key = append(c.Key, s.KeyVal)
		}
		c.held = len(c.Seen)
	}
	return out
}

// Held is where in Key the values of Seen start (see WithSeen).
func (c Change) Held() int { return len(c.Key) - c.held }

// KeyWhere is the condition that finds a row by key, from WHERE on.
func KeyWhere(d Dialect, key []KeyVal) (string, []any) {
	b := &builder{d: d}
	b.where(key)
	return b.text.String(), b.args
}

// split is the key of c without the values that WithSeen put behind it, and those as they are compared.
func (d Dialect) split(c Change) (key, seen []KeyVal) {
	n := c.Held()
	for i, kv := range c.Key[n:] {
		seen = append(seen, KeyVal{Col: kv.Col, Val: d.exact(kv, c.Seen[i])})
	}
	return c.Key[:n], seen
}

// exact is the value of kv as a condition that no other value meets: = alone takes 'Bob' for 'bob' under many collations, has no
// meaning for some types, and reads a long decimal as a float.
func (d Dialect) exact(kv KeyVal, s Seen) any {
	if _, own := kv.Val.(Match); own || IsNull(kv.Val) {
		return kv.Val
	}
	col := d.Quote(kv.Col)
	if text, ok := s.Val.(string); ok && d.Name == "duckdb" && isNestedDuck(s.Type) {
		cond, err := nestedCondition(d, col, s.Type, Filter{Column: kv.Col, Op: "=", Value: text}, func(any) string { return "\x00" })
		if pre, post, ok := strings.Cut(cond, "\x00"); ok && err == nil {
			return Match{Pre: pre, Val: text, Post: post}
		}
	}
	text, isText := kv.Val.(string)
	if !isText {
		return kv.Val
	}
	switch d.Name {
	case "postgres":
		if !pgExact.MatchString(s.Type) {
			return Match{Pre: d.CastText(col) + " = ", Val: text}
		}
	case "mysql":
		switch typ := strings.ToLower(s.Type); {
		case mysqlText.MatchString(typ) || s.JSONText:
			return Match{Pre: "CONVERT(" + col + " USING utf8mb4) = CAST(", Val: text, Post: " AS BINARY)"}
		case strings.HasPrefix(typ, "json"):
			return Match{Pre: col + " = CAST(", Val: text, Post: " AS JSON)"}
		case strings.HasPrefix(typ, "decimal"):
			return Match{Pre: col + " = CAST(", Val: text, Post: " AS " + strings.ToUpper(typeHead.FindString(typ)) + ")"}
		}
	case "duckdb":
		switch word, _, _ := strings.Cut(strings.ToUpper(s.Type), " "); word { // VARCHAR COLLATE NOCASE
		case "VARCHAR":
			return Match{Pre: col + " COLLATE POSIX = ", Val: text}
		case "INTERVAL": // a month equals 30 days
			return Match{Pre: d.CastText(col) + " = ", Val: text}
		}
	case "sqlite":
		return Match{Pre: col + " = ", Val: text, Post: " COLLATE BINARY"}
	case "mssql":
		if mssqlText.MatchString(s.Type) { // the dot: = does not look at trailing blanks. The value is cast too: a dot behind 4000 characters is cut off
			return Match{Pre: "CAST(" + col + " AS NVARCHAR(MAX)) + N'.' COLLATE Latin1_General_100_BIN2 = CAST(", Val: text, Post: " AS NVARCHAR(MAX)) + N'.'"}
		}
		if t := typeHead.FindString(s.Type); t != "" {
			return Match{Pre: col + " = CAST(", Val: text, Post: " AS " + t + ")"}
		}
	}
	return kv.Val
}

// UnseenNote is added to the previewed text of a statement that does not compare all it should: cols are left out. comment starts
// a comment in the engine's language.
func UnseenNote(cols []string, comment string) string {
	if len(cols) == 0 {
		return ""
	}
	names := make([]string, len(cols))
	for i, n := range cols {
		names[i] = strings.Join(strings.Fields(n), " ")
	}
	return "  " + comment + " not checked for a change by someone else: " + strings.Join(names, ", ")
}

// StaleError answers a save of a row that is there, but no longer has the values that the edit was made on. It counts as
// ErrRowGone: the server did nothing of the statement.
type StaleError struct {
	Ref     ObjRef
	Key     []KeyVal
	Columns []string // those with another value now
	Change  int      // as Statement.Change
}

func (e *StaleError) Error() string {
	key := make([]string, len(e.Key))
	for i, kv := range e.Key {
		v := kv.Val // in the form that a driver compares it in
		if m, ok := v.(Match); ok {
			v = m.Val
		}
		if b, ok := v.(BoundAs); ok {
			v = b.Val
		}
		key[i] = kv.Col + "=" + FormatValue(v)
	}
	verb := "was"
	if len(e.Columns) > 1 {
		verb = "were"
	}
	return fmt.Sprintf("%s of %s %s %s changed by someone else after the row was loaded, and nothing was written over it; reload the table to see the new value",
		strings.Join(e.Columns, ", "), e.Ref.Name, strings.Join(key, ", "), verb)
}

func (e *StaleError) Is(target error) bool { return target == ErrRowGone }

// Stale is the StaleError in err, or nil.
func Stale(err error) *StaleError {
	var e *StaleError
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// Judge says what the numbers mean that Text answered: nil when the row is there as it was loaded.
func (ck *RowCheck) Judge(n []int64) error {
	if len(n) == 0 || n[0] == 0 {
		if ck.goneOK {
			return nil
		}
		return ErrRowGone
	}
	var cols []string
	for i, c := range ck.Seen {
		if i+1 < len(n) && n[i+1] < n[0] {
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return nil
	}
	return &StaleError{Ref: ck.Ref, Key: ck.Key, Columns: cols, Change: ck.change}
}

// Bad is the condition over the columns of Text under which Judge finds something wrong, for an engine that has to look from
// inside a script.
func (ck *RowCheck) Bad() string {
	var or []string
	if !ck.goneOK {
		or = append(or, "manydb_n = 0")
	}
	for i := range ck.Seen {
		or = append(or, fmt.Sprintf("manydb_n%d < manydb_n", i+1))
	}
	if len(or) == 0 {
		return "1 = 0"
	}
	return strings.Join(or, " OR ")
}

// Numbers is where to scan the row that Text answers, as pointers into a slice for Judge.
func (ck *RowCheck) Numbers() (n []int64, into []any) {
	n = make([]int64, 1+len(ck.Seen))
	for i := range n {
		into = append(into, &n[i])
	}
	return n, into
}
