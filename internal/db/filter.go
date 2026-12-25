package db

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	AnyColumn = ""        // Filter.Column: search every column
	RawColumn = "\x00raw" // Filter.Column: Value is a raw SQL condition
)

type Filter struct {
	Column  string
	Op      string
	Value   string
	Enabled bool
}

// FilterSet is the TablePlus filter bar: checked filters joined by AND (or OR).
type FilterSet struct {
	Filters []Filter
	Or      bool
}

func (fs FilterSet) Active() []Filter {
	var out []Filter
	for _, f := range fs.Filters {
		if f.Enabled {
			out = append(out, f)
		}
	}
	return out
}

// Operators offered in the filter bar for an engine.
func Operators(dialect string) []string {
	if dialect == "partiql" { // DynamoDB: no LIKE, and no suffix test
		return []string{"=", "<>", "<", ">", "<=", ">=", "IN", "NOT IN", "IS NULL", "IS NOT NULL", "BETWEEN", "NOT BETWEEN", "Contains", "Not contains", "Has prefix"}
	}
	if dialect == "redis" { // filters run in memory on text: no ordering, no lists, no NULL
		return []string{"=", "<>", "LIKE", "Contains", "Not contains", "Has prefix", "Has suffix"}
	}
	if dialect == "cql" { // CQL has no <>, NOT IN, IS NULL, BETWEEN or substring matching (LIKE needs a SASI index)
		return []string{"=", "<", ">", "<=", ">=", "IN", "LIKE"}
	}
	if dialect == "influxql" { // no NULL test, no LIKE; substring tests are regular expressions
		return []string{"=", "<>", "<", ">", "<=", ">=", "IN", "NOT IN", "BETWEEN", "Contains", "Not contains", "Has prefix", "Has suffix"}
	}
	ops := []string{"=", "<>", "<", ">", "<=", ">=", "IN", "NOT IN", "IS NULL", "IS NOT NULL", "BETWEEN", "NOT BETWEEN", "LIKE"}
	if d, ok := DialectFor(dialect); ok && d.ILike {
		ops = append(ops, "ILIKE")
	}
	return append(ops, "Contains", "Not contains", "Has prefix", "Has suffix")
}

// NegatedOp: on "Any column" such an operator must hold for every column ("no column contains x"); the others need one.
func NegatedOp(op string) bool {
	switch op {
	case "Not contains", "<>", "NOT IN", "NOT BETWEEN":
		return true
	}
	return false
}

// anyJoin joins the conditions of an Any-column filter.
func anyJoin(op string) string {
	if NegatedOp(op) {
		return " AND "
	}
	return " OR "
}

