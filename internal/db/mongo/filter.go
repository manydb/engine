package mongo

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// colInfo is the sampled structure of a collection, cached for filter and edit coercion.
type colInfo struct {
	names []string
	types map[string]string
	empty bool // there was no document: the type of _id is only what the server gives one that has none
	// the index list, see indexSpecs; guarded by session.mu
	indexes []bson.D
	indexed bool
}

// likeRegex converts an SQL LIKE pattern to an anchored regex.
func likeRegex(p string) string {
	var b strings.Builder
	b.WriteString("^")
	rs := []rune(p)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == '\\' && i+1 < len(rs):
			i++
			b.WriteString(regexp.QuoteMeta(string(rs[i])))
		case r == '%':
			b.WriteString(".*")
		case r == '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return b.String()
}

// loose converts a filter value to the field's type; unconvertible values stay strings.
func loose(s, typ string) any {
	if v, ok, err := coerceTyped(s, typ); ok && err == nil {
		return v
	}
	switch typ {
	case "int32", "int64": // 2.5 or 3000000000 is a number to compare with, though the field cannot hold it
		if n := number(s); n != nil {
			return n
		}
	case "object", "timestamp", "other": // shown as JSON
		if v, ok := parseJSONValue(s); ok {
			return v
		}
	}
	return s
}

// number is s as an int64 or a float64, nil when it is neither.
func number(s string) any {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return nil
}

// candidates lists the values a filter string may mean. The first is the one that < and > compare with. A field of mixed or
// unknown type, and an element of an array, match every value the grid shows as that text.
func candidates(s, typ string) bson.A {
	switch typ {
	case "binData": // of any subtype: the grid does not show it
		if v, ok, err := coerceTyped(s, typ); ok && err == nil {
			return idCandidates(v.(bson.Binary).Data)
		}
	case "mixed", "array", "null", "":
		var out bson.A
		if v, ok := parseJSONValue(s); ok && v != nil && typ == "array" { // an element (5 in [5]) or the whole array as JSON
			if _, isArray := v.(bson.A); isArray || canBeID(v) {
				out = append(out, v)
			}
		} else if n := number(s); n != nil && typ != "array" {
			out = append(out, n)
		}
		for _, t := range []string{"date", "bool", "objectId", "uuid", "decimal"} {
			if v, _, err := coerceTyped(s, t); err == nil && (t != "bool" || len(s) > 3) && (t != "decimal" || len(out) > 0 && strings.Contains(s, ".")) {
				out = append(out, v)
			}
		}
		return append(out, s)
	}
	return bson.A{loose(s, typ)}
}

// bounds are the values that BETWEEN compares with: what >= and <= compare with, or both texts when only one of them reads
// as a number or a date.
func bounds(lo, hi, typ string) (any, any) {
	kind := func(v any) string {
		switch v.(type) {
		case int32, int64, float64, bson.Decimal128:
			return "number"
		}
		return fmt.Sprintf("%T", v)
	}
	a, b := candidates(lo, typ)[0], candidates(hi, typ)[0]
	if kind(a) != kind(b) {
		return lo, hi
	}
	return a, b
}

// oddName: a query reads "a.b" as a path and "$d" as an operator, so a field with such a name needs an expression.
func oddName(col string) bool { return strings.Contains(col, ".") || strings.HasPrefix(col, "$") }

func fieldExpr(col string) any {
	if oddName(col) {
		return bson.D{{Key: "$getField", Value: bson.D{{Key: "$literal", Value: col}}}}
	}
	return "$" + col
}

