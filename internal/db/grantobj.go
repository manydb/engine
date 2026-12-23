package db

import "strings"

// ObjectText writes the object of a grant as one line, "schema.table": a part that holds a dot or a quote is quoted,
// so that ParseObject finds the same two parts again.
func ObjectText(dialect string, parts ...string) string {
	q := objectQuote(dialect)
	out := make([]string, len(parts))
	for i, p := range parts {
		if out[i] = p; strings.ContainsAny(p, ".\"`") || strings.TrimSpace(p) != p {
			out[i] = q + strings.ReplaceAll(p, q, q+q) + q
		}
	}
	return strings.Join(out, ".")
}

// ParseObject reads what ObjectText wrote or a person typed. Without quotes the first dot divides; one part alone is table.
func ParseObject(dialect, s string) (schema, table string) {
	q := objectQuote(dialect)
	unquote := func(p string) string {
		if len(p) >= 2 && strings.HasPrefix(p, q) && strings.HasSuffix(p, q) {
			return strings.ReplaceAll(p[1:len(p)-1], q+q, q)
		}
		return p
	}
	from := 0
	if strings.HasPrefix(s, q) { // a quoted first part ends at a quote that is not doubled
		for i := 1; i < len(s); i++ {
			if s[i] != q[0] {
				continue
			}
			if i+1 < len(s) && s[i+1] == q[0] {
				i++
				continue
			}
			from = i
			break
		}
	}
	for i := from; i < len(s); i++ {
		if s[i] == '.' {
			return unquote(s[:i]), unquote(s[i+1:])
		}
	}
	return "", unquote(s)
}

func objectQuote(dialect string) string {
	if dialect == "mysql" {
		return "`"
	}
	return `"`
}
