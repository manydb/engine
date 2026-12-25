package db

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Dialect carries the per-engine SQL spelling the shared planner/filter code needs.
type Dialect struct {
	Name     string
	Quote    func(ident string) string
	Param    func(n int) string // 1-based placeholder
	ILike    bool               // supports ILIKE
	Mutate   bool               // ClickHouse: UPDATE/DELETE are ALTER TABLE ... mutations
	NowExpr  string
	CastText func(expr string) string // for Any-column filters
	// LikeCast: LIKE/ILIKE only accept text, so non-text columns are cast first (PostgreSQL, ClickHouse).
	LikeCast bool
	// BackslashEscapes: string literals read a backslash as an escape (MySQL, ClickHouse).
	BackslashEscapes bool
	// Funcs: Contains / Has prefix render as contains(col, ?) / begins_with(col, ?) (PartiQL has no LIKE).
	Funcs bool
	// Page renders the row-limiting tail of a SELECT for engines without LIMIT/OFFSET (SQL Server, Oracle).
	// ordered says whether the statement already ends in an ORDER BY. Nil = " LIMIT n [OFFSET m]".
	Page func(limit, offset int, ordered bool) string
	// LikeTail follows the pattern of a Contains / Has prefix / Has suffix filter: engines whose LIKE has no
	// default escape character need " ESCAPE '\'" there, or an escaped % in the value would match anything.
	LikeTail string
	// LikeBrackets: [ opens a character class in LIKE patterns (SQL Server), so it is escaped as well.
	LikeBrackets bool
	// NoBool: there are no TRUE / FALSE literals; booleans display as 1 / 0 (SQL Server, Oracle).
	NoBool bool
	// NoDefaultKeyword: VALUES (DEFAULT) is a syntax error (SQLite): the column is left out instead.
	NoDefaultKeyword bool
	// NoDefaultValues: there is no INSERT ... DEFAULT VALUES (Oracle, Snowflake, BigQuery).
	NoDefaultValues bool
	// BareAlias: a derived table's alias is written without AS (Oracle).
	BareAlias bool
	// Cond renders a whole filter itself, for engines whose conditions are not SQL's (InfluxQL).
	Cond func(col string, f Filter) (string, error)
	// padded are the columns that blanks fill up to their length, where a bound text is compared with those blanks: the
	// type a value is cast to, by column name (Oracle CHAR and NCHAR, see WithColumns).
	padded map[string]string
	// binary are the columns that hold bytes: a filter value spelled \x and hex digits, as cells show them, is bound as
	// bytes (see WithColumns).
	binary map[string]bool
	// oracle are the types of Oracle's columns: a CLOB, say, is compared with a function (see OracleCompare).
	oracle map[string]string
	// loose are the SQLite columns that keep a number and the same digits as text apart: a comparison converts nothing there.
	loose map[string]bool
	// flag are SQLite's BOOLEAN columns: true and false are stored as 1 and 0 there, and by some programs as text.
	flag map[string]bool
	// json are the types (json or jsonb) of the JSON columns: a value is compared with them as JSON, not as text.
	json map[string]string
	// unsorted are the PostgreSQL columns of a type without an order: they are sorted by their text.
	unsorted map[string]bool
	// nested are the types of the columns whose values have parts (arrays, maps, tuples, structs, PostgreSQL's composites), or
	// no comparison at all (PostgreSQL's xml and point): a value is compared with what their cells show.
	nested map[string]string
	// shown are the expressions for the text that cells show, of the columns where CastText gives another.
	shown map[string]string
	// bind, bindKey and noList are those columns of CockroachDB, see Column.
	bind, bindKey map[string][]string
	noList        map[string]bool
	// number are the types of MySQL's numeric columns: text that is no number would count as 0 there.
	number map[string]string
	// spatial: the columns of MySQL that hold a geometry (asGeom)
	spatial map[string]bool
	// bytesText are the text columns of ClickHouse, which hold any bytes: see bytesCondition.
	bytesText map[string]bool
	// anyRules: text with a backslash is spelled so that it reads the same whatever the session's string rules are.
	anyRules bool
	// joins: a byte beyond ASCII may take the backslash after it along; text that is all ASCII needs no such spelling.
	joins bool
}

// PageTail is the row-limiting clause for limit rows after offset.
func (d Dialect) PageTail(limit, offset int, ordered bool) string {
	if d.Page != nil {
		return d.Page(limit, offset, ordered)
	}
	if limit <= 0 {
		return ""
	}
	t := " LIMIT " + strconv.Itoa(limit)
	if offset > 0 {
		t += " OFFSET " + strconv.Itoa(offset)
	}
	return t
}