// oddCondition is condition for such a field (MongoDB 5.0). ok is false for the text operators, which textCond handles.
func oddCondition(col string, f db.Filter, typ string) (_ bson.D, ok bool, _ error) {
	field := fieldExpr(col)
	expr := func(op string, v any) bson.D {
		return bson.D{{Key: "$expr", Value: bson.D{{Key: op, Value: bson.A{field, bson.D{{Key: "$literal", Value: v}}}}}}}
	}
	not := func(d bson.D) bson.D { return bson.D{{Key: "$nor", Value: bson.A{d}}} }
	set := expr("$gt", nil) // an expression sorts a missing field and null before every value
	between := func(lo, hi any) bson.D {
		return bson.D{{Key: "$and", Value: bson.A{expr("$gte", lo), expr("$lte", hi)}}}
	}
	switch f.Op {
	case "=":
		return expr("$in", candidates(f.Value, typ)), true, nil
	case "<>":
		return not(expr("$in", candidates(f.Value, typ))), true, nil
	case "<", "<=":
		return bson.D{{Key: "$and", Value: bson.A{set, expr(map[string]string{"<": "$lt", "<=": "$lte"}[f.Op], candidates(f.Value, typ)[0])}}}, true, nil
	case ">", ">=":
		return expr(map[string]string{">": "$gt", ">=": "$gte"}[f.Op], candidates(f.Value, typ)[0]), true, nil
	case "IS NULL":
		return not(set), true, nil
	case "IS NOT NULL":
		return set, true, nil
	case "IN", "NOT IN":
		var items bson.A
		for _, it := range db.SplitList(f.Value) {
			items = append(items, candidates(it, typ)...)
		}
		if f.Op == "IN" {
			return expr("$in", items), true, nil
		}
		return not(expr("$in", items)), true, nil
	case "BETWEEN", "NOT BETWEEN":
		lo, hi, err := db.SplitBetween(f.Value)
		if err != nil {
			return nil, true, err
		}
		d := between(bounds(lo, hi, typ))
		if f.Op == "BETWEEN" {
			return d, true, nil
		}
		return not(d), true, nil
	}
	return nil, false, nil
}

// maxNested is how many levels of documents and lists a search goes down. Each level makes the query longer.
const maxNested = 12

// within is true when leaf holds for value or, where that is a document or a list, for any value inside it, whatever the
// fields there are called and whether or not the sample has them.
func within(value any, leaf func(v any) bson.D) bson.D {
	var level func(value any, depth int) bson.D
	level = func(value any, depth int) bson.D {
		if depth > maxNested {
			return leaf(value)
		}
		v, f := fmt.Sprintf("v%d", depth), fmt.Sprintf("f%d", depth)
		isDoc, isList := bson.D{{Key: "$eq", Value: bson.A{bson.D{{Key: "$type", Value: value}}, "object"}}}, bson.D{{Key: "$isArray", Value: bson.A{value}}}
		values := bson.D{{Key: "$cond", Value: bson.A{isList, value, bson.D{{Key: "$map", Value: bson.D{{Key: "input", Value: bson.D{{Key: "$objectToArray", Value: value}}}, {Key: "as", Value: f}, {Key: "in", Value: "$$" + f + ".v"}}}}}}}
		return bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$or", Value: bson.A{isDoc, isList}}},
			bson.D{{Key: "$anyElementTrue", Value: bson.A{bson.D{{Key: "$map", Value: bson.D{{Key: "input", Value: values}, {Key: "as", Value: v}, {Key: "in", Value: level("$$"+v, depth+1)}}}}}}}, leaf(value)}}}
	}
	return bson.D{{Key: "$expr", Value: level(value, 1)}}
}

// matches is the leaf of within for a pattern: the text of the value. One without a text form, or an empty one, never matches.
func matches(pattern, options string) func(v any) bson.D {
	empty, err := regexp.MatchString(pattern, "")
	return func(v any) bson.D {
		text := bson.D{{Key: "$convert", Value: bson.D{{Key: "input", Value: v}, {Key: "to", Value: "string"}, {Key: "onError", Value: ""}, {Key: "onNull", Value: ""}}}}
		match := bson.D{{Key: "$regexMatch", Value: bson.D{{Key: "input", Value: text}, {Key: "regex", Value: bson.D{{Key: "$literal", Value: pattern}}}, {Key: "options", Value: options}}}}
		if err != nil || empty { // only then: it makes the search of a big collection much slower
			match = bson.D{{Key: "$and", Value: bson.A{bson.D{{Key: "$ne", Value: bson.A{text, ""}}}, match}}}
		}
		return match
	}
}

