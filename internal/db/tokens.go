package db

import "strings"

// TextToken is a piece of a statement as its engine reads it: Kind is 'c' for a comment, 'q' for a string, a quoted
// name or a regular expression, 'w' for a word or number and 'p' for any other character. Blanks are left out.
type TextToken struct {
	Start, End int
	Kind       byte
}

// TextTokens splits text with the rules that Split and the read-only check use. dialect may name the string rules of
// the session, as Capabilities.Lexer does.
func TextTokens(dialect, text string) []TextToken {
	dialect, lex := cutLexer(dialect)
	r := rulesFor(dialect)
	var out []TextToken
	i, n, prev := 0, len(text), tok{}
	add := func(end int, kind byte) {
		out = append(out, TextToken{i, end, kind})
		i = end
	}
	if dialect == "elasticsearch" {
		if j := esSkip(text, 0); j > 0 && strings.TrimSpace(text[:j]) != "" { // # and // are comments in front of a statement only
			add(j, 'c')
		}
	}
	for i < n {
		c := text[i]
		end, comment := opaqueEnd(dialect, lex, r, text, i, prev)
		switch {
		case end > i && comment:
			add(end, 'c')
		case end > i:
			prev = tok{s: "'"}
			add(end, 'q')
		case strings.IndexByte(" \t\r\n\f\v", c) >= 0:
			i++
		case wordByte(c):
			j := i + 1
			for j < n && (wordByte(text[j]) || r.pg && text[j] == '$') {
				j++
			}
			prev = tok{s: text[i:j], word: true}
			add(j, 'w')
		default:
			prev = tok{s: string(rune(c))}
			add(i+1, 'p')
		}
	}
	return out
}