func quoteWith(q string) func(string) string {
	return func(s string) string { return q + strings.ReplaceAll(s, q, q+q) + q }
}

// chQuote: ClickHouse reads a backslash as an escape inside backticks, so it must be escaped too,
// otherwise a name ending in a backslash would swallow the closing quote.
func chQuote(s string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(s) + "`"
}

var (
	PG         = Dialect{Name: "postgres", Quote: quoteWith(`"`), Param: func(n int) string { return "$" + strconv.Itoa(n) }, ILike: true, NowExpr: "NOW()", LikeCast: true, CastText: func(e string) string { return "CAST(" + e + " AS TEXT)" }}
	MySQL      = Dialect{Name: "mysql", Quote: quoteWith("`"), Param: func(int) string { return "?" }, NowExpr: "NOW()", BackslashEscapes: true, CastText: func(e string) string { return "CAST(" + e + " AS CHAR)" }}
	ClickHouse = Dialect{Name: "clickhouse", Quote: chQuote, Param: func(int) string { return "?" }, Mutate: true, NowExpr: "now()", LikeCast: true, BackslashEscapes: true, CastText: func(e string) string { return "toString(" + e + ")" }}
)

// extraDialects holds dialects registered with RegisterDialect (drivers call it from init()).
var extraDialects = map[string]Dialect{}

func RegisterDialect(d Dialect) { extraDialects[d.Name] = d }

