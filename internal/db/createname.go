package db

import (
	"slices"
	"strings"
)

// QualifyCreate puts schema in front of the names that a server's CREATE text leaves without one: the object that is made,
// the table an index is on, and the tables of foreign keys, which are in the schema of their own table when none is named.
func QualifyCreate(dialect, text, schema string) string {
	d, ok := DialectFor(dialect)
	if !ok || schema == "" {
		return text
	}
	toks := TextTokens(dialect, text)
	toks = slices.DeleteFunc(toks, func(t TextToken) bool { return t.Kind == 'c' })
	word := func(i int) string {
		if i < 0 || i >= len(toks) || toks[i].Kind == 'q' {
			return ""
		}
		return strings.ToUpper(text[toks[i].Start:toks[i].End])
	}
	var at []int // where the names start
	name := func(i int) {
		for slices.Contains([]string{"IF", "NOT", "EXISTS"}, word(i)) {
			i++
		}
		if i < len(toks) && word(i+1) != "." {
			at = append(at, toks[i].Start)
		}
	}
	create, index, named := false, false, false // in a CREATE statement; of an index; its object was seen
	for i := range toks {
		switch w := word(i); {
		case word(i-1) == ".":
		case w == ";":
			create, index, named = false, false, false
		case w == "CREATE" && (i == 0 || word(i-1) == ";"):
			create = true
		case create && !named && (w == "TABLE" || w == "VIEW" || w == "SEQUENCE"):
			name(i + 1)
			named = true
		case create && !named && w == "INDEX":
			index, named = true, true
		case index && w == "ON":
			name(i + 1)
			index = false
		case create && w == "REFERENCES":
			name(i + 1)
		}
	}
	for _, i := range slices.Backward(at) {
		text = text[:i] + d.Quote(schema) + "." + text[i:]
	}
	return text
}
