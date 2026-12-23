package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	_, err = column.Type(typ).Column("c", &column.ServerContext{VersionMajor: 25, Timezone: time.UTC})
	return err
}

var enumRe = regexp.MustCompile(`Enum(?:8|16)?\((?:[^'()]|'(?:[^'\\]|\\.)*')*\)`)

var enumNameRe = regexp.MustCompile(`'(?:[^'\\]|\\.)*'`)

// readAs is the expression a table browse reads a column with, "" for the column as it is: what the client cannot decode
// arrives as the value of its aggregate state, with its Enums as text, or as text altogether.
func readAs(name, typ string) string {
	q := dialect.Quote(name)
	switch {
	case strings.HasPrefix(typ, "AggregateFunction("):
		return "finalizeAggregation(" + q + ")"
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
