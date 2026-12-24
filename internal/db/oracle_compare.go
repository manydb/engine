package db

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var oracleCompared = map[string]bool{"CLOB": true, "NCLOB": true, "BLOB": true, "XMLTYPE": true, "JSON": true, "VECTOR": true}

// oracleWhole are those that an Any-column filter compares by their whole value too: TO_CHAR fails on more than 4,000 bytes.
var oracleWhole = map[string]bool{"CLOB": true, "NCLOB": true, "JSON": true}

// textOf is a column as text, for LIKE. Oracle's TO_CHAR holds 4,000 bytes and fails on a longer value, and it takes no ROWID.
func (d Dialect) textOf(name string) string {
	if e := d.shown[name]; e != "" {
		return e
	}
	col := d.Quote(name)
	typ := d.oracle[name]
	if i := strings.IndexAny(typ, "( "); i > 0 {
		typ = typ[:i]
	}
	switch typ {
	case "DATE":
		return "TO_CHAR(" + col + ", " + oraDay + ")"
	case "TIMESTAMP": // as the session is told to write them, whatever it was told since
		if strings.HasSuffix(d.oracle[name], "WITH TIME ZONE") {
			return "TO_CHAR(" + col + ", 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM')"
		}
		return "TO_CHAR(" + col + ", 'YYYY-MM-DD HH24:MI:SS.FF6')"
	case "NUMBER", "FLOAT", "BINARY_FLOAT", "BINARY_DOUBLE":
		return "TO_CHAR(" + col + ", 'TM9'" + oraDigits
	case "CLOB", "NCLOB": // LIKE takes them as they are
		return col
	case "BLOB":
		return "TO_CLOB(" + col + ")"
	case "JSON":
		return "JSON_SERIALIZE(" + col + " RETURNING CLOB)"
	case "XMLTYPE":
		return "XMLSERIALIZE(CONTENT " + col + " AS CLOB)"
	case "VECTOR":
		return "FROM_VECTOR(" + col + " RETURNING CLOB)"
	case "ROWID", "UROWID":
		return "CAST(" + col + " AS VARCHAR2(4000))"
	}
	return d.CastText(col)
}

// OracleCompare writes col op param for a column of a type that Oracle does not compare with an operator. ok is false for
// every other type.
func OracleCompare(typ, col, op, param string) (cond string, ok bool) {
	switch typ {
	case "CLOB", "NCLOB", "BLOB":
		return "DBMS_LOB.COMPARE(" + col + ", TO_" + typ + "(" + param + ")) " + op + " 0", true
	case "XMLTYPE": // as its text, the way a cell is read
		return "DBMS_LOB.COMPARE(XMLSERIALIZE(CONTENT " + col + " AS CLOB), TO_CLOB(" + param + ")) " + op + " 0", true
	case "VECTOR": // as its text too
		return "DBMS_LOB.COMPARE(FROM_VECTOR(" + col + " RETURNING CLOB), TO_CLOB(" + param + ")) " + op + " 0", true
	case "JSON":
		switch op {
		case "=":
			return "JSON_EQUAL(" + col + ", " + param + ")", true
		case "<>":
			return "(" + col + " IS NOT NULL AND NOT JSON_EQUAL(" + col + ", " + param + "))", true
		}
	}
	return "", false
}

// oracleCondition is oneCondition for a column of such a type.
func oracleCondition(d Dialect, col, typ string, f Filter, next func(any) string) (string, error) {
	switch typ {
	case "BLOB":
		next = asBytes(next)
	case "JSON": // text that is no JSON stands for the JSON string of it, as in jsonCondition
		bind := next
		next = func(v any) string {
			s := fmt.Sprint(v)
			if !json.Valid([]byte(s)) {
				b, _ := json.Marshal(s)
				s = string(b)
			}
			return bind(s)
		}
	}
	each := func(op, join string, vals ...string) string {
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i], _ = OracleCompare(typ, col, op, next(v))
		}
		if len(parts) == 1 {
			return parts[0]
		}
		return "(" + strings.Join(parts, join) + ")"
	}
	switch f.Op {
	case "IN":
		return each("=", " OR ", SplitList(f.Value)...), nil
	case "NOT IN":
		return each("<>", " AND ", SplitList(f.Value)...), nil
	case "BETWEEN", "NOT BETWEEN":
		lo, hi, err := SplitBetween(f.Value)
		if err != nil {
			return "", err
		}
		ops, join := [2]string{">=", "<="}, " AND "
		if f.Op != "BETWEEN" {
			ops, join = [2]string{"<", ">"}, " OR "
		}
		a := each(ops[0], "", lo)
		return "(" + a + join + each(ops[1], "", hi) + ")", nil
	}
	return each(f.Op, "", f.Value), nil
}

