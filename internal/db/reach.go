package db

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// A read can run a refused function one step away: inside a view it reads or a function it calls. This file follows
// the names in a statement through the definitions in the catalog and applies the checks of sideeffect.go to each.

// DefinitionReader is implemented by sessions whose catalog can be asked for the text of views and functions.
type DefinitionReader interface {
	// Definitions returns what the user's own views, functions and operators of these names run, in any schema: a name
	// alone does not say which schema it is found in. A name that is none of them is left out. ok is false when the
	// engine is not covered. An object whose text cannot be read is returned with Unreadable set; err means that not
	// even the names could be looked up.
	Definitions(ctx context.Context, names Names) (defs []*Definition, ok bool, err error)
}

// Names are what a text may refer to.
type Names struct{ Relations, Functions, Operators []string }

func (n Names) empty() bool { return len(n.Relations)+len(n.Functions)+len(n.Operators) == 0 }

// Definition is one view, function or operator and what its text says.
type Definition struct {
	ID         string // unique in the database
	Object     string // "view public.v", for messages
	Unreadable string // why the text could not be read; "" = it was
	sideEffect string
	escapes    string
	names      Names
}

// Language says how a definition's text is read.
type Language int

const (
	LangQuery Language = iota // a query: its literals are data
	LangSQL                   // SQL or PL/pgSQL: a literal may be SQL that it runs
	LangOther                 // another language, whose quotes and comments are not known here
)

func NewDefinition(lexer, id, object, text string, lang Language) *Definition {
	c := readCode(lexer, text, lang)
	d := &Definition{ID: id, Object: object, names: c.names}
	d.sideEffect, d.escapes = c.denied(sideEffectIn), c.denied(escapesIn)
	if lang != LangQuery && d.escapes == "" && bodyCopyRe.MatchString(c.text) { // a file or a program: no read-only mode stops it
		d.sideEffect, d.escapes = "copy", "copy"
	}
	return d
}

const (
	reachDepth = 8    // steps from the statement, and so the catalog queries for it
	reachDefs  = 2000 // definitions looked at for one statement
	reachTime  = 5 * time.Second
)

// SideEffectReached is SideEffect for a statement about to run on sess: it also looks inside the views and functions
// the statement uses, where the engine has a DefinitionReader. An error means that what the statement runs is not known; it must not run as a read then.
func SideEffectReached(ctx context.Context, sess Session, stmt string) (string, error) {
	if fn := SideEffect(sess.Caps().Lexer(), stmt); fn != "" {
		return fn, nil
	}
	return reached(ctx, sess, stmt, sideEffectIn, func(d *Definition) string { return d.sideEffect })
}

// EscapesReadOnlyReached is EscapesReadOnly in the same way.
func EscapesReadOnlyReached(ctx context.Context, sess Session, stmt string) (string, error) {
	if fn := EscapesReadOnly(sess.Caps().Lexer(), stmt); fn != "" {
		return fn, nil
	}
	return reached(ctx, sess, stmt, escapesIn, func(d *Definition) string { return d.escapes })
}

func reached(ctx context.Context, sess Session, stmt string, check func(dialect, text string) string, found func(*Definition) string) (string, error) {
	r, ok := sess.(DefinitionReader)
	if !ok || sess.Caps().Dialect != "postgres" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, reachTime)
	defer cancel()
	c := readCode(sess.Caps().Lexer(), stmt, LangQuery)
	names, via := c.names, map[string]string{}
	for depth := 0; !names.empty(); depth++ {
		if depth == reachDepth || len(via) > reachDefs {
			return "", fmt.Errorf("the views and functions it uses go deeper than manydb looks")
		}
		defs, ok, err := r.Definitions(ctx, names)
		if err != nil {
			return "", fmt.Errorf("the views and functions it uses could not be looked up: %w", err)
		}
		if !ok {
			return "", nil
		}
		if depth == 0 { // the text it hands to a function that runs it
			if fn := c.denied(check); fn != "" {
				return fn, nil
			}
		}
		next := Names{}
		for _, d := range defs {
			if _, seen := via[d.ID]; seen {
				continue
			}
			via[d.ID] = d.Object
			if d.Unreadable != "" {
				return "", fmt.Errorf("the definition of %s could not be read: %s", d.Object, d.Unreadable)
			}
			if fn := found(d); fn != "" {
				return fmt.Sprintf("%s (called in %s)", fn, d.Object), nil
			}
			next.Relations = append(next.Relations, d.names.Relations...)
			next.Functions = append(next.Functions, d.names.Functions...)
			next.Operators = append(next.Operators, d.names.Operators...)
		}
		names = next
	}
	return "", nil
}

// runsText are functions that run the SQL, or read the table, that a string names.
var runsText = regexp.MustCompile(`^(?:crosstab\w*|connectby|xpath_table|ts_stat|ts_rewrite|(?:query|cursor|table)_to_xml\w*)$`)

// readsAll read every view of a schema or database without naming one.
var readsAll = regexp.MustCompile(`(?i)\b((?:schema|database)_to_xml\w*)\s*\(`)

// bodyCopyRe is COPY to or from a file or program inside a function: readCode leaves a ";" where the file name was.
var bodyCopyRe = regexp.MustCompile(`(?i)\bcopy\b[^;]*\b(?:to|from)\s+(?:program\b|;)`)

type code struct {
	dialect string
	text    string // without comments, quoted names unquoted; with the literals that may be SQL
	names   Names
	bad     string
}

func (c code) denied(check func(dialect, text string) string) string {
	if c.bad != "" {
		return c.bad
	}
	if m := readsAll.FindStringSubmatch(c.text); m != nil {
		return strings.ToLower(m[1])
	}
	return check(c.dialect, c.text)
}

