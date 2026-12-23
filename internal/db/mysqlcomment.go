package db

import (
	"regexp"
	"strings"
)

// versionedRe is the start of a comment whose text MySQL and MariaDB run, when they are of that version at least.
var versionedRe = regexp.MustCompile(`/\*M?!\d*`)

// maxVersioned is how many different versioned comments a statement may have and still be judged: 2^n readings.
const maxVersioned = 4

// versionedReadings are the texts that a statement with versioned comments can be to a server. Which of the comments it
// runs depends on its version, and MySQL never runs /*M! ... */, so each kind is taken for code and for a comment.
// Only /*! without a version always runs.
func versionedReadings(lexer, stmt string) []reading {
	var kinds []string
	seen := map[string]bool{"/*!": true}
	for _, k := range versionedRe.FindAllString(stmt, -1) { // also in a string: a reading more does no harm
		if !seen[k] {
			seen[k], kinds = true, append(kinds, k)
		}
	}
	if len(kinds) > maxVersioned {
		return nil
	}
	out := []reading{{lexer, stmt}} // as scan reads it, too: that is stricter about what stands around the comments
	for set := 0; set < 1<<len(kinds); set++ {
		runs := map[string]bool{"/*!": true}
		for i, k := range kinds {
			runs[k] = set&(1<<i) != 0
		}
		text, ok := runVersioned(lexer, stmt, runs)
		if !ok {
			return nil
		}
		out = append(out, reading{lexer, text})
	}
	return out
}

// runVersioned is stmt as a server reads it that runs the versioned comments in runs: those are code, all other comments
// are gone. ok is false when that cannot be said.
func runVersioned(lexer, s string, runs map[string]bool) (text string, ok bool) {
	_, lex := cutLexer(lexer)
	var b strings.Builder
	const gap = "/**/" // not a blank, which would make a comment of the -- in 5--/*!50000 3 */
	inside := false    // a versioned comment that runs. MySQL does not count them: the first */ ends all
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '#' || strings.HasPrefix(s[i:], "--") && (i+2 >= len(s) || s[i+2] <= ' '):
			for i < len(s) && s[i] != '\n' {
				i++
			}
			b.WriteString(gap)
		case strings.HasPrefix(s[i:], "/*"):
			kind := ""
			if strings.HasPrefix(s[i:], "/*!") || strings.HasPrefix(s[i:], "/*M!") {
				kind = versionedRe.FindString(s[i:])
			}
			switch {
			case kind == "":
				if i = commentEnd(s, i+2, false); i < 0 {
					return "", false
				}
			case runs[kind]:
				i, inside = i+len(kind), true
			default: // skipped with the plain comments in it; but /*M! is a plain comment itself to MySQL, and ends at the first */
				end := commentEnd(s, i+2, true)
				if end < 0 || kind[2] == 'M' && end != commentEnd(s, i+2, false) {
					return "", false
				}
				i = end
			}
			b.WriteString(gap)
		case inside && strings.HasPrefix(s[i:], "*/"):
			i, inside = i+2, false
			b.WriteString(gap)
		case c == '\'' || c == '"' || c == '`':
			end := min(skipQuoted(s, i, escapes(lex, c, c != '`')), len(s))
			b.WriteString(s[i:end])
			i = end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), true
}

// commentEnd is the index after the comment whose text starts at i, -1 when it does not end. nests: it may hold plain
// comments, one level deep.
func commentEnd(s string, i int, nests bool) int {
	for i < len(s) {
		switch {
		case strings.HasPrefix(s[i:], "*/"):
			return i + 2
		case nests && strings.HasPrefix(s[i:], "/*"):
			if i = commentEnd(s, i+2, false); i < 0 {
				return -1
			}
		default:
			i++
		}
	}
	return -1
}

// oddDashRe is a -- before a control character that is no blank. MySQL starts a comment there, which no one writes: what
// follows is not trusted to be one.
var oddDashRe = regexp.MustCompile(`--[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)
