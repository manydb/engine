package db

import (
	"fmt"
	"strings"
)

// How a session reads strings, when that is not its dialect's default (Capabilities.Strings, joined with +). A name with
// one of these behind a + is taken by IsReadOnly, Split, Bind, Params and DialectFor wherever they take a dialect.
const (
	LexEscapes   = "escapes"   // PostgreSQL with standard_conforming_strings off: a backslash escapes in '...'
	LexRedshift  = "redshift"  // the same, always
	LexPlain     = "plain"     // MySQL with NO_BACKSLASH_ESCAPES: a backslash is a character like any other
	LexAnsi      = "ansi"      // MySQL with ANSI_QUOTES: "..." is a name, without escapes
	LexMultibyte = "multibyte" // MySQL with a character set in which a backslash can be the second byte of a character
	LexCockroach = "cockroach" // PostgreSQL's dialect read by CockroachDB: b'...' has backslash escapes, only a line feed ends a -- comment
	LexUnsure    = "unsure"    // the rules may have changed by the time the text runs: values are spelled to read the same under all
)

// Lexer is the dialect name with the string rules of the session.
func (c Capabilities) Lexer() string {
	if c.Strings == "" {
		return c.Dialect
	}
	return c.Dialect + "+" + c.Strings
}

// BindLexer is Lexer for values written into stmts, one of which may change the rules for those after it.
func (c Capabilities) BindLexer(stmts []Stmt) string {
	for _, s := range stmts {
		if c.Dialect != "mssql" && ChangesSession(c.Dialect, s.Text) {
			return c.Lexer() + "+" + LexUnsure
		}
	}
	return c.Lexer()
}

func cutLexer(name string) (dialect, rules string) {
	dialect, rules, _ = strings.Cut(name, "+")
	return dialect, rules
}

// escapes says whether a backslash escapes in a literal of base that opens with quote, under rules; def is the
// dialect's own answer.
func escapes(rules string, quote byte, def bool) bool {
	switch {
	case rules == "" || quote == '`':
		return def
	case strings.Contains(rules, LexEscapes) || strings.Contains(rules, LexRedshift):
		return def || quote == '\''
	case strings.Contains(rules, LexPlain):
		return false
	case strings.Contains(rules, LexAnsi):
		return def && quote != '"'
	}
	return def
}

// mayJoin finds a byte that a multi-byte character set may take together with the special character behind it.
func mayJoin(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] > 127 && (s[i+1] == '\\' || s[i+1] == '`') {
			return true
		}
	}
	return false
}

// MySQLStrings is Capabilities.Strings for a session with this sql_mode and character_set_client.
func MySQLStrings(mode, charset string) string {
	var out []string
	for _, m := range strings.Split(strings.ToUpper(mode), ",") {
		switch m {
		case "NO_BACKSLASH_ESCAPES":
			out = append(out, LexPlain)
		case "ANSI_QUOTES":
			out = append(out, LexAnsi)
		}
	}
	switch strings.ToLower(charset) {
	case "big5", "gbk", "sjis", "cp932", "gb18030":
		out = append(out, LexMultibyte)
	}
	return strings.Join(out, "+")
}

// pgText spells a value with a backslash the same for both settings of standard_conforming_strings. Characters beyond
// ASCII right before a backslash are escaped too: some client encodings take the two for one character.
func pgText(s string) string {
	var b strings.Builder
	b.WriteString("E'")
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		if r[i] > 127 {
			j := i
			for j < len(r) && r[j] > 127 {
				j++
			}
			for ; i < j; i++ {
				if j < len(r) && r[j] == '\\' {
					b.WriteString(uEscape(r[i]))
				} else {
					b.WriteRune(r[i])
				}
			}
			i--
			continue
		}
		switch r[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`''`)
		default:
			b.WriteRune(r[i])
		}
	}
	return b.String() + "'"
}

func uEscape(r rune) string {
	if r > 0xffff {
		return fmt.Sprintf(`\U%08X`, r)
	}
	return fmt.Sprintf(`\u%04X`, r)
}
