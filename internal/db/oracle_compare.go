package db

import (
	"encoding/json"
	"fmt"
	"regexp"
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
	typ, _, _ := strings.Cut(d.oracle[name], "(")
	switch typ {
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

// fineStamp: more digits of a second than the session's date formats read.
var fineStamp = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{7,9}( [+-]\d\d:\d\d)?$`)

// asStamp makes next write such a time as a literal.
func asStamp(next func(any) string) func(any) string {
	return func(v any) string {
		if s, ok := v.(string); ok && fineStamp.MatchString(s) {
			return "TIMESTAMP '" + s + "'"
		}
		return next(v)
	}
}