// anywhere is what a filter on any column adds to the conditions on the sampled fields: the values inside documents and
// lists, and the fields that the sample does not have. nil for an operator that only compares whole fields.
func anywhere(f db.Filter) bson.D {
	switch f.Op {
	case "=", "<>":
		c := candidates(f.Value, "")
		return within("$$ROOT", func(v any) bson.D { return bson.D{{Key: "$in", Value: bson.A{v, bson.D{{Key: "$literal", Value: c}}}}} })
	}
	if pattern, options, ok := textPattern(f); ok {
		return within("$$ROOT", matches(pattern, options))
	}
	return nil
}

// textPattern is the regular expression of a text operator, Not contains as Contains.
func textPattern(f db.Filter) (pattern, options string, ok bool) {
	switch f.Op {
	case "LIKE":
		return likeRegex(f.Value), "s", true // s: % and _ match a line break too
	case "ILIKE":
		return likeRegex(f.Value), "is", true
	case "Contains", "Not contains":
		return regexp.QuoteMeta(f.Value), "i", true
	case "Has prefix":
		return "^" + regexp.QuoteMeta(f.Value), "i", true
	case "Has suffix":
		return regexp.QuoteMeta(f.Value) + "$", "i", true
	}
	return "", "", false
}

// textCond matches the text of a value against a pattern. A regex alone only ever matches strings, so numbers, dates,
// booleans and ObjectIds, which the grid shows as text too, are converted on the server.
func textCond(col, typ, pattern, options string) bson.D {
	re := bson.D{{Key: col, Value: bson.Regex{Pattern: pattern, Options: options}}}
	field := fieldExpr(col)
	var text bson.D
	switch typ {
	case "object", "array", "mixed", "null", "":
		return within(field, matches(pattern, options))
	case "int32", "int64", "double", "decimal", "bool", "objectId":
		text = bson.D{{Key: "$convert", Value: bson.D{{Key: "input", Value: field}, {Key: "to", Value: "string"}, {Key: "onError", Value: ""}, {Key: "onNull", Value: ""}}}}
	case "date": // as the grid prints it
		text = bson.D{{Key: "$dateToString", Value: bson.D{{Key: "date", Value: bson.D{{Key: "$convert", Value: bson.D{{Key: "input", Value: field}, {Key: "to", Value: "date"}, {Key: "onError", Value: nil}}}}},
			{Key: "format", Value: "%Y-%m-%d %H:%M:%S"}, {Key: "onNull", Value: ""}}}}
	default:
		if !oddName(col) {
			return re
		}
		text = bson.D{{Key: "$convert", Value: bson.D{{Key: "input", Value: field}, {Key: "to", Value: "string"}, {Key: "onError", Value: ""}, {Key: "onNull", Value: ""}}}}
	}
	// an empty text (no value, or one without a text form) matches nothing
	return bson.D{{Key: "$expr", Value: bson.D{{Key: "$and", Value: bson.A{bson.D{{Key: "$ne", Value: bson.A{text, ""}}},
		bson.D{{Key: "$regexMatch", Value: bson.D{{Key: "input", Value: text}, {Key: "regex", Value: bson.D{{Key: "$literal", Value: pattern}}}, {Key: "options", Value: options}}}}}}}}}
}

