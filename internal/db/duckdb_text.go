package db

import (
	"fmt"
	"strings"
)

// The duckdb tool reads its script line by line: the \r of a \r\n is lost, inside a string too, and a NUL ends the line.
// Nothing says so, and the text that arrives may be the key of another row.

// duckText is the literal of a text with a \r that comes through whole, also from an export file that the tool runs.
func duckText(s string) string {
	return "e'" + strings.NewReplacer(`\`, `\\`, "'", "''", "\r", `\r`).Replace(s) + "'"
}

// duckString writes the inside of a '...' or, with esc, of an E'...' string without a \r and a NUL. No escape stands for a
// NUL in DuckDB, chr(0) does.
func duckString(in string, esc bool) string {
	var b strings.Builder
	b.WriteString("e'")
	nul := false
	for i := 0; i < len(in); i++ {
		switch c := in[i]; {
		case c == '\r':
			b.WriteString(`\r`)
		case c == 0:
			nul = true
			b.WriteString("' || chr(0) || e'")
		case c == '\\' && !esc:
			b.WriteString(`\\`)
		case c == '\\' && i+1 < len(in):
			if in[i+1] != '\r' && in[i+1] != 0 { // a backslash before one of these two says nothing
				b.WriteString(in[i : i+2])
				i++
			}
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	if nul {
		return "(" + b.String() + ")"
	}
	return b.String()
}

// DuckDBScript writes a statement for the duckdb tool so that every text in it arrives as it is. A name that the tool
// would change is refused.
func DuckDBScript(stmt string) (string, error) {
	if !strings.Contains(stmt, "\r\n") && !strings.Contains(stmt, "\x00") {
		return stmt, nil
	}
	var b strings.Builder
	r, from := rulesFor("duckdb"), 0
	for i := 0; i < len(stmt); {
		if stmt[i] == 0 {
			return "", fmt.Errorf("the statement holds a NUL character outside a text")
		}
		end, comment := opaqueEnd("duckdb", "", r, stmt, i, tok{})
		if end <= i {
			i++
			continue
		}
		s := stmt[i:end]
		switch {
		case comment:
			if strings.Contains(s, "\x00") {
				return "", fmt.Errorf("the statement holds a NUL character in a comment")
			}
		case !strings.Contains(s, "\r\n") && !strings.Contains(s, "\x00"):
		case s[0] == '"':
			return "", fmt.Errorf("the name %q holds a Windows line break or a NUL character, which the duckdb tool cannot read in a name", s)
		case s[0] == '$':
			tag := dollarTag(stmt, i)
			if len(s) < 2*len(tag) || !strings.HasSuffix(s, tag) {
				return "", fmt.Errorf("a text that starts with %s does not end", tag)
			}
			b.WriteString(stmt[from:i] + duckString(strings.ReplaceAll(s[len(tag):len(s)-len(tag)], "'", "''"), false))
			from = end
		case s[0] == '\'':
			esc := pgEscapes(stmt, i)
			if i > 0 && strings.IndexByte("xXbB", stmt[i-1]) >= 0 && (i < 2 || !pgIdent(stmt[i-2])) { // digits, with nothing to lose: DuckDB says what is wrong
				if strings.Contains(s, "\x00") {
					return "", fmt.Errorf("the statement holds a NUL character outside a text")
				}
				break
			}
			text, ok := duckParts(s, esc)
			if !ok {
				return "", fmt.Errorf("a text does not end: a quote is missing")
			}
			start := i
			if esc {
				start-- // the E
			}
			b.WriteString(stmt[from:start])
			if start > 0 && wordByte(stmt[start-1]) { // DATE'...'
				b.WriteByte(' ')
			}
			b.WriteString(text)
			from = end
		}
		i = end
	}
	return b.String() + stmt[from:], nil
}

// duckParts is duckString for a whole string as pgString finds it: 'a' and 'b' with a line break between them are one.
func duckParts(s string, esc bool) (string, bool) {
	var in strings.Builder
	for i := 0; ; {
		end := skipQuoted(s, i, esc)
		if end > len(s) || end-i < 2 || s[end-1] != '\'' {
			return "", false
		}
		in.WriteString(s[i+1 : end-1])
		if i = pgStringGoesOn(s, end); i == 0 {
			return duckString(in.String(), esc), true
		}
	}
}