// uescTextRe is a U&'...' string, whose escapes can spell any name in SQL that is given as text.
var uescTextRe = regexp.MustCompile(`(?i)\bu&'`)

var otherQuotes = strings.NewReplacer("'", " ; ", `"`, " ", "`", " ", `\`, " ", "\x01", " ")

func readCode(lexer, text string, lang Language) code {
	dialect, _ := cutLexer(lexer)
	c := code{dialect: dialect}
	if uescRe.MatchString(text) {
		c.bad = "a unicode-escaped identifier"
	}
	if lang == LangSQL && strings.Contains(strings.ToLower(text), "standard_conforming_strings") {
		lang = LangOther // the function may read its strings by rules of its own
	}
	if lang == LangOther {
		c.text = otherQuotes.Replace(text)
		c.names = scanNames(c.text, nil)
		return c
	}
	c.text = inline(lexer, text, lang == LangSQL, func(ident string) string { return ident })
	c.names = namesIn(lexer, text, lang == LangSQL)
	if lang == LangQuery {
		for _, f := range c.names.Functions {
			if runsText.MatchString(f) {
				lang = LangSQL
				c.text = inline(lexer, text, true, func(ident string) string { return ident })
				c.names = namesIn(lexer, text, true)
				break
			}
		}
	}
	if lang == LangSQL && c.bad == "" && uescTextRe.MatchString(text) {
		c.bad = "a unicode-escaped string"
	}
	return c
}

// inline is strip that, with literals set, puts the contents of strings into the text, each as a statement of its own.
func inline(lexer, text string, literals bool, name func(string) string) string {
	if !literals {
		return strip(lexer, strings.ReplaceAll(text, "\x01", " "), name, nil)
	}
	var level func(text string, depth int) string
	level = func(text string, depth int) string {
		return strip(lexer, strings.ReplaceAll(text, "\x01", " "), name, func(s string) string { // an escape can spell the mark of namesIn
			if depth < 6 { // SQL in a string in a string
				s = level(s, depth+1)
			}
			return " ; " + s + " ; "
		})
	}
	return level(text, 0)
}

func namesIn(lexer, text string, literals bool) Names {
	var quoted []string
	return scanNames(inline(lexer, text, literals, func(ident string) string {
		quoted = append(quoted, ident)
		return "\x01"
	}), &quoted)
}

// scanNames lists the names in a text without comments and quotes; each \x01 stands for the next of quoted. It takes
// too many rather than too few: any name may be a relation, and one after a "." may be a function too, because
// PostgreSQL reads r.f as f(r).
func scanNames(c string, quoted *[]string) Names {
	var n Names
	rel, fn, op := map[string]bool{}, map[string]bool{}, map[string]bool{}
	add := func(to *[]string, seen map[string]bool, name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			*to = append(*to, name)
		}
	}
	space := func(i int) int {
		for i < len(c) && (c[i] <= ' ') {
			i++
		}
		return i
	}
	dotted := false
	for i := 0; i < len(c); {
		var names []string
		switch b := c[i]; {
		case b == '\x01', identByte(b):
		case b <= ' ':
			i++
			continue
		case strings.IndexByte(opChars, b) >= 0:
			j := i
			for j < len(c) && strings.IndexByte(opChars, c[j]) >= 0 {
				j++
			}
			for run := c[i:j]; run != ""; run = run[:len(run)-1] { // a + or - at the end may belong to what follows
				add(&n.Operators, op, run)
				if run == "!=" { // stored and looked up as the other spelling
					add(&n.Operators, op, "<>")
				}
				if last := run[len(run)-1]; last != '+' && last != '-' {
					break
				}
			}
			dotted, i = false, j
			continue
		default:
			dotted = b == '.'
			i++
			continue
		}
		if c[i] == '\x01' {
			i++
			if quoted != nil && len(*quoted) > 0 {
				q := (*quoted)[0]
				*quoted = (*quoted)[1:]
				names = []string{q}
			}
		} else {
			j := i
			for j < len(c) && (identByte(c[j]) || c[j] == '$') {
				j++
			}
			word := strings.TrimLeft(c[i:j], "0123456789") // 1FROM is two words
			i = j
			if !dotted {
				for _, o := range impliedOps[asciiLower(word)] {
					add(&n.Operators, op, o)
				}
			}
			if word == "" || !dotted && reserved[asciiLower(word)] {
				dotted = false
				continue
			}
			// PostgreSQL folds A-Z always and other letters only with a single-byte encoding
			names = []string{asciiLower(word), strings.ToLower(word)}
		}
		next := space(i)
		called := next < len(c) && c[next] == '('
		for _, name := range names {
			add(&n.Relations, rel, name)
			if called || dotted {
				add(&n.Functions, fn, name)
			}
		}
		dotted = false
	}
	return n
}

// reserved are words that PostgreSQL takes for a name only in quotes or after a "."
var reserved = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`all analyse analyze and any array as asc asymmetric both case cast check collate column constraint create
		current_date current_role current_time current_timestamp current_user default deferrable desc distinct do else end except false fetch for foreign
		from grant group having in initially intersect into leading limit localtime localtimestamp not null offset on only or order placing primary
		references returning select session_user some symmetric table then to trailing true union unique user using when where window with`) {
		m[w] = true
	}
	return m
}()

// impliedOps are the operators that a word stands for: PostgreSQL looks them up by name like written ones.
var impliedOps = map[string][]string{
	"like": {"~~", "!~~"}, "ilike": {"~~*", "!~~*"}, "similar": {"~", "!~"}, "between": {">=", "<=", "<", ">"},
	"in": {"=", "<>"}, "distinct": {"=", "<>"}, "nullif": {"="}, "case": {"="}, "using": {"="}, "natural": {"="},
}

const opChars = "+-*/<>=~!@#%^&|`?"

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
