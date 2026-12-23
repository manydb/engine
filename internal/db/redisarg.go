package db

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RedisArg writes s as one argument of a Redis command line, the way redis-cli reads it back.
func RedisArg(s string) string {
	bare := s != ""
	for _, r := range s {
		if !(r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-.:/@%+=,*", r))) {
			bare = false
			break
		}
	}
	if bare {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && w == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case !unicode.IsPrint(r):
			for _, c := range []byte(s[i : i+w]) {
				fmt.Fprintf(&b, `\x%02x`, c)
			}
		default:
			b.WriteRune(r)
		}
		i += w
	}
	b.WriteByte('"')
	return b.String()
}

// RedisKeyArg is RedisArg for a key as the sidebar names it: one that starts with a quote is written as an argument
// already (its real name has bytes that are not text, or starts with a quote).
func RedisKeyArg(name string) string {
	if strings.HasPrefix(name, `"`) {
		return name
	}
	return RedisArg(name)
}
