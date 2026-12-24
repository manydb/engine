package db

import (
	"strings"
	"unicode"
)

// blank reports a character that stands for nothing on its own: every space of Unicode, and those without a width that
// come along when text is pasted from a page or a document. To a server most of them are characters of a name.
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= '\u200b' && r <= '\u200d' || r == '\u2060' || r == '\ufeff'
}

// blanked is text with a space for each such character, so that the scanner passes it. Line ends stay (JavaScript has two
// more), and so does what follows a --, which is a comment in MySQL only with an ordinary space.
func blanked(dialect, text string) string {
	var one, two rune // the two characters before
	return strings.Map(func(r rune) rune {
		dashes := one == '-' && two == '-'
		two, one = one, r
		switch {
		case r > ' ' && r < 0x80 || !blank(r) || r == '\n' || r == '\r' || dashes:
			return r
		case dialect == "mongo" && (r == '\u2028' || r == '\u2029'):
			return '\n'
		}
		return ' '
	}, text)
}

// onlyBlank reports a piece of a text that holds blanks and comments and nothing else.
func onlyBlank(dialect, seg string) bool {
	t := strings.TrimLeftFunc(seg, blank)
	return t == "" || !hasCode(dialect, seg) || strings.IndexByte("-/#", t[0]) >= 0 && !hasCode(dialect, blanked(dialect, seg))
}

// NothingToRun is the answer to a statement that holds none: blanks, comments, a lone semicolon. nil = there is something
// to send. Split leaves such pieces out; servers and drivers answer them with errors, or with an empty result.
func NothingToRun(lexer, stmt string) *Result {
	t := strings.TrimLeftFunc(stmt, blank)
	if t != "" && strings.IndexByte(";-/#", t[0]) < 0 || len(Split(lexer, stmt)) > 0 {
		return nil
	}
	return &Result{Message: "Nothing to run"}
}
