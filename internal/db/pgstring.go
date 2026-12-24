package db

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// pgIdent says whether b can stand in a PostgreSQL name after its first character.
func pgIdent(b byte) bool { return identByte(b) || b == '$' }

// pgEscapes says whether the quote at i opens an E'...' string: the E is a word of its own, not the end of a name.
func pgEscapes(s string, i int) bool {
	return i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') && (i < 2 || !pgIdent(s[i-2]))
}

// pgEscapesIn is pgEscapes under the rules of a session: CockroachDB's b'...' escapes like E'...'.
func pgEscapesIn(lex, s string, i int) bool {
	return pgEscapes(s, i) || strings.Contains(lex, LexCockroach) && i > 0 && s[i-1] == 'b' && (i < 2 || !pgIdent(s[i-2]))
}

// pgString is the index after the PostgreSQL string that opens at i. Strings with a line break between them are one, and
// those after the first are read by the rules of the first, so E'...' makes a backslash escape in all of them.
func pgString(s string, i int, esc bool) int {
	for {
		i = min(skipQuoted(s, i, esc), len(s))
		next := pgStringGoesOn(s, i)
		if next == 0 {
			return i
		}
		i = next
	}
}

// pgStringGoesOn is the index of the quote that continues a string which ended before i, 0 when none does.
func pgStringGoesOn(s string, i int) int {
	line := false
	for i < len(s) {
		switch c := s[i]; {
		case c == '\n' || c == '\r':
			line = true
			i++
		case c == ' ' || c == '\t' || c == '\f' || c == '\v':
			i++
		case strings.HasPrefix(s[i:], "--"):
			for i < len(s) && s[i] != '\n' && s[i] != '\r' {
				i++
			}
		case c == '\'' && line:
			return i
		default:
			return 0
		}
	}
	return 0
}

// pgStringValue is what the string s[from:end] of pgString says.
func pgStringValue(s string, from, end int, esc bool) string {
	var b strings.Builder
	for i := from; ; {
		j := min(skipQuoted(s, i, esc), end)
		part := s[i+1 : j]
		if j > i+1 && s[j-1] == '\'' {
			part = s[i+1 : j-1]
		}
		b.WriteString(strings.ReplaceAll(part, "''", "'"))
		next := pgStringGoesOn(s[:end], j)
		if next == 0 {
			break
		}
		i = next
	}
	if !esc {
		return b.String()
	}
	return pgUnescape(b.String())
}

// pgUnescape resolves the backslash escapes of an E'...' string.
func pgUnescape(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var b strings.Builder
	number := func(i, most, base int) (int64, int) {
		n := i
		for n < len(s) && n < i+most {
			if _, err := strconv.ParseInt(s[n:n+1], base, 32); err != nil {
				break
			}
			n++
		}
		v, _ := strconv.ParseInt(s[i:n], base, 64)
		return v, n
	}
	for i := 0; i < len(s); {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			i++
			continue
		}
		c := s[i+1]
		i += 2
		switch {
		case strings.IndexByte("bfnrt", c) >= 0:
			b.WriteByte("\b\f\n\r\t"[strings.IndexByte("bfnrt", c)])
		case c >= '0' && c <= '7':
			v, n := number(i-1, 3, 8)
			b.WriteByte(byte(v))
			i = n
		case c == 'x':
			v, n := number(i, 2, 16)
			if n == i {
				b.WriteByte(c)
				break
			}
			b.WriteByte(byte(v))
			i = n
		case c == 'u' || c == 'U':
			v, n := number(i, map[byte]int{'u': 4, 'U': 8}[c], 16)
			if v > utf8.MaxRune {
				v = utf8.RuneError
			}
			b.WriteRune(rune(v))
			i = n
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
