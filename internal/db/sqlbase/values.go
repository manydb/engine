package sqlbase

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
)

// Str renders a catalog cell as text ("" for NULL).
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}

// Int reads a catalog cell as a number (0 when it is not one).
func Int(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case uint64:
		return int64(x)
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case float64:
		return int64(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case nil:
		return 0
	}
	t := strings.TrimSpace(Str(v))
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(t, 64); err == nil {
		return int64(f)
	}
	return 0
}

// Bool reads a catalog cell as a flag: true, 1, t, y, yes (any case).
func Bool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case nil:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(Str(v))) {
	case "1", "t", "true", "y", "yes":
		return true
	}
	return false
}

// Widen converts the narrow Go number types to the shapes documented on db.Result.
func Widen(v any) any {
	switch x := v.(type) {
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int:
		return int64(x)
	case uint8:
		return uint64(x)
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint:
		return uint64(x)
	case float32:
		return float64(x)
	}
	return v
}

// Short is a 32-bit float with the digits the server's own client prints: 0.1, where float64(x) is 0.10000000149011612.
func Short(x float32) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64)
	return f
}

// RealKeys gives the keys that belong to a 32-bit float column the value the server compares with: no such column equals
// the 0.1 that Short shows. isReal answers by column name.
func RealKeys(key []db.KeyVal, isReal func(col string) bool) []db.KeyVal {
	out := slices.Clone(key)
	for i, kv := range out {
		if f, ok := kv.Val.(float64); ok && isReal(kv.Col) {
			out[i].Val = float64(float32(f))
		}
	}
	return out
}

// Lit renders a value as a SQL literal that is safe to execute on engines whose strings escape a quote by
// doubling it (backslash says a backslash is an escape too and has to be doubled). Statements go through it
// when the transport has no parameters (a command-line tool, a multi-statement HTTP request).
func Lit(v any, backslash bool, bytesLit func([]byte) string) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		if backslash {
			x = strings.ReplaceAll(x, `\`, `\\`)
		}
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	case []byte:
		if bytesLit != nil {
			return bytesLit(x)
		}
		return fmt.Sprintf("'\\x%x'", x)
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case time.Time:
		return "'" + x.Format("2006-01-02 15:04:05.999999999") + "'"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(x)
	}
	return Lit(fmt.Sprint(v), backslash, bytesLit)
}

// Inline replaces the placeholders of text (as param renders them, 1-based) with literals, outside strings,
// quoted names and comments. It is for engines whose transport cannot bind.
func Inline(text string, args []any, param func(int) string, lit func(any) string) (string, error) {
	if len(args) == 0 {
		return text, nil
	}
	positional := param(1) == param(2) // "?" style: take them in order
	var b strings.Builder
	next := 0
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(text) {
				if text[j] == c {
					if j+1 < len(text) && text[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j < len(text) {
				j++
			}
			b.WriteString(text[i:j])
			i = j
		case positional && strings.HasPrefix(text[i:], param(1)):
			if next >= len(args) {
				return "", fmt.Errorf("statement has more placeholders than values (%d)", len(args))
			}
			b.WriteString(lit(args[next]))
			next++
			i += len(param(1))
		case !positional && isParamStart(text, i, param):
			n, w := paramAt(text, i, param, len(args))
			if n == 0 {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteString(lit(args[n-1]))
			if n > next {
				next = n
			}
			i += w
		default:
			b.WriteByte(c)
			i++
		}
	}
	if next != len(args) {
		return "", fmt.Errorf("statement has %d placeholders for %d values", next, len(args))
	}
	return b.String(), nil
}

func isParamStart(text string, i int, param func(int) string) bool {
	p := param(1)
	return len(p) > 1 && strings.HasPrefix(text[i:], p[:len(p)-1])
}

// paramAt finds the highest-numbered placeholder that starts at i (so $12 is not read as $1).
func paramAt(text string, i int, param func(int) string, max int) (n, width int) {
	for k := max; k >= 1; k-- {
		p := param(k)
		if strings.HasPrefix(text[i:], p) {
			end := i + len(p)
			if end < len(text) && text[end] >= '0' && text[end] <= '9' {
				continue
			}
			return k, len(p)
		}
	}
	return 0, 0
}