func init() {
	esc := ` ESCAPE '\'`
	RegisterDialect(Dialect{Name: "sqlite", Quote: quoteWith(`"`), Param: func(int) string { return "?" }, NowExpr: "CURRENT_TIMESTAMP",
		LikeTail: esc, NoDefaultKeyword: true, CastText: func(e string) string { return "CAST(" + e + " AS TEXT)" }})
	RegisterDialect(Dialect{Name: "duckdb", Quote: quoteWith(`"`), Param: func(n int) string { return "$" + strconv.Itoa(n) }, ILike: true, NowExpr: "now()",
		LikeTail: esc, LikeCast: true, CastText: func(e string) string { return "CAST(" + e + " AS VARCHAR)" }})
	// SQL Server: [name] quoting, @p1 parameters, OFFSET / FETCH paging (which needs an ORDER BY).
	RegisterDialect(Dialect{Name: "mssql", Quote: func(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" },
		Param: func(n int) string { return "@p" + strconv.Itoa(n) }, NowExpr: "SYSDATETIME()", LikeTail: esc, LikeBrackets: true, NoBool: true, LikeCast: true,
		CastText: func(e string) string { return "CAST(" + e + " AS NVARCHAR(MAX))" },
		Page: func(limit, offset int, ordered bool) string {
			if limit <= 0 {
				return ""
			}
			t := ""
			if !ordered {
				t = " ORDER BY (SELECT NULL)"
			}
			return t + " OFFSET " + strconv.Itoa(offset) + " ROWS FETCH NEXT " + strconv.Itoa(limit) + " ROWS ONLY"
		}})
	// Oracle 12c and later: :1 parameters, OFFSET / FETCH paging, no AS before a table alias.
	RegisterDialect(Dialect{Name: "oracle", Quote: quoteWith(`"`), Param: func(n int) string { return ":" + strconv.Itoa(n) }, NowExpr: "SYSTIMESTAMP",
		LikeTail: esc, NoBool: true, NoDefaultValues: true, BareAlias: true, LikeCast: true,
		CastText: func(e string) string { return "TO_CHAR(" + e + ")" },
		Page: func(limit, offset int, _ bool) string {
			if limit <= 0 {
				return ""
			}
			return " OFFSET " + strconv.Itoa(offset) + " ROWS FETCH NEXT " + strconv.Itoa(limit) + " ROWS ONLY"
		}})
	// Snowflake reads a backslash as an escape inside '...', so the ESCAPE character is spelled '\\'.
	RegisterDialect(Dialect{Name: "snowflake", Quote: quoteWith(`"`), Param: func(int) string { return "?" }, ILike: true, NowExpr: "CURRENT_TIMESTAMP()",
		LikeTail: ` ESCAPE '\\'`, BackslashEscapes: true, NoDefaultValues: true, LikeCast: true,
		CastText: func(e string) string { return "TO_VARCHAR(" + e + ")" }})
	// BigQuery: `name` quoting (a backslash escapes inside it), positional ? parameters; LIKE escapes with a backslash by itself.
	RegisterDialect(Dialect{Name: "bigquery", Quote: func(s string) string { return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(s) + "`" },
		Param: func(int) string { return "?" }, NowExpr: "CURRENT_TIMESTAMP()", BackslashEscapes: true, NoDefaultValues: true, LikeCast: true,
		CastText: func(e string) string { return "CAST(" + e + " AS STRING)" }})
}

func DialectFor(name string) (Dialect, bool) {
	if base, lex := cutLexer(name); lex != "" {
		d, ok := DialectFor(base)
		if d.anyRules = !strings.Contains(lex, LexRedshift); !d.anyRules { // E'' is not in its documentation
			d.BackslashEscapes = true
		}
		d.joins = lex == LexMultibyte
		return d, ok
	}
	if d, ok := extraDialects[name]; ok {
		return d, true
	}
	switch name {
	case "postgres":
		return PG, true
	case "mysql":
		return MySQL, true
	case "clickhouse":
		return ClickHouse, true
	}
	return Dialect{}, false
}

// QualifiedName quotes schema.name, skipping an empty schema.
func (d Dialect) QualifiedName(ref ObjRef) string {
	if ref.Schema == "" {
		return d.Quote(ref.Name)
	}
	return d.Quote(ref.Schema) + "." + d.Quote(ref.Name)
}

// BytesLiteral spells binary data so that the engine reads bytes, not the text of the hex digits.
func (d Dialect) BytesLiteral(b []byte) string {
	switch d.Name {
	case "mysql", "sqlite", "clickhouse", "snowflake", "athena", "influxsql":
		return fmt.Sprintf("X'%x'", b)
	case "mssql", "cql":
		return fmt.Sprintf("0x%x", b)
	case "oracle":
		return fmt.Sprintf("HEXTORAW('%x')", b)
	case "duckdb":
		return fmt.Sprintf("from_hex('%x')", b)
	case "bigquery":
		return fmt.Sprintf("FROM_HEX('%x')", b)
	}
	return fmt.Sprintf("'\\x%x'", b)
}

// UnicodeLiteral is Literal for a place that holds nothing but Unicode text: a text that is not UTF-8 is written by its bytes.
func (d Dialect) UnicodeLiteral(v any) string {
	s, ok := v.(string)
	if !ok || utf8.ValidString(s) {
		return d.Literal(v)
	}
	if d.Name == "sqlite" { // X'…' alone is a BLOB
		return "CAST(" + d.BytesLiteral([]byte(s)) + " AS TEXT)"
	}
	return d.BytesLiteral([]byte(s))
}

// bigQueryText: a doubled quote is two strings in a row to BigQuery, and a '...' string cannot span lines.
func bigQueryText(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
}

// Literal renders v as a SQL literal for Preview/history display (never used for execution).
func (d Dialect) Literal(v any) string {
	if t, ok := v.(time.Time); ok && t.Location() == dayOnly {
		return "'" + FormatValue(t) + "'"
	}
	switch x := v.(type) {
	case nil:
		return "NULL"
	case special:
		switch x {
		case Null:
			return "NULL"
		case Default:
			return "DEFAULT"
		default:
			return "''"
		}
	case Expr:
		return string(x)
	case string:
		if d.Name == "bigquery" {
			return bigQueryText(x)
		}
		if d.Name == "duckdb" && strings.Contains(x, "\r") {
			return duckText(x)
		}
		if strings.Contains(x, `\`) {
			switch {
			case !d.anyRules, d.joins && !strings.ContainsFunc(x, func(r rune) bool { return r > 127 }):
			case d.Name == "mysql":
				return fmt.Sprintf("_utf8mb4 X'%X'", x)
			case d.Name == "postgres":
				return pgText(x)
			}
		}
		if d.BackslashEscapes { // the displayed literal must mean what the server will read
			x = strings.ReplaceAll(x, `\`, `\\`)
		}
		if d.Name == "clickhouse" { // it fills a short FixedString up with NULs, and a file with those is taken for no text
			x = strings.ReplaceAll(x, "\x00", `\0`)
		}
		text := "'" + strings.ReplaceAll(x, "'", "''") + "'"
		if d.Name == "mssql" && strings.ContainsFunc(x, func(r rune) bool { return r > unicode.MaxASCII }) { // without the N the text goes through the database's code page
			text = "N" + text
		}
		return text
	case []byte:
		return d.BytesLiteral(x)
	case RowID:
		return d.Literal(x.ID)
	case bool:
		if d.NoBool {
			if x {
				return "1"
			}
			return "0"
		}
		if x {
			return "TRUE"
		}
		return "FALSE"
	case time.Time:
		return "'" + x.Format("2006-01-02 15:04:05.999999999") + "'"
	default:
		return fmt.Sprint(x)
	}
}
