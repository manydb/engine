package db

import (
	"strconv"
	"strings"
)

// Parameters of statements that run together. A name is one parameter wherever it stands, also in several statements. The
// positional ones belong to their statement and are counted through the run: with one ? in each of two statements the
// first has 1 and the second 2.

// ParamsOf is the parameters of one statement of a run.
type ParamsOf struct {
	Statement string // on one line, without the comments in front, cut when it is long; "" when the names are shared by all statements of the run
	Names     []string
}

// RunParams lists the parameters of stmts in order of appearance: in one group, or by statement when they are positional
// and there are several statements.
func RunParams(stmts []Stmt, f ParamFormat, dialect string) []ParamsOf {
	var out []ParamsOf
	first := 0
	seen := map[string]bool{}
	for _, s := range stmts {
		names := paramsFrom(s.Text, f, dialect, first)
		if f == "question" {
			first += len(names)
			if len(names) > 0 {
				g := ParamsOf{Names: names}
				if len(stmts) > 1 {
					base, _ := cutLexer(dialect)
					line := []rune(strings.Join(strings.Fields(s.Text[leadingComments(base, s.Text):]), " "))
					if len(line) > 200 {
						line = append(line[:199], '…')
					}
					g.Statement = string(line)
				}
				out = append(out, g)
			}
			continue
		}
		for _, n := range names {
			if seen[n] {
				continue
			}
			seen[n] = true
			if out == nil {
				out = []ParamsOf{{}}
			}
			out[0].Names = append(out[0].Names, n)
		}
	}
	return out
}

// StmtParams lists every statement of a run, trimmed, with the names its own parameters have in the run. Alone its
// positional ones are counted from 1 (OwnName).
func StmtParams(stmts []Stmt, f ParamFormat, dialect string) []ParamsOf {
	out, first := make([]ParamsOf, len(stmts)), 0
	for i, s := range stmts {
		out[i] = ParamsOf{Statement: StmtKey(s.Text), Names: paramsFrom(s.Text, f, dialect, first)}
		if f == "question" {
			first += len(out[i].Names)
		}
	}
	return out
}

// OwnName is the name the i-th parameter of a statement has when it runs alone; name is the one in the run.
func OwnName(f ParamFormat, i int, name string) string {
	if f == "question" {
		return strconv.Itoa(i + 1)
	}
	return name
}

// StmtKey is the text a statement is remembered by: how it ended does not matter.
func StmtKey(text string) string { return strings.TrimRight(strings.TrimSpace(text), "; \n") }

// ParamNames is the names of all groups.
func ParamNames(groups []ParamsOf) []string {
	names := []string{}
	for _, g := range groups {
		names = append(names, g.Names...)
	}
	return names
}

// BindRun is Bind for statements that run together, with the names of RunParams and the types of ParamTypesFor. When a value has no place none is bound.
func BindRun(stmts []Stmt, f ParamFormat, vals map[string]string, dialect string, types ParamTypes) ([]Stmt, error) {
	out, first := make([]Stmt, len(stmts)), 0
	for i, s := range stmts {
		text, err := bindFrom(s.Text, f, vals, dialect, first, types)
		if err != nil {
			return nil, err
		}
		if f == "question" {
			first += len(Params(s.Text, f, dialect))
		}
		s.Text = text
		out[i] = s
	}
	return out, nil
}
