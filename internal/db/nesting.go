// nesting.go: What keeps a statement from ending the program. A Go stack that is full cannot be recovered from, so
// how deep a statement goes is measured before anything calls itself for its parts.

package db

import (
	"errors"
	"runtime/debug"
	"strings"

	"manydb/internal/crashlog"
)

const (
	maxNesting = 1000    // parentheses in parentheses of a SQL statement whose columns are followed
	maxChain   = 100_000 // links of a.b().c[0] or a + b + c in the MongoDB shell: the parser itself limits the brackets
)

var errTooDeep = errors.New("the statement is nested too deep for manydb to read")

// TooDeep is the error for a statement that is not run because it goes deeper than manydb can follow. masked: the
// connection hides columns, so the ones of the result have to be followed through the statement.
func TooDeep(lexer, stmt string, masked bool) error {
	switch dialect, _ := cutLexer(lexer); {
	case dialect == "redis":
	case dialect == "mongo":
		if longChain(stmt) {
			return errTooDeep
		}
	case masked && len(stmt) > maxNesting:
		if toks, _ := lexStatements(stmt, lexer, dialect == "mssql", true); nesting(toks) > maxNesting {
			return errTooDeep
		}
	}
	return nil
}

func nesting(toks []sqlTok) int {
	depth, most := 0, 0
	for _, t := range toks {
		if t.is("(") {
			depth++
			most = max(most, depth)
		} else if t.is(")") {
			depth = max(depth-1, 0)
		}
	}
	return most
}

// longChain says whether a MongoDB statement has more than maxChain operators and calls that hang on each other. A comma
// or a semicolon starts anew, so a long list of documents is none.
func longChain(s string) bool {
	if len(s) <= maxChain {
		return false
	}
	var outer []int // the links before each open bracket
	links, total := 0, 0
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			i = jsLineEnd(s, i)
			continue
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return false
			}
			i += end + 4
			continue
		case c == '/' && jsRegexEnd(s, i) > 0:
			i = jsRegexEnd(s, i)
			continue
		case c == '\'' || c == '"':
			i = skipQuoted(s, i, true)
			continue
		case c == '(' || c == '[' || c == '{':
			outer = append(outer, links+1)
			links, total = 0, total+1
		case c == ')' || c == ']' || c == '}':
			total -= links
			if n := len(outer); n > 0 {
				links, outer = outer[n-1], outer[:n-1]
			} else {
				links = 0
			}
		case c == ',' || c == ';':
			total -= links
			links = 0
		case !isWord(c) && c > ' ' && c < 0x80: // an operator, a dot or a template
			links++
			total++
		}
		if total > maxChain {
			return true
		}
		i++
	}
	return false
}

// stopPanic is deferred by what reads a statement for a user or an MCP client: a mistake in there costs the answer to
// this one, which unsure sets, and not the program. The stack is in the crash log.
func stopPanic(unsure func()) {
	if r := recover(); r != nil {
		_ = crashlog.Save(r, debug.Stack())
		unsure()
	}
}