const (
	oraDay    = "'YYYY-MM-DD HH24:MI:SS'"
	oraDigits = ", 'NLS_NUMERIC_CHARACTERS=''.,''')"
)

var (
	// oraNegZone: without a fraction Oracle takes the minus of the offset for a separator and reads 01:02:03 -03:00 as +03:00.
	oraNegZone = regexp.MustCompile(`^(.*\d:\d\d:\d\d)( -\d.*)$`)
	oraNumber  = regexp.MustCompile(`^(NUMBER|FLOAT|BINARY_FLOAT|BINARY_DOUBLE)\b`)
)

// oracleTime is the function that reads the text of a time for a column of type typ. Without one the server reads it by
// the session's NLS settings, which an ALTER SESSION of the user's changes: a day became a month, or nothing fitted.
func oracleTime(typ string) (pre, post string, ok bool) {
	switch {
	case typ == "DATE":
		return "TO_DATE(", ", " + oraDay + ")", true
	case strings.HasPrefix(typ, "TIMESTAMP") && strings.HasSuffix(typ, "WITH TIME ZONE"):
		return "TO_TIMESTAMP_TZ(", ", 'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM')", true
	case strings.HasPrefix(typ, "TIMESTAMP"):
		return "TO_TIMESTAMP(", ", 'YYYY-MM-DD HH24:MI:SS.FF9')", true
	}
	return "", "", false
}

// OracleDecimal is text with a fraction or an exponent as a literal of a number column of type typ: the server would read
// the text with the session's decimal character.
func OracleDecimal(typ, text string) (string, bool) {
	kind := oraNumber.FindString(typ)
	if kind == "" || !numberText.MatchString(text) || !strings.ContainsAny(text, ".eE") {
		return "", false
	}
	return strings.TrimSpace(text) + map[string]string{"BINARY_FLOAT": "f", "BINARY_DOUBLE": "d"}[kind], true
}

// oracleNLS: the server reads text for such a column by the session's settings.
func oracleNLS(typ string) bool {
	_, _, ok := oracleTime(typ)
	return ok || oraNumber.MatchString(typ)
}

// OracleValue is a new value for a column of type typ in a form that does not depend on the session's NLS settings.
func OracleValue(typ string, v any) any {
	s, ok := v.(string)
	if !ok || s == "" {
		return v
	}
	if n, ok := OracleDecimal(typ, s); ok {
		// a float64 is sent digit by digit, exact up to 15 of them, and all rows of an import then share one statement
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && digits(s) <= 15 && (f == 0 || math.Abs(f) > 1e-90 && math.Abs(f) < 1e90) {
			return BoundAs{Val: Expr(n), Arg: f}
		}
		return Expr(n)
	}
	if pre, post, ok := oracleTime(typ); ok {
		return Match{Pre: pre, Val: oraNegZone.ReplaceAllString(s, "$1.0$2"), Post: post}
	}
	return v
}

// digits counts the digits of a number before its exponent.
func digits(s string) (n int) {
	s, _, _ = strings.Cut(strings.ToLower(s), "e")
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n
}

// OracleKey is OracleValue for a value of the key: the whole condition where the value needs a function.
func OracleKey(typ, col string, v any) any {
	v = OracleValue(typ, v)
	if m, ok := v.(Match); ok {
		m.Pre = col + " = " + m.Pre
		return m
	}
	return v
}

// oracleNext makes next write the values of a filter that way.
func oracleNext(typ string, next func(any) string) func(any) string {
	return func(v any) string {
		if s, ok := v.(string); ok {
			if n, ok := OracleDecimal(typ, s); ok {
				return n
			}
		}
		if m, ok := OracleValue(typ, v).(Match); ok {
			return m.Pre + next(m.Val) + m.Post
		}
		return next(v)
	}
}
