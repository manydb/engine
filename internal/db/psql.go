package db

import (
	"fmt"
	"regexp"
	"strings"
)

// restrictLine is what pg_dump writes at the top and the end of a plain dump since August 2025. It only tells psql to
// refuse other backslash commands in between.
var restrictLine = regexp.MustCompile(`^\\(un)?restrict[ \t]+[A-Za-z0-9]+[ \t\r]*(\n|$)`)

// WithoutPsql takes \restrict and \unrestrict lines off the start of a statement that Split made of a PostgreSQL file
// ("" = nothing else is there). Any other psql command is an error: SQL has no backslash outside strings and comments.
func WithoutPsql(stmt string) (string, error) {
	if !strings.Contains(stmt, `\`) {
		return stmt, nil
	}
	for {
		i := codeStart(stmt)
		line := restrictLine.FindString(stmt[i:])
		if line == "" || !atLineStart(stmt, i) {
			break
		}
		stmt = strings.TrimSpace(stmt[:i] + stmt[i+len(line):])
	}
	w := scan("postgres", stmt)
	for i, t := range w {
		if t.s != `\` {
			continue
		}
		if i+1 < len(w) {
			t.s += w[i+1].s
		}
		return "", fmt.Errorf("%s is a command of the psql program, not SQL: take it out of the file, or use Restore, which runs the file with psql", t.s)
	}
	if len(w) == 0 {
		return "", nil
	}
	return stmt, nil
}

// codeStart is the index after the blanks and comments at the start of a PostgreSQL text.
func codeStart(s string) int {
	i := 0
	for i < len(s) {
		switch {
		case strings.IndexByte(" \t\r\n", s[i]) >= 0:
			i++
		case strings.HasPrefix(s[i:], "--"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			depth := 0
			for i < len(s) {
				if strings.HasPrefix(s[i:], "/*") {
					depth, i = depth+1, i+2
				} else if strings.HasPrefix(s[i:], "*/") {
					depth, i = depth-1, i+2
				} else {
					i++
				}
				if depth == 0 {
					break
				}
			}
		default:
			return i
		}
	}
	return i
}
