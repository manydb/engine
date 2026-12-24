package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
)

// readable says whether the client can decode a column of type typ. It takes a type apart in a goroutine of its own
// while it reads the answer, where nobody can catch it when it panics (an Enum with a quote in one of its names does
// that) and the program ends. So the type is tried here first.
func readable(typ string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the client fails on its type")
		}
	}()
	for _, e := range enumRe.FindAllString(typ, -1) { // it reads some names as others without a word
		odd := `\()`
		if baseType(typ) != e {
			odd = `\(),=`
		}
		for _, name := range enumNameRe.FindAllString(e, -1) {
			if strings.ContainsAny(name, odd) {
				return errors.New("the client mixes up the names of its Enum")
			}
		}
	}
	if _, err = column.Type(typ).Column("c", &column.ServerContext{VersionMajor: 25, Timezone: time.UTC}); err == nil && misread(typ, inNothing) {
		err = errors.New("the client mixes up the values inside it")
	}
	return err
}

// place is what a type stands in.
type place int

const (
	inNothing place = iota
	inMap           // as its value
	inTuple         // one whose fields have no names
	inNamed
	inList // an array in a tuple
)

// misread says whether the client, which knows the type typ, fails on its values or gives others. What stands in a tuple
// it reads without a word on the type: there a tuple without names is an error, NULL, or its last field alone, and arrays
// of arrays of tuples lose elements. The values of a map have their type again.
func misread(typ string, in place) bool {
	args := func(word string) []string {
		if !strings.HasPrefix(typ, word+"(") || !strings.HasSuffix(typ, ")") {
			return nil
		}
		return splitKey(typ[len(word)+1 : len(typ)-1])
	}
	fields := func(list []string, in place) bool {
		return slices.ContainsFunc(list, func(f string) bool { _, t := field(f); return misread(t, in) })
	}
	word, _, _ := strings.Cut(typ, "(")
	switch a := args(word); word {
	case "Tuple":
		if name, _ := field(a[0]); name != "" {
			return fields(a, inNamed)
		}
		return in >= inTuple || fields(a, inTuple)
	case "Nested":
		return fields(a, inNamed)
	case "Array":
		if in < inTuple {
			return misread(a[0], inNothing)
		}
		return arraysOfTuples.MatchString(a[0]) || misread(a[0], inList)
	case "Map": // the client panics at a map of these
		return strings.HasPrefix(a[1], "JSON") || misread(a[1], inMap)
	case "LowCardinality": // the NULL of a field is its zero value
		return in == inNamed && strings.HasPrefix(a[0], "Nullable(")
	case "Nullable":
		return misread(a[0], inNothing)
	case "Variant":
		return slices.ContainsFunc(a, func(t string) bool { return misread(t, inNothing) })
	case "JSON": // its paths with a type; what the others hold only the values tell (see unread)
		return slices.ContainsFunc(a, func(f string) bool { _, t, _ := strings.Cut(f, " "); return misread(t, inNothing) })
	case "SimpleAggregateFunction":
		return misread(a[1], in)
	case "Int128", "Int256", "UInt128", "UInt256":
		return in == inTuple || in == inMap
	}
	return false
}

var arraysOfTuples = regexp.MustCompile(`^(?:Array\()+Tuple\(`)

var enumRe = regexp.MustCompile(`Enum(?:8|16)?\((?:[^'()]|'(?:[^'\\]|\\.)*')*\)`)

var enumNameRe = regexp.MustCompile(`'(?:[^'\\]|\\.)*'`)

// readAs is the expression a table browse reads a column with, "" for the column as it is: what the client cannot decode
// arrives as the value of its aggregate state, with its Enums as text, or as text altogether.
func readAs(name, typ string) string {
	q := dialect.Quote(name)
	switch {
	case strings.HasPrefix(typ, "AggregateFunction("):
		q = "finalizeAggregation(" + q + ")"
		if slices.ContainsFunc(splitKey(typ[len("AggregateFunction(") : len(typ)-1])[1:], func(t string) bool { return misread(t, inNothing) }) {
			return "toString(" + q + ")"
		}
		return q
	case strings.HasPrefix(typ, "Variant("), strings.HasPrefix(typ, "Dynamic"): // as text it finds its row again, and nothing in it is unread
		return "if(isNull(" + q + "), NULL, toString(" + q + "))"
	case readable(typ) == nil:
		return ""
	}
	if t := enumRe.ReplaceAllString(typ, "String"); t != typ && readable(t) == nil {
		return "CAST(" + q + ", " + dialect.Literal(t) + ")"
	}
	return "toString(" + q + ")"
}

var queryRe = regexp.MustCompile(`(?i)^` + chWS + `\(*` + chWS + `(select|with|from)\b`)

// checkReadable asks for the types of a query's columns before it runs, and refuses one the client cannot decode.
func (s *session) checkReadable(ctx context.Context, stmt string) error {
	if !queryRe.MatchString(stmt) {
		return nil // SHOW, EXPLAIN and their kin answer plain types
	}
	res, err := s.query(ctx, "DESCRIBE TABLE ("+strings.TrimRight(stmt, "; \t\r\n")+"\n)", 0)
	if err != nil { // the statement itself is wrong, or has a clause that only stands outermost (FORMAT)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		odd, cerr := s.rows(ctx, "SELECT count() FROM system.columns WHERE position(type, 'Enum') > 0 AND position(type, '\\\\') > 0")
		if cerr == nil && odd[0][0] == uint64(0) && !strings.Contains(stmt, "Enum") {
			return nil
		}
		return err
	}
	for _, r := range res.Rows {
		if name, typ := str(r[0]), str(r[1]); readable(typ) != nil {
			how := "toString(" + dialect.Quote(name) + ")"
			if as := readAs(name, typ); as != "" {
				how = as
			}
			return errors.New("the client cannot read column " + name + " (" + typ + "): select it as " + how)
		}
	}
	return nil
}
