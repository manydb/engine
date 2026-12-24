// sources_reads.go: Which masked column a statement reads at all. The text that a server prints or puts into an error can hold
// any value the statement has read, and does not say which.

package db

import (
	"slices"
	"strings"
	"unicode"
)

// ReadsMasked says what a SQL statement reads that is masked or may be, as the end of the sentence "the statement reads ...":
// a masked column by its name, a * that may stand for one, or something that cannot be told. "" is nothing. A procedure or a view is not looked into, like in ResultSources.
func ReadsMasked(lexer, stmt string, masked func(name string) bool) string {
	return readsMasked(lexer, stmt, masked, 0)
}

const (
	readsStar = "all columns (*), and a masked one may be among them"
	readsAny  = "columns that cannot be told, and a masked one may be among them"
)

func readsMasked(lexer, stmt string, masked func(string) bool, depth int) string {
	dialect, _ := cutLexer(lexer)
	toks, ok := lexStatements(stmt, lexer, dialect == "mssql", true)
	if !ok || depth > 3 {
		return readsAny
	}
	star, code := "", holdsCode(toks)
	for i, t := range toks {
		switch {
		case t.ident():
			if masked(t.s) {
				return "masked column " + t.s
			}
		case t.is("*"):
			before := i == 0 || toks[i-1].is("select", "distinct", "all", ",", ".", "(")
			behind := i+1 >= len(toks) || toks[i+1].is(",", ")", ";", "from", "into", "where")
			if (before || behind) && !(i > 1 && toks[i-1].is("(") && toks[i-2].is("count", "count_big")) {
				star = readsStar
			}
		case t.str && code: // EXEC('...'), DO $$ ... $$: a statement, or a part of one
			text := t.s
			if text == "" && t.end > t.at {
				text = stmt[t.at:t.end]
			}
			for _, w := range strings.FieldsFunc(text, func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '$' && r != '#'
			}) {
				if masked(w) {
					return "masked column " + w
				}
			}
			if strings.Contains(text, "*") {
				inner := strings.TrimSpace(strings.Trim(text, "$'\""))
				if got := readsMasked(lexer, inner, masked, depth+1); got != "" {
					star = got
				}
			}
		}
	}
	return star
}

// holdsCode says whether a statement runs a text as code: its strings may be statements.
func holdsCode(toks []sqlTok) bool {
	return slices.ContainsFunc(toks, func(t sqlTok) bool {
		return t.is("exec", "execute", "sp_executesql", "do", "prepare", "immediate", "function", "procedure", "trigger", "query", "query_table")
	})
}

// RunsText is holdsCode for a statement that is not read yet.
func RunsText(lexer, stmt string) bool {
	dialect, _ := cutLexer(lexer)
	toks, ok := lexStatements(stmt, lexer, dialect == "mssql", true)
	return !ok || holdsCode(toks)
}
