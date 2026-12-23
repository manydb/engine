package mongo

import (
	"reflect"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// field is a document's own top-level field; lookup would read "a.b" as a path.
func field(d bson.D, name string) (any, bool) {
	for _, e := range d {
		if e.Key == name {
			return e.Value, true
		}
	}
	return nil, false
}

// idCandidates lists every BSON value whose grid cell is v (see cell).
func idCandidates(v any) bson.A {
	switch x := v.(type) {
	case []byte:
		var out bson.A // the cell does not show the subtype
		for t := 0; t < 256; t++ {
			if t < 7 || t == 8 || t >= 128 { // 7 (column) and 9 (vector) have a format the server checks, the rest is reserved
				out = append(out, bson.Binary{Subtype: byte(t), Data: x})
			}
		}
		return out
	case string:
		out := bson.A{x}
		for _, t := range []string{"objectId", "decimal", "uuid"} {
			if c, _, err := coerceTyped(x, t); err == nil {
				out = append(out, c)
			}
		}
		if c, ok := parseJSONValue(x); ok && canBeID(c) {
			out = append(out, c)
		}
		return out
	case time.Time:
		return bson.A{bson.NewDateTimeFromTime(x)}
	}
	if db.IsNull(v) {
		return bson.A{nil}
	}
	return bson.A{v}
}

// canBeID: an _id is never a regular expression or an array, and its fields never start with $. In the $in list the first
// would match other documents and the last would make the server refuse the whole query.
func canBeID(v any) bool {
	switch x := v.(type) {
	case bson.Regex, bson.A:
		return false
	case bson.D:
		for _, e := range x {
			if strings.HasPrefix(e.Key, "$") {
				return false
			}
		}
	}
	return true
}

func sameCell(a, b any) bool {
	if t, ok := a.(time.Time); ok {
		u, ok := b.(time.Time)
		return ok && t.Equal(u)
	}
	return a == nil && db.IsNull(b) || reflect.DeepEqual(a, b)
}

// keepTypes gives v, read from edited text, the types that text cannot show, from the value it replaces: int64 and
// double inside a document or an array, and the subtype of binary data.
func keepTypes(v, old any) any {
	switch o := old.(type) {
	case int64:
		if n, ok := v.(int32); ok {
			return int64(n)
		}
	case float64:
		switch n := v.(type) {
		case int32:
			return float64(n)
		case int64:
			return float64(n)
		}
	case bson.Binary:
		if b, ok := v.(bson.Binary); ok && b.Subtype == 0 {
			b.Subtype = o.Subtype
			return b
		}
	case bson.D:
		if d, ok := v.(bson.D); ok {
			for i, e := range d {
				if f, ok := field(o, e.Key); ok {
					d[i].Value = keepTypes(e.Value, f)
				}
			}
		}
	case bson.A:
		if a, ok := v.(bson.A); ok && len(a) == len(o) { // after an insertion or a removal the positions no longer match
			for i := range a {
				a[i] = keepTypes(a[i], o[i])
			}
		}
	}
	return v
}

// literalName: $set reads a dot as a path and refuses a leading $ and an empty name, so such a field needs $setField.
func literalName(n string) bool {
	return n == "" || strings.Contains(n, ".") || strings.HasPrefix(n, "$")
}

func literalNames(ds ...bson.D) bool {
	for _, d := range ds {
		for _, e := range d {
			if literalName(e.Key) {
				return true
			}
		}
	}
	return false
}

// setFields is the pipeline form of $set and $unset, which takes any field name (MongoDB 5.0).
func setFields(set, unset bson.D) bson.A {
	var out bson.A
	add := func(name string, value any) {
		out = append(out, bson.D{{Key: "$replaceWith", Value: bson.D{{Key: "$setField", Value: bson.D{
			{Key: "field", Value: bson.D{{Key: "$literal", Value: name}}}, {Key: "input", Value: "$$ROOT"}, {Key: "value", Value: value}}}}}})
	}
	for _, e := range set {
		add(e.Key, bson.D{{Key: "$literal", Value: e.Value}})
	}
	for _, e := range unset {
		add(e.Key, "$$REMOVE")
	}
	return out
}
