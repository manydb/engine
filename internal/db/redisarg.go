package db

import (
	"errors"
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

// RedisArgs splits one command line with redis-cli style quoting: double quotes honor
// \" \\ \n \r \t \b \a \xHH, single quotes are literal.
func RedisArgs(line string) ([]string, error) {
	var args []string
	i, n := 0, len(line)
	space := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
	for {
		for i < n && space(line[i]) {
			i++
		}
		if i >= n {
			return args, nil
		}
		var b []byte
		switch line[i] {
		case '"':
			i++
			closed := false
			for i < n && !closed {
				c := line[i]
				switch {
				case c == '\\' && i+1 < n:
					i++
					switch e := line[i]; {
					case e == 'x' && i+2 < n && unhex(line[i+1]) >= 0 && unhex(line[i+2]) >= 0:
						b = append(b, byte(unhex(line[i+1])<<4|unhex(line[i+2])))
						i += 2
					case e == 'n':
						b = append(b, '\n')
					case e == 'r':
						b = append(b, '\r')
					case e == 't':
						b = append(b, '\t')
					case e == 'b':
						b = append(b, '\b')
					case e == 'a':
						b = append(b, '\a')
					default:
						b = append(b, e)
					}
				case c == '"':
					closed = true
				default:
					b = append(b, c)
				}
				i++
			}
			if !closed {
				return nil, errors.New("unterminated double quote")
			}
		case '\'':
			j := strings.IndexByte(line[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("unterminated single quote")
			}
			b = []byte(line[i+1 : i+1+j])
			i += j + 2
		default:
			j := i
			for j < n && !space(line[j]) {
				j++
			}
			b = []byte(line[i:j])
			i = j
		}
		if i < n && !space(line[i]) {
			return nil, errors.New("closing quote must be followed by a space")
		}
		args = append(args, string(b))
	}
}

func unhex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}