// equalityOp: = and the operators made of it.
func equalityOp(op string) bool { return op == "=" || op == "<>" || op == "IN" || op == "NOT IN" }

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (d Dialect) likeEscape(s string) string {
	if d.LikeBrackets {
		return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`, `[`, `\[`).Replace(s)
	}
	return likeEscape(s)
}

// WithColumns tells the filters, and on PostgreSQL the sort, about the types of the columns they name.
// Oracle: a CHAR(5) that holds ab is stored as "ab   ", and a bound value is VARCHAR2 text, which does not equal that. Two
// CHARs are compared without their trailing blanks, whatever their lengths, and the column stays bare, so that its index is used.
// Engines that do not read \x and hex digits as bytes (PostgreSQL does): what a binary cell shows is sent as its bytes.
// SQLite: text becomes a number only next to a column with a numeric type. A computed column of a view has none, and there
// every number is less than any text. true and false are stored as 1 and 0 there, and stay text next to a BOOLEAN column.
// MySQL reads text next to a number as a number, and text that is none as 0: 'true' found the rows that are false.
// MySQL compares a JSON column with text as a JSON string, which equals no object, list or number, and PostgreSQL has no
// comparison for json at all: there the value is sent as JSON.
// Cells show an array, a map or a struct as JSON, which ClickHouse and DuckDB spell otherwise, and a BIT of MySQL as its number.
// SQLite and ClickHouse keep a text that is not UTF-8, which a cell shows as \x and hex digits (see Unicode).
func (d Dialect) WithColumns(cols []Column) Dialect {
	d.nested, d.shown = map[string]string{}, map[string]string{}
	switch d.Name {
	case "clickhouse":
		d.bytesText = map[string]bool{}
		for _, c := range cols {
			d.bytesText[c.Name] = isTextCH(c.Type)
			if c.ServerText && !strings.HasPrefix(c.Type, "AggregateFunction(") {
				d.nested[c.Name], d.shown[c.Name] = serverText, d.CastText(d.Quote(c.Name))
			} else if isNestedCH(c.Type) {
				d.nested[c.Name] = c.Type
				d.shown[c.Name], _ = clickHouseShown(c.Type, d.Quote(c.Name))
			} else if e := decimalText(c.Type, d.Quote(c.Name)); e != "" {
				d.shown[c.Name] = e
			}
		}
		return d
	case "mysql", "postgres":
		d.json = map[string]string{}
		for _, c := range cols {
			if typ := strings.ToLower(c.Type); (typ == "json" || typ == "jsonb") && !c.JSONText {
				d.json[c.Name] = typ
			}
		}
		if d.Name == "postgres" {
			d.unsorted, d.bind, d.bindKey, d.noList = map[string]bool{}, map[string][]string{}, map[string][]string{}, map[string]bool{}
			for _, c := range cols {
				d.bind[c.Name], d.bindKey[c.Name], d.noList[c.Name] = c.Bind, c.BindKey, c.NoList
				typ := strings.ToLower(c.Type)
				d.unsorted[c.Name] = slices.Contains(Unsortable[d.Name], strings.TrimSuffix(typ, "[]"))
				if c.Composite || d.unsorted[c.Name] && typ != "json" && !slices.Contains([]string{"cid", "xid", "aclitem"}, strings.TrimSuffix(typ, "[]")) {
					d.nested[c.Name] = c.Type
				}
			}
			return d
		}
		d.number, d.spatial = map[string]string{}, map[string]bool{}
		for _, c := range cols {
			d.spatial[c.Name] = holdsGeom(d.Name, c.Type)
			if typ := strings.ToLower(c.Type); mysqlNumeric.MatchString(typ) {
				d.number[c.Name] = typ
				if strings.HasPrefix(typ, "bit") {
					d.shown[c.Name] = "CAST(" + d.Quote(c.Name) + " + 0 AS CHAR)"
				}
			}
		}
	case "sqlite", "mssql", "oracle", "duckdb":
	default:
		return d
	}
	d.padded, d.binary, d.loose, d.flag = map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	if d.Name == "oracle" {
		d.oracle = map[string]string{}
	}
	for _, c := range cols {
		if d.Name == "duckdb" && isNestedDuck(c.Type) {
			d.nested[c.Name], d.shown[c.Name] = c.Type, d.duckShown(c.Type, d.Quote(c.Name))
			continue
		}
		d.binary[c.Name] = binaryType.MatchString(c.Type)
		if typ := strings.ToUpper(c.Type); d.Name == "sqlite" && (typ == "" || typ == "ANY" || strings.Contains(typ, "BLOB")) { // a UNION in a view makes a column of numbers a BLOB
			d.loose[c.Name] = true
		} else if d.Name == "sqlite" {
			d.flag[c.Name] = boolType.MatchString(typ)
		}
		if d.Name != "oracle" {
			continue
		}
		d.oracle[c.Name] = strings.ToUpper(c.Type)
		switch typ, _, _ := strings.Cut(strings.ToUpper(c.Type), "("); strings.TrimSpace(typ) {
		case "CHAR":
			d.padded[c.Name] = "CHAR(2000)" // the longest there is
		case "NCHAR":
			d.padded[c.Name] = "NCHAR(1000)"
		}
	}
	return d
}

// shownBytes are the bytes that a binary cell shows as s; ok is false for any other text.
func shownBytes(s string) (b []byte, ok bool) {
	if geomStart.MatchString(s) { // as most programs write it: little endian
		b, err := geomBytes(s, geomLayout{})
		return b, err == nil
	}
	v, err := EditedValue(s, []byte(nil), "", "")
	b, ok = v.([]byte)
	return b, ok && err == nil
}

// shownNotUTF8 are the bytes of the text that is not UTF-8 which a cell shows as s; ok is false for any other text.
func shownNotUTF8(s string) (b []byte, ok bool) {
	if !strings.HasPrefix(s, `\x`) {
		return nil, false
	}
	b, ok = shownBytes(s)
	return b, ok && !utf8.Valid(b)
}

// asBytes makes next bind what a binary cell shows as its bytes.
func asBytes(next func(any) string) func(any) string {
	return func(v any) string {
		if s, ok := v.(string); ok {
			if b, ok := shownBytes(s); ok {
				return next(b)
			}
		}
		return next(v)
	}
}

// asGeom makes next bind the text of a geometry, or its \x, as the bytes that MySQL compares a spatial column with.
func asGeom(next func(any) string) func(any) string {
	return func(v any) string {
		if b, err := EditedValue(v, nil, "geometry", "mysql"); err == nil {
			return next(b)
		}
		return next(v)
	}
}

// flagNumber is the number that true or false is stored as in a SQLite column.
func flagNumber(s string) (any, bool) {
	v, _ := sqliteBool("boolean", strings.TrimSpace(s))
	_, text := v.(string)
	return v, !text
}

// stored are the other values that a cell of a SQLite column shows as s: its bytes, 1 or 0 for true or false in a BOOLEAN
// column, or in a loose column the number.
func (d Dialect) stored(name, s string) (v any, ok bool) {
	if b, ok := shownBytes(s); ok {
		return b, true
	}
	if d.flag[name] {
		return flagNumber(s)
	}
	if d.loose[name] {
		return shownNumber(s)
	}
	return nil, false
}

// shownNumber is the number that a cell shows as s.
func shownNumber(s string) (any, bool) {
	v, _ := EditedValue(s, int64(0), "", "")
	_, text := v.(string)
	return v, !text
}

// alsoStored adds those values to the items of an IN list. SQLite keeps bytes in a column of any type and text in a BLOB
// column, a cell shows both alike, and the two never equal each other. A text that is not UTF-8 is shown like that too, and is
// sent as its bytes: libSQL and D1 take their values as JSON, which cannot hold it.
func (d Dialect) alsoStored(name string, next func(any) string) func(any) string {
	return func(v any) string {
		p := next(v)
		if o, ok := d.stored(name, fmt.Sprint(v)); ok {
			p += ", " + next(o)
			if b, ok := shownNotUTF8(fmt.Sprint(v)); ok {
				p += ", CAST(" + next(b) + " AS TEXT)"
			}
		}
		return p
	}
}

// bytesCondition compares a text column of ClickHouse for equality: a value also stands for the text that is not UTF-8 which a cell
// shows as it. Not as an IN list, where a FixedString takes no text longer than itself.
func bytesCondition(d Dialect, col string, f Filter, next func(any) string) (string, error) {
	vals, op, join := []string{f.Value}, "=", " OR "
	if strings.HasSuffix(f.Op, "IN") {
		vals = SplitList(f.Value)
	}
	if NegatedOp(f.Op) {
		op, join = "<>", " AND "
	}
	if !slices.ContainsFunc(vals, func(v string) bool { _, ok := shownNotUTF8(v); return ok }) {
		return oneCondition(d, col, f, next)
	}
	var parts []string
	for _, v := range vals {
		parts = append(parts, col+" "+op+" "+next(v))
		if b, ok := shownNotUTF8(v); ok {
			parts = append(parts, col+" "+op+" "+next(string(b)))
		}
	}
	return "(" + strings.Join(parts, join) + ")", nil
}

// looseCondition compares the numbers in a loose column with the value as a number, and everything else with it as text.
// ok is false when the value is not a number.
// In a BOOLEAN column true and false are numbers as well, and a value without them is compared as it is.
func looseCondition(d Dialect, col string, f Filter, next func(any) string) (cond string, ok bool, err error) {
	flag, words := d.flag[f.Column], false
	number := func(s string) (any, bool) {
		if n, ok := flagNumber(s); flag && ok {
			words = true
			return n, true
		}
		return shownNumber(s)
	}
	vals := []string{f.Value}
	if strings.HasSuffix(f.Op, "BETWEEN") {
		lo, hi, err := SplitBetween(f.Value)
		if err != nil {
			return "", false, err
		}
		vals = []string{lo, hi}
	}
	for _, v := range vals {
		if _, ok := number(v); !ok {
			return "", false, nil
		}
	}
	if flag && !words {
		return "", false, nil
	}
	num, err := oneCondition(d, col, f, func(v any) string {
		n, _ := number(fmt.Sprint(v))
		return next(n)
	})
	if err != nil {
		return "", false, err
	}
	text, err := oneCondition(d, col, f, next)
	return "CASE WHEN typeof(" + col + ") IN ('integer', 'real') THEN " + num + " ELSE " + text + " END", true, err
}

var (
	mysqlNumeric = regexp.MustCompile(`^((tiny|small|medium|big)?int|integer|bool|boolean|bit|dec|decimal|numeric|fixed|float|double|real)\b`)
	boolType     = regexp.MustCompile(`(?i)^bool(ean)?\b`)
	numberText   = regexp.MustCompile(`^\s*[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?\s*$`)
)

// numberCondition compares a numeric MySQL column of type typ: true and false are 1 and 0 where the type is used for them,
// and other text that is no number is refused. A FLOAT holds the nearest 32-bit number and is compared as a 64-bit one: 1.1 as
// 1.100000023841858, which is then the value to send.
func numberCondition(d Dialect, col, typ string, f Filter, next func(any) string) (string, error) {
	var bad error
	s, err := oneCondition(d, col, f, func(v any) string {
		text, ok := v.(string)
		if ok && strings.HasPrefix(typ, "float") {
			if n, ok := single(text); ok {
				return next(n)
			}
		}
		if !ok || numberText.MatchString(text) {
			return next(v)
		}
		as := typ
		if strings.HasPrefix(typ, "tinyint(1)") || strings.HasPrefix(typ, "bool") {
			as = "bit"
		}
		n, ok := mysqlBit(as, v)
		if _, still := n.(string); (!ok || still) && bad == nil {
			bad = fmt.Errorf("%q is not a number: the column is %s", text, typ)
		}
		return next(n)
	})
	if err == nil {
		err = bad
	}
	return s, err
}

// single is the exact value of the 32-bit number that is shown as text. ok is false for text with more digits than such a
// number has: no cell shows it, and the nearest number is not it.
func single(text string) (string, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return "", false
	}
	f := float32(n)
	if shown, _ := strconv.ParseFloat(strconv.FormatFloat(float64(f), 'g', -1, 32), 64); shown != n {
		return "", false
	}
	return strconv.FormatFloat(float64(f), 'g', -1, 64), true
}

// jsonCondition compares the values of a JSON column of type typ as JSON. Text that is no JSON stands for the JSON string of
// it: a value typed without its quotes is found, and a mistyped one finds nothing instead of failing.
func jsonCondition(d Dialect, col, typ string, f Filter, next func(any) string) (string, error) {
	as := func(v any) string {
		s := fmt.Sprint(v)
		if !json.Valid([]byte(s)) {
			b, _ := json.Marshal(s)
			s = string(b)
		}
		if d.Name == "mysql" {
			return "CAST(" + next(s) + " AS JSON)"
		}
		return next(s)
	}
	if d.Name == "postgres" {
		if typ == "json" {
			col = "CAST(" + col + " AS jsonb)"
		}
		return oneCondition(d, col, f, as)
	}
	each := func(op, join string, vals []string) string { // MySQL has no IN and no BETWEEN for JSON values
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = col + " " + op + " " + as(v)
		}
		return "(" + strings.Join(parts, join) + ")"
	}
	switch f.Op {
	case "IN":
		return each("=", " OR ", SplitList(f.Value)), nil
	case "NOT IN":
		return each("<>", " AND ", SplitList(f.Value)), nil
	case "BETWEEN", "NOT BETWEEN":
		lo, hi, err := SplitBetween(f.Value)
		if err != nil {
			return "", err
		}
		if f.Op == "BETWEEN" {
			return "(" + col + " >= " + as(lo) + " AND " + col + " <= " + as(hi) + ")", nil
		}
		return "(" + col + " < " + as(lo) + " OR " + col + " > " + as(hi) + ")", nil
	}
	return oneCondition(d, col, f, as)
}

// asPadded makes next cast text to the type of a padded column. A text longer than any CHAR equals none, and the cast
// would cut it to one that does.
func asPadded(typ string, next func(any) string) func(any) string {
	return func(v any) string {
		s, ok := v.(string)
		if !ok || typ == "CHAR(2000)" && len(s) > 2000 || typ == "NCHAR(1000)" && len(utf16.Encode([]rune(s))) > 1000 {
			return next(v)
		}
		return "CAST(" + next(v) + " AS " + typ + ")"
	}
}

// SplitList splits an IN list on commas outside quotes; a doubled quote inside quotes is one literal quote.
func SplitList(v string) []string {
	var out []string
	var cur strings.Builder
	var q byte
	quoted := false
	flush := func() {
		s := cur.String()
		if !quoted {
			s = strings.TrimSpace(s)
		}
		out = append(out, s)
		cur.Reset()
		quoted = false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case q != 0 && c == q && i+1 < len(v) && v[i+1] == q:
			cur.WriteByte(q)
			i++
		case q != 0 && c == q:
			q = 0
		case q != 0:
			cur.WriteByte(c)
		case (c == '\'' || c == '"') && strings.TrimSpace(cur.String()) == "":
			q, quoted = c, true
			cur.Reset()
		case c == ',':
			flush()
		case quoted && (c == ' ' || c == '\t'):
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

var andSep = regexp.MustCompile(`(?i) and `) // not ToUpper+Index: upper-casing can change the byte length

func SplitBetween(v string) (string, string, error) {
	loc := andSep.FindStringIndex(v)
	if loc == nil {
		return "", "", fmt.Errorf("BETWEEN needs two values: low AND high")
	}
	return strings.TrimSpace(v[:loc[0]]), strings.TrimSpace(v[loc[1]:]), nil
}

// ListItem spells one value so that SplitList reads it back whole.
func ListItem(v string) string {
	if slices.Equal(SplitList(v), []string{v}) {
		return v
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// Where renders the active filters as a WHERE body (without the keyword) plus args.
// cols are all column names, used by Any-column filters. startArg is the first placeholder number.
func (fs FilterSet) Where(d Dialect, cols []string, startArg int) (string, []any, error) {
	var parts []string
	var args []any
	next := func(v any) string {
		args = append(args, v)
		return d.Param(startArg + len(args) - 1)
	}
	for _, f := range fs.Active() {
		if f.Column == RawColumn {
			if v := strings.TrimSpace(f.Value); v != "" {
				if d.Name != "cql" { // CQL has no parenthesized relations
					v = "(" + v + ")"
				}
				parts = append(parts, v)
			}
			continue
		}
		if d.Cond != nil {
			names := []string{f.Column}
			if f.Column == AnyColumn {
				names = cols
			}
			var ors []string
			for _, c := range names {
				s, err := d.Cond(c, f)
				if err != nil {
					return "", nil, err
				}
				ors = append(ors, s)
			}
			if len(ors) == 0 {
				return "", nil, fmt.Errorf("filter on any column needs the column list")
			}
			parts = append(parts, "("+strings.Join(ors, anyJoin(f.Op))+")")
			continue
		}
		cond := func(name, col string) (string, error) {
			next := next
			if typ := d.padded[name]; typ != "" {
				switch {
				case ComparesValues(f.Op):
					next = asPadded(typ, next)
				case f.Op == "Has suffix" && f.Value != "" && !strings.HasSuffix(f.Value, " "): // the value ends before its blanks; typed blanks are looked for as stored
					col = "RTRIM(" + col + ")"
				}
			}
			if col == d.Quote(name) && ComparesValues(f.Op) && d.nested[name] == "" && len(d.bindKey[name]) > 0 {
				param := next
				next = func(v any) string {
					pre, post := castsTo(d.bindKey[name])
					return pre + param(v) + post
				}
			}
			if d.noList[name] && col == d.Quote(name) && d.nested[name] == "" && strings.HasSuffix(f.Op, "IN") {
				op, join := "=", " OR "
				if f.Op == "NOT IN" {
					op, join = "<>", " AND "
				}
				each := SplitList(f.Value)
				for i, v := range each {
					each[i] = col + " " + op + " " + next(v)
				}
				return "(" + strings.Join(each, join) + ")", nil
			}
			f := f
			switch bare := col == d.Quote(name); { // a column cast to text is compared with the text
			case bare && ComparesValues(f.Op) && oracleCompared[d.oracle[name]] && (d.oracle[name] != "JSON" || equalityOp(f.Op)):
				return oracleCondition(d, col, d.oracle[name], f, next)
			case bare && ComparesValues(f.Op) && oracleNLS(d.oracle[name]):
				next = oracleNext(d.oracle[name], next)
			case bare && ComparesValues(f.Op) && d.nested[name] != "":
				return nestedCondition(d, col, d.nested[name], f, next)
			case bare && ComparesValues(f.Op) && d.json[name] != "":
				return jsonCondition(d, col, d.json[name], f, next)
			case bare && ComparesValues(f.Op) && d.number[name] != "" && f.Column == name: // any column: the text is meant for the others
				return numberCondition(d, col, d.number[name], f, next)
			case bare && ComparesValues(f.Op) && d.spatial[name] && f.Column == name:
				next = asGeom(next)
			case bare && d.bytesText[name] && equalityOp(f.Op):
				return bytesCondition(d, col, f, next)
			case bare && d.Name == "sqlite" && d.binary != nil && equalityOp(f.Op):
				if _, ok := d.stored(name, f.Value); ok && f.Op == "=" {
					f.Op = "IN"
				} else if ok && f.Op == "<>" {
					f.Op = "NOT IN"
				}
				if strings.HasSuffix(f.Op, "IN") {
					next = d.alsoStored(name, next)
				}
			case bare && ComparesValues(f.Op) && (d.loose[name] || d.binary[name] || d.flag[name] && f.Column == name):
				if d.loose[name] || d.flag[name] {
					if s, ok, err := looseCondition(d, col, f, next); ok || err != nil {
						return s, err
					}
				}
				if d.binary[name] {
					next = asBytes(next)
				}
			}
			return oneCondition(d, col, f, next)
		}
		if f.Column == AnyColumn {
			if len(cols) == 0 {
				return "", nil, fmt.Errorf("filter on any column needs the column list")
			}
			var ors []string
			for _, c := range cols {
				col := d.Quote(c)
				if isLikeOp(f.Op) || equalityOp(f.Op) && d.CastText != nil && d.padded[c] == "" && !oracleWhole[d.oracle[c]] { // LIKE needs text, and = across mixed column types compares as text (MySQL would coerce 'bob' to 0 and match every zero); <, > must compare natively or 10 < 9 as strings
					col = d.textOf(c)
				}
				s, err := cond(c, col)
				if err != nil {
					return "", nil, err
				}
				if NegatedOp(f.Op) { // NULL does not contain x either, but NULL NOT LIKE is not true
					s = "(" + s + " OR " + d.Quote(c) + " IS NULL)"
				}
				ors = append(ors, s)
			}
			parts = append(parts, "("+strings.Join(ors, anyJoin(f.Op))+")")
			continue
		}
		col := d.Quote(f.Column)
		if isLikeOp(f.Op) && (d.LikeCast || d.shown[f.Column] != "") {
			if d.Name == "clickhouse" && d.nested[f.Column] != "" && d.shown[f.Column] == "" {
				return "", nil, fmt.Errorf("%s: the text of a column of type %s cannot be searched. Use a raw SQL condition", f.Column, d.nested[f.Column])
			}
			col = d.textOf(f.Column)
		}
		s, err := cond(f.Column, col)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, s)
	}
	join := " AND "
	if fs.Or {
		join = " OR "
	}
	return strings.Join(parts, join), args, nil
}

// WhereText renders the active filters as a WHERE body with every value inlined as a literal, for display
// (the filter bar's SQL popover). Nothing runs it.
func WhereText(d Dialect, fs FilterSet, cols []string) (string, error) {
	_, args, err := fs.Where(d, cols, 1)
	if err != nil {
		return "", err
	}
	lit := d
	lit.Param = func(n int) string { return d.Literal(args[n-1]) }
	w, _, err := fs.Where(lit, cols, 1)
	return w, err
}

func isLikeOp(op string) bool {
	switch op {
	case "LIKE", "ILIKE", "Contains", "Not contains", "Has prefix", "Has suffix":
		return true
	}
	return false
}

// ComparesValues says whether an operator compares with values of the column's own type (not a text search or NULL test).
func ComparesValues(op string) bool { return !isLikeOp(op) && !strings.HasPrefix(op, "IS ") }

func oneCondition(d Dialect, col string, f Filter, next func(any) string) (string, error) {
	like := "LIKE"
	if d.ILike {
		like = "ILIKE" // TablePlus: Contains/prefix/suffix are case-insensitive on PostgreSQL
	}
	if d.Funcs {
		switch f.Op {
		case "Contains":
			return "contains(" + col + ", " + next(f.Value) + ")", nil
		case "Not contains":
			return "NOT contains(" + col + ", " + next(f.Value) + ")", nil
		case "Has prefix":
			return "begins_with(" + col + ", " + next(f.Value) + ")", nil
		case "LIKE", "ILIKE", "Has suffix":
			return "", fmt.Errorf("%s is not supported by PartiQL on DynamoDB", f.Op)
		}
	}
	switch f.Op {
	case "=", "<>", "<", ">", "<=", ">=":
		return col + " " + f.Op + " " + next(f.Value), nil
	case "IS NULL", "IS NOT NULL":
		return col + " " + f.Op, nil
	case "IN", "NOT IN":
		items := SplitList(f.Value)
		ph := make([]string, len(items))
		for i, it := range items {
			ph[i] = next(it)
		}
		return col + " " + f.Op + " (" + strings.Join(ph, ", ") + ")", nil
	case "BETWEEN", "NOT BETWEEN":
		lo, hi, err := SplitBetween(f.Value)
		if err != nil {
			return "", err
		}
		a := next(lo)
		return col + " " + f.Op + " " + a + " AND " + next(hi), nil
	case "LIKE", "ILIKE":
		return col + " " + f.Op + " " + next(f.Value), nil
	case "Contains":
		return col + " " + like + " " + next("%"+d.likeEscape(f.Value)+"%") + d.LikeTail, nil
	case "Not contains":
		return col + " NOT " + like + " " + next("%"+d.likeEscape(f.Value)+"%") + d.LikeTail, nil
	case "Has prefix":
		return col + " " + like + " " + next(d.likeEscape(f.Value)+"%") + d.LikeTail, nil
	case "Has suffix":
		return col + " " + like + " " + next("%"+d.likeEscape(f.Value)) + d.LikeTail, nil
	}
	return "", fmt.Errorf("unknown filter operator %q", f.Op)
}

// BuildSelect renders the table-browse SELECT for SQL dialects. allCols feeds Any-column filters.
func BuildSelect(d Dialect, q RowQuery, allCols []string) (string, []any, error) {
	sel := "*"
	if len(q.Columns) > 0 {
		qs := make([]string, len(q.Columns))
		for i, c := range q.Columns {
			qs[i] = d.Quote(c)
		}
		sel = strings.Join(qs, ", ")
	}
	var b strings.Builder
	b.WriteString("SELECT " + sel + " FROM " + d.QualifiedName(q.ObjRef))
	where, args, err := q.Filters.Where(d, allCols, 1)
	if err != nil {
		return "", nil, err
	}
	if q.Seek != nil && d.Name != "cql" {
		after := d.Quote(q.Seek.Column) + " > " + strconv.FormatInt(q.Seek.After, 10)
		if where != "" {
			where = "(" + where + ") AND " + after // the filters may be joined by OR
		} else {
			where = after
		}
	}
	if q.At != nil {
		beside := q.At.after(d, func(col string, v any) string {
			args = append(args, v)
			pre, post := castsTo(d.bindKey[col])
			return pre + d.Param(len(args)) + post
		})
		if where != "" {
			beside = "(" + where + ") AND " + beside
		}
		where = beside
	}
	if where != "" {
		b.WriteString(" WHERE " + where)
	}
	sort := q.order(d)
	if q.At != nil {
		q.Offset, sort = 0, slices.Clone(q.At.Order)
		for i := range sort {
			sort[i].Desc = sort[i].Desc != q.At.Back
		}
	}
	if len(q.Key) > 0 {
		q.Tie = nil
	}
	if len(sort)+len(q.Tie) > 0 {
		o := make([]string, len(sort), len(sort)+len(q.Tie))
		for i, s := range sort {
			o[i] = d.Quote(s.Column)
			if d.unsorted[s.Column] {
				o[i] = d.CastText(o[i])
			}
			if s.Desc {
				o[i] += " DESC"
			}
		}
		for _, e := range q.Tie {
			if len(sort) > 0 && sort[len(sort)-1].Desc {
				e += " DESC"
			}
			o = append(o, e)
		}
		b.WriteString(" ORDER BY " + strings.Join(o, ", "))
	}
	b.WriteString(d.PageTail(q.Limit, q.Offset, len(sort)+len(q.Tie) > 0))
	return b.String(), args, nil
}

// BuildCount renders SELECT COUNT(*) with the same filters.
func BuildCount(d Dialect, q RowQuery, allCols []string) (string, []any, error) {
	where, args, err := q.Filters.Where(d, allCols, 1)
	if err != nil {
		return "", nil, err
	}
	s := "SELECT COUNT(*) FROM " + d.QualifiedName(q.ObjRef)
	if where != "" {
		s += " WHERE " + where
	}
	return s, args, nil
}

// BulkUpdate renders UPDATE ref SET set... WHERE <filters> (ALTER TABLE ... UPDATE on ClickHouse), with
// Display inlining every value. cols feeds Any-column filters. It refuses an empty filter set: updating
// every row has to be a deliberate statement typed in the editor.
func BulkUpdate(d Dialect, ref ObjRef, fs FilterSet, set []KeyVal, cols []string) (Statement, error) {
	if len(set) == 0 {
		return Statement{}, fmt.Errorf("bulk update without columns to set")
	}
	if len(fs.Active()) == 0 {
		return Statement{}, fmt.Errorf("bulk update needs at least one active filter")
	}
	b := &builder{d: d}
	if d.Mutate {
		b.raw("ALTER TABLE " + d.QualifiedName(ref) + " UPDATE ")
	} else {
		b.raw("UPDATE " + d.QualifiedName(ref) + " SET ")
	}
	for i, kv := range set {
		if i > 0 {
			b.raw(", ")
		}
		b.raw(d.Quote(kv.Col) + " = ")
		b.val(bound(kv, d.bind))
	}
	start := len(b.args) + 1
	where, args, err := fs.Where(d, cols, start)
	if err != nil {
		return Statement{}, err
	}
	lit := d // second pass: placeholders become literals for Display
	lit.Param = func(n int) string { return d.Literal(args[n-start]) }
	disp, _, _ := fs.Where(lit, cols, start)
	b.text.WriteString(" WHERE " + where)
	b.disp.WriteString(" WHERE " + disp)
	b.args = append(b.args, args...)
	return Statement{Text: b.text.String(), Args: b.args, Display: b.disp.String()}, nil
}
