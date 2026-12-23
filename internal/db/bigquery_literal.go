package db

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// BigQueryLiteral spells v, a cell of a column of type typ, as a literal of that type; ok is false where the plain
// literal (Dialect.Literal) does. BigQuery turns no text into a number or JSON, and an ARRAY or a STRUCT, which a cell
// holds as JSON text, needs its type at every level: a NULL or an empty list has none by itself.
func BigQueryLiteral(typ string, v any) (lit string, ok bool, err error) {
	s, text := v.(string)
	if f, isFloat := v.(float64); isFloat && (f != f || f-f != 0) { // NaN and the infinities
		s, text = strconv.FormatFloat(f, 'g', -1, 64), true
	}
	if !text {
		return "", false, nil
	}
	t := bqType(typ)
	switch t.name {
	case "ARRAY", "STRUCT":
		raw := json.RawMessage(s)
		if !json.Valid(raw) {
			return "", false, fmt.Errorf("%s takes JSON text, and this is none: %.60q", typ, s)
		}
		lit, err = t.literal(raw)
	case "JSON":
		lit = "JSON " + bigQueryText(s)
	case "FLOAT64", "NUMERIC", "BIGNUMERIC", "GEOGRAPHY", "INTERVAL":
		lit, err = t.scalar(s)
	default:
		return "", false, nil
	}
	return lit, err == nil, err
}

// bqColType is a column type as the driver spells it: "STRUCT<x INT64, y ARRAY<STRING>>".
type bqColType struct {
	name   string // upper case, without parameters
	fields []bqField
	elem   *bqColType
}

type bqField struct {
	name string
	typ  bqColType
}

func bqType(s string) bqColType {
	s = strings.TrimSpace(s)
	up := strings.ToUpper(s)
	inner := func(kind string) (string, bool) {
		if !strings.HasPrefix(up, kind+"<") || !strings.HasSuffix(s, ">") {
			return "", false
		}
		return s[len(kind)+1 : len(s)-1], true
	}
	if in, ok := inner("ARRAY"); ok {
		e := bqType(in)
		return bqColType{name: "ARRAY", elem: &e}
	}
	if in, ok := inner("STRUCT"); ok {
		t := bqColType{name: "STRUCT"}
		depth, from := 0, 0
		for i := 0; i <= len(in); i++ {
			switch {
			case i == len(in) || in[i] == ',' && depth == 0:
				part := strings.TrimSpace(in[from:i])
				from = i + 1
				at, low := strings.LastIndexByte(part, ' '), strings.ToUpper(part)
				for _, nested := range []string{" ARRAY<", " STRUCT<"} { // the type itself has blanks
					if j := strings.Index(low, nested); j >= 0 && j < at {
						at = j
					}
				}
				if at > 0 {
					t.fields = append(t.fields, bqField{part[:at], bqType(part[at+1:])})
				}
			case in[i] == '<':
				depth++
			case in[i] == '>':
				depth--
			}
		}
		return t
	}
	up, _, _ = strings.Cut(up, "(")
	return bqColType{name: strings.TrimSpace(up)}
}

func (t bqColType) String() string {
	switch t.name {
	case "ARRAY":
		return "ARRAY<" + t.elem.String() + ">"
	case "STRUCT":
		d, _ := DialectFor("bigquery")
		parts := make([]string, len(t.fields))
		for i, f := range t.fields {
			parts[i] = d.Quote(f.name) + " " + f.typ.String()
		}
		return "STRUCT<" + strings.Join(parts, ", ") + ">"
	}
	return t.name
}

// literal writes a JSON value as one of type t.
func (t bqColType) literal(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" && t.name != "JSON" {
		return "CAST(NULL AS " + t.String() + ")", nil
	}
	switch t.name {
	case "ARRAY":
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return "", t.not(raw)
		}
		parts := make([]string, len(items))
		for i, it := range items {
			var err error
			if parts[i], err = t.elem.literal(it); err != nil {
				return "", err
			}
		}
		return t.String() + "[" + strings.Join(parts, ", ") + "]", nil
	case "STRUCT":
		var in map[string]json.RawMessage
		if json.Unmarshal(raw, &in) != nil {
			return "", t.not(raw)
		}
		parts := make([]string, len(t.fields))
		for i, f := range t.fields {
			val, has := in[f.name]
			key := f.name
			for k, v := range in {
				if !has && strings.EqualFold(k, f.name) { // field names have no case
					key, val, has = k, v, true
				}
			}
			delete(in, key)
			if !has {
				val = json.RawMessage("null")
				if f.typ.name == "JSON" { // left out, which is not JSON's own null
					parts[i] = "CAST(NULL AS JSON)"
					continue
				}
			}
			var err error
			if parts[i], err = f.typ.literal(val); err != nil {
				return "", fmt.Errorf("%s: %w", f.name, err)
			}
		}
		for k := range in {
			return "", fmt.Errorf("%s has no field %q", t, k)
		}
		return t.String() + "(" + strings.Join(parts, ", ") + ")", nil
	case "JSON":
		return "JSON " + bigQueryText(string(raw)), nil
	case "BOOL":
		if s := string(raw); s == "true" || s == "false" {
			return strings.ToUpper(s), nil
		}
		return "", t.not(raw)
	}
	var s string
	switch {
	case raw[0] == '"':
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", err
		}
	case raw[0] == '{' || raw[0] == '[' || raw[0] == 't' || raw[0] == 'f':
		return "", t.not(raw)
	default: // a number, with every digit
		if t.name == "STRING" {
			return "", t.not(raw)
		}
		s = string(raw)
	}
	return t.scalar(s)
}

func (t bqColType) not(raw json.RawMessage) error {
	return fmt.Errorf("%.60s is not %s", raw, t)
}

func (t bqColType) scalar(s string) (string, error) {
	switch t.name {
	case "STRING":
		return bigQueryText(s), nil
	case "INT64":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return "", fmt.Errorf("%.60q is not INT64", s)
		}
		return strconv.FormatInt(n, 10), nil
	case "FLOAT64":
		f, err := strconv.ParseFloat(s, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return "", fmt.Errorf("%.60q is not FLOAT64", s)
		}
		text := strconv.FormatFloat(f, 'g', -1, 64)
		if f != f || f-f != 0 {
			return "CAST('" + strings.TrimPrefix(text, "+") + "' AS FLOAT64)", nil
		}
		return text, nil
	case "BYTES":
		return "FROM_BASE64(" + bigQueryText(s) + ")", nil
	case "GEOGRAPHY":
		return "ST_GEOGFROMTEXT(" + bigQueryText(s) + ")", nil
	case "NUMERIC", "BIGNUMERIC", "DATE", "DATETIME", "TIME", "TIMESTAMP":
		return t.name + " " + bigQueryText(s), nil
	case "INTERVAL":
		return "CAST(" + bigQueryText(s) + " AS INTERVAL)", nil
	}
	return "", fmt.Errorf("a value of type %s cannot be written here", t.name)
}