func condition(col string, f db.Filter, typ string) (bson.D, error) {
	if oddName(col) {
		if d, ok, err := oddCondition(col, f, typ); ok {
			return d, err
		}
	}
	one := func(v any) bson.D { return bson.D{{Key: col, Value: v}} }
	op := func(name string, v any) bson.D { return one(bson.D{{Key: name, Value: v}}) }
	switch f.Op {
	case "=", "<>":
		c := candidates(f.Value, typ)
		switch {
		case len(c) == 1 && f.Op == "=":
			return op("$eq", c[0]), nil
		case len(c) == 1:
			return op("$ne", c[0]), nil
		case f.Op == "=":
			return op("$in", c), nil
		}
		return op("$nin", c), nil
	case "<":
		return op("$lt", candidates(f.Value, typ)[0]), nil
	case ">":
		return op("$gt", candidates(f.Value, typ)[0]), nil
	case "<=":
		return op("$lte", candidates(f.Value, typ)[0]), nil
	case ">=":
		return op("$gte", candidates(f.Value, typ)[0]), nil
	case "IS NULL", "IS NOT NULL":
		null, set := one(nil), op("$ne", nil)
		switch typ {
		case "array", "mixed", "null", "": // null also finds the arrays that hold one
			array := op("$type", "array")
			null, set = bson.D{{Key: "$and", Value: bson.A{null, bson.D{{Key: "$nor", Value: bson.A{array}}}}}}, bson.D{{Key: "$or", Value: bson.A{set, array}}}
		}
		if f.Op == "IS NULL" {
			return null, nil
		}
		return set, nil
	case "IN", "NOT IN":
		var items bson.A
		for _, it := range db.SplitList(f.Value) {
			items = append(items, candidates(it, typ)...)
		}
		if f.Op == "IN" {
			return op("$in", items), nil
		}
		return op("$nin", items), nil
	case "BETWEEN", "NOT BETWEEN":
		lo, hi, err := db.SplitBetween(f.Value)
		if err != nil {
			return nil, err
		}
		from, to := bounds(lo, hi, typ)
		rng := bson.D{{Key: "$gte", Value: from}, {Key: "$lte", Value: to}}
		if f.Op == "BETWEEN" {
			return one(rng), nil
		}
		return op("$not", rng), nil
	}
	if pattern, options, ok := textPattern(f); ok {
		d := textCond(col, typ, pattern, options)
		if f.Op == "Not contains" {
			d = bson.D{{Key: "$nor", Value: bson.A{d}}}
		}
		return d, nil
	}
	return nil, fmt.Errorf("unknown filter operator %q", f.Op)
}

// buildFilter converts the filter bar to a bson filter. rawDoc parses RawColumn values.
func buildFilter(fs db.FilterSet, ci *colInfo, rawDoc func(string) (bson.D, error)) (bson.D, error) {
	var parts bson.A
	for _, f := range fs.Active() {
		switch f.Column {
		case db.RawColumn:
			if strings.TrimSpace(f.Value) == "" {
				continue
			}
			d, err := rawDoc(f.Value)
			if err != nil {
				return nil, fmt.Errorf("raw filter: %w", err)
			}
			parts = append(parts, d)
		case db.AnyColumn:
			// a negated operator must hold for every column ("no column contains x"), the others for any
			join := "$or"
			if db.NegatedOp(f.Op) {
				join = "$and"
			}
			var ors bson.A
			for _, n := range ci.names {
				c, err := condition(n, f, ci.types[n])
				if err != nil {
					return nil, err
				}
				ors = append(ors, c)
			}
			if d := anywhere(f); d != nil {
				if join == "$and" {
					d = bson.D{{Key: "$nor", Value: bson.A{d}}}
				}
				ors = append(ors, d)
			}
			if len(ors) == 0 {
				return nil, fmt.Errorf("filter on any column needs a non-empty collection")
			}
			parts = append(parts, bson.D{{Key: join, Value: ors}})
		default:
			c, err := condition(f.Column, f, ci.types[f.Column])
			if err != nil {
				return nil, err
			}
			parts = append(parts, c)
		}
	}
	switch {
	case len(parts) == 0:
		return bson.D{}, nil
	case len(parts) == 1:
		return parts[0].(bson.D), nil
	case fs.Or:
		return bson.D{{Key: "$or", Value: parts}}, nil
	}
	return bson.D{{Key: "$and", Value: parts}}, nil
}
