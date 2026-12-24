package sqlfmt

import (
	"strings"

	"manydb/internal/db"
)

// Whether two texts say the same to the server. The formatter knows tokens, not grammar, so its result is compared with
// what was typed, token by token as the engine reads them, and is dropped when they differ.

const (
	opSet = "<>=!|+-*/%&^~"
	marks = ":@#?$"
)

type piece struct {
	s     string
	kind  byte
	glued bool // no blank and no comment in front of it
}

func pieces(lexer, text string) []piece {
	var out []piece
	end := -1
	for _, t := range db.TextTokens(lexer, text) {
		s := text[t.Start:t.End]
		if t.Kind == 'c' && !strings.HasPrefix(s, "/*!") && !strings.HasPrefix(s, "/*M!") && !strings.HasPrefix(s, "/*+") {
			continue
		}
		if s == ";" && (len(out) == 0 || out[len(out)-1].s == ";") { // an empty statement
			continue
		}
		out = append(out, piece{s, t.Kind, t.Start == end})
		end = t.End
	}
	for len(out) > 0 && out[len(out)-1].s == ";" {
		out = out[:len(out)-1]
	}
	return out
}

// joined reports whether a blank between a and b, or none, makes a difference.
func joined(dialect string, a, b piece) bool {
	x, y := a.s[len(a.s)-1], b.s[0]
	word := func(p piece) bool { return p.kind == 'w' || p.kind == 'q' }
	switch pair := string([]byte{x, y}); {
	case a.kind == 'q' && b.kind == 'q':
		return true
	case a.kind == 'w' && b.kind == 'q': // r'..', N'..', _utf8'..'
		return (len(a.s) <= 3 || x == '_' || a.s[0] == '_') && keyword(a.s) == ""
	case a.kind == 'p' && b.kind == 'p':
		switch {
		case pair == "--" && (dialect == "mysql" || dialect == "mariadb"): // 5--3 is 5 - -3
			return false
		case strings.IndexByte(opSet, x) >= 0 && strings.IndexByte(opSet, y) >= 0:
			return true
		}
		return pair == "::" || pair == ":=" || pair == "@@" || (dialect == "postgres" || dialect == "duckdb") && strings.IndexByte(pgOpChars, x) >= 0 && strings.IndexByte(pgOpChars, y) >= 0 &&
			!(y == '?' && strings.IndexByte(beforeMark, x) >= 0) // a=?, a placeholder
	case a.kind == 'p' && word(b):
		return strings.IndexByte(marks, x) >= 0 || x == '.' && y >= '0' && y <= '9'
	case word(a) && b.kind == 'p':
		return y == '@' || y == ':' || y == '#' || y == '.' && x >= '0' && x <= '9'
	}
	return false
}

// inPhrase are the words that are keywords only in a phrase: FOR NO KEY UPDATE.
var inPhrase = map[string]bool{"NO": true, "KEY": true, "SHARE": true}

// sameMeaning reports whether out holds the statements of in: the same tokens in the same order, with nothing but the
// case of keywords changed, cut into the same statements, which are reads and writes as before.
func sameMeaning(lexer, in, out string) bool {
	dialect, _, _ := strings.Cut(lexer, "+")
	a, b := pieces(lexer, in), pieces(lexer, out)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].kind != b[i].kind || a[i].s != b[i].s && !(a[i].kind == 'w' && strings.EqualFold(a[i].s, b[i].s) && (keyword(a[i].s) != "" || inPhrase[strings.ToUpper(a[i].s)])) {
			return false
		}
		if i > 0 && a[i].glued != b[i].glued && joined(dialect, a[i-1], a[i]) {
			return false
		}
	}
	x, y := db.Split(lexer, in), db.Split(lexer, out)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if db.IsReadOnly(lexer, x[i].Text) != db.IsReadOnly(lexer, y[i].Text) {
			return false
		}
	}
	return true
}
