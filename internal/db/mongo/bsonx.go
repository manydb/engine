package mongo

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// rawJS is text emitted verbatim into generated shell statements.
type rawJS string

func typeName(v any) string {
	switch x := v.(type) {
	case nil, bson.Null:
		return "null"
	case string:
		return "string"
	case int32:
		return "int32"
	case int64:
		return "int64"
	case float64:
		return "double"
	case bool:
		return "bool"
	case bson.DateTime, time.Time:
		return "date"
	case bson.ObjectID:
		return "objectId"
	case bson.D, bson.M:
		return "object"
	case bson.A:
		return "array"
	case bson.Decimal128:
		return "decimal"
	case bson.Binary:
		if isUUID(x) {
			return "uuid"
		}
		return "binData"
	case bson.Timestamp:
		return "timestamp"
	}
	return "other"
}

// isUUID: subtype 4. The legacy subtype 3 has a byte order that depends on the driver that wrote it, so it stays binary.
func isUUID(b bson.Binary) bool { return b.Subtype == bson.TypeBinaryUUID && len(b.Data) == 16 }

func uuidText(b []byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// extJSON renders any BSON value as compact relaxed extended JSON.
func extJSON(v any) string {
	if _, bad := notText(v); bad {
		v = eachText(v, db.HoldText)
	}
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return fmt.Sprint(v)
	}
	return db.HeldJSON(string(b[len(`{"v":`) : len(b)-1]))
}

// cell converts a decoded BSON value to the normalized Result cell.
func cell(v any) any {
	switch x := v.(type) {
	case nil, bson.Null, bson.Undefined:
		return nil
	case string, bool, int64, float64:
		return x
	case int32:
		return int64(x)
	case bson.DateTime:
		return x.Time().UTC() // UTC like the JSON view's $date and parseDate, so an edit round-trips
	case time.Time:
		return x.UTC()
	case bson.ObjectID:
		return x.Hex()
	case bson.Binary:
		if isUUID(x) {
			return uuidText(x.Data)
		}
		return x.Data
	case bson.Decimal128:
		return x.String()
	}
	return extJSON(v)
}

// typedLongs writes every int64 as {"$numberLong": "..."}: relaxed extended JSON has a plain number for it, which reads
// back as an int32, in an export as well as in a document copied from the Json view.
func typedLongs(v any) any {
	switch x := v.(type) {
	case int64:
		return bson.D{{Key: "$numberLong", Value: strconv.FormatInt(x, 10)}}
	case bson.D:
		out := make(bson.D, len(x))
		for i, e := range x {
			out[i] = bson.E{Key: e.Key, Value: typedLongs(e.Value)}
		}
		return out
	case bson.A:
		out := make(bson.A, len(x))
		for i, e := range x {
			out[i] = typedLongs(e)
		}
		return out
	}
	return v
}

func jsonString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

// jsLit renders v for a shell statement: readable spacing, extended JSON for BSON-only types.
func jsLit(v any) string {
	switch x := v.(type) {
	case rawJS:
		return string(x)
	case string:
		return jsonString(x)
	case bson.D:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = jsonString(e.Key) + ": " + jsLit(e.Value)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case bson.A:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = jsLit(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case float64: // integral doubles would otherwise come back as ints
		if x == math.Trunc(x) && !math.IsInf(x, 0) {
			f, prec := byte('f'), 1
			if math.Abs(x) >= 1e15 {
				f, prec = 'g', -1
			}
			return `{"$numberDouble": "` + strconv.FormatFloat(x, f, prec, 64) + `"}`
		}
	case int64:
		return `{"$numberLong": "` + strconv.FormatInt(x, 10) + `"}`
	}
	return extJSON(v)
}

var dateLayouts = []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02"}

func parseDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad date %q", s)
}

// coerceTyped converts s to the Go value of a known scalar BSON type; ok=false when typ is not one
// of those (callers decide what to do) and err reports an unparsable value.
func coerceTyped(s, typ string) (v any, ok bool, err error) {
	t := strings.TrimSpace(s)
	switch typ {
	case "string":
		return s, true, nil
	case "int32":
		n, e := strconv.ParseInt(t, 10, 32)
		return int32(n), true, e
	case "int64":
		n, e := strconv.ParseInt(t, 10, 64)
		return n, true, e
	case "double":
		f, e := strconv.ParseFloat(t, 64)
		return f, true, e
	case "bool":
		b, e := strconv.ParseBool(t)
		return b, true, e
	case "date":
		d, e := parseDate(t)
		return bson.NewDateTimeFromTime(d), true, e
	case "objectId":
		o, e := bson.ObjectIDFromHex(t)
		return o, true, e
	case "decimal":
		d, e := bson.ParseDecimal128(t)
		return d, true, e
	case "uuid":
		b, e := hex.DecodeString(strings.ReplaceAll(strings.TrimPrefix(t, `\x`), "-", ""))
		if e == nil && len(b) != 16 {
			e = fmt.Errorf("%q is not a UUID", t)
		}
		return bson.Binary{Subtype: bson.TypeBinaryUUID, Data: b}, true, e
	case "binData": // the grid shows binary as \x<hex> (db.FormatValue); the subtype is not kept, so it is generic
		b, e := hex.DecodeString(strings.TrimPrefix(t, `\x`))
		return bson.Binary{Data: b}, true, e
	}
	return nil, false, nil
}

// parseJSONValue reads s as one extended JSON value (number, bool, null, object, array...).
func parseJSONValue(s string) (any, bool) {
	v, err := readJSONValue(s)
	return v, err == nil
}

func readJSONValue(s string) (any, error) {
	var syntax json.RawMessage // the driver's parser stops at the closing bracket and says nothing about what follows it
	if err := json.Unmarshal([]byte(s), &syntax); err != nil {
		return nil, err
	}
	var w bson.D
	held := db.HoldJSON(s)
	if err := bson.UnmarshalExtJSON([]byte(`{"v":`+held+`}`), false, &w); err != nil {
		return nil, err
	}
	if held != s { // Plan refuses such a text; its hex digits must not be stored in its place
		return eachText(w[0].Value, db.TextOf), nil
	}
	return w[0].Value, nil
}

// checkDocText refuses the edited text of a field that holds a document, a list or another value the grid shows as JSON when
// it is not JSON any more: it would take the place of the document as a string.
func checkDocText(old, val any, field string) error {
	text, ok := val.(string)
	shown, _ := cell(old).(string)
	if _, isText := old.(string); !ok || isText || !strings.HasPrefix(shown, "{") && !strings.HasPrefix(shown, "[") {
		return nil
	}
	if _, err := readJSONValue(text); err != nil {
		return fmt.Errorf("field %s: not valid JSON: %w (a text in its place has to be in double quotes)", field, err)
	}
	return nil
}

// coerceSet turns a GUI edit value into the BSON value to store, guided by the field's cached type.
func coerceSet(v any, typ, field string) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case db.JSONValue:
		return fromJSONValue(string(x), typ, field)
	case db.DocValue:
		return fromJSONValue(string(x), "", field)
	case db.Expr:
		if e := strings.ToUpper(string(x)); e == "NOW()" || e == "CURRENT_TIMESTAMP" {
			return rawJS("new Date()"), nil
		}
		return rawJS(x), nil
	case int64: // a cell holds every integer as int64: a duplicated row keeps the field's int32
		if typ == "int32" && int64(int32(x)) == x {
			return int32(x), nil
		}
		return x, nil
	case []byte:
		switch {
		case typ == "string" && utf8.Valid(x): // a text file loaded into the cell
			return string(x), nil
		case typ == "uuid" && len(x) == 16:
			return bson.Binary{Subtype: bson.TypeBinaryUUID, Data: x}, nil
		}
		return bson.Binary{Data: x}, nil
	case string:
		tv, ok, err := coerceTyped(x, typ)
		if err != nil {
			return nil, fmt.Errorf("field %s: cannot convert %q to %s", field, x, typ)
		}
		if ok {
			return tv, nil
		}
		if jv, ok := parseJSONValue(x); ok {
			return jv, nil
		}
		if t := strings.TrimSpace(x); (typ == "object" || typ == "array") && (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) { // a typo must not turn a document into text
			return nil, fmt.Errorf("field %s: not valid JSON: %s", field, x)
		}
		return x, nil
	}
	switch {
	case db.IsNull(v):
		return nil, nil
	case v == db.Empty:
		return "", nil
	}
	return v, nil
}

// fromJSONValue reads a value of an imported document. It says itself what it is; the field's type only decides what plain
// JSON has no form for: a date or an ObjectId written as a string, and the width of a number.
func fromJSONValue(text, typ, field string) (any, error) {
	v, ok := parseJSONValue(text)
	if !ok {
		return nil, fmt.Errorf("field %s: not valid extended JSON: %s", field, text)
	}
	switch x := v.(type) {
	case string:
		switch typ {
		case "date", "objectId", "uuid", "decimal", "binData":
			if t, ok, err := coerceTyped(x, typ); ok && err == nil {
				return t, nil
			}
		}
	case int32, int64, float64:
		switch typ {
		case "int64", "double", "decimal":
			if t, ok, err := coerceTyped(strings.Trim(text, " \t\r\n"), typ); ok && err == nil {
				return t, nil
			}
		}
	}
	return v, nil
}

// notText is the first text in v, field names included, that is not valid UTF-8. The server stores one, and then many
// programs cannot read the collection any more.
func notText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, !utf8.ValidString(x)
	case bson.D:
		for _, e := range x {
			if s, bad := notText(e.Key); bad {
				return s, true
			}
			if s, bad := notText(e.Value); bad {
				return s, true
			}
		}
	case bson.A:
		for _, e := range x {
			if s, bad := notText(e); bad {
				return s, true
			}
		}
	}
	return "", false
}

// eachText is v with f of every text in it, field names included.
func eachText(v any, f func(string) string) any {
	switch x := v.(type) {
	case string:
		return f(x)
	case bson.D:
		out := make(bson.D, len(x))
		for i, e := range x {
			out[i] = bson.E{Key: f(e.Key), Value: eachText(e.Value, f)}
		}
		return out
	case bson.A:
		out := make(bson.A, len(x))
		for i, e := range x {
			out[i] = eachText(e, f)
		}
		return out
	}
	return v
}

// Doc extracts a nested value by dotted path from a decoded document.
func lookup(d bson.D, path string) (any, bool) {
	var cur any = d
	for _, p := range strings.Split(path, ".") {
		dd, ok := cur.(bson.D)
		if !ok {
			return nil, false
		}
		found := false
		for _, e := range dd {
			if e.Key == p {
				cur, found = e.Value, true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return cur, true
}

func toInt(v any) int64 {
	switch x := v.(type) {
	case int32:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}

// render builds a Result from documents. known are cached field names that keep the grid stable.
func render(docs []bson.D, known []string, ktypes map[string]string) *db.Result {
	idx := map[string]int{}
	var names []string
	add := func(n string) {
		if _, ok := idx[n]; !ok {
			idx[n] = len(names)
			names = append(names, n)
		}
	}
	for _, n := range known {
		add(n)
	}
	if len(known) == 0 {
		for _, d := range docs {
			if _, ok := lookup(d, "_id"); ok {
				add("_id")
				break
			}
		}
	}
	for _, d := range docs {
		for _, e := range d {
			add(e.Key)
		}
	}
	seen := make([]map[string]bool, len(names))
	res := &db.Result{HasRows: true, Columns: make([]db.ResultColumn, len(names))}
	for i := range seen {
		seen[i] = map[string]bool{}
	}
	for _, d := range docs {
		row := make([]any, len(names))
		for _, e := range d {
			i := idx[e.Key]
			row[i] = cell(e.Value)
			seen[i][typeName(e.Value)] = true
		}
		res.Rows = append(res.Rows, row)
		whole := typedLongs(d)
		if _, bad := notText(d); bad {
			whole = eachText(whole, db.HoldText)
		}
		if b, err := bson.MarshalExtJSON(whole, false, false); err == nil {
			res.Docs = append(res.Docs, db.HeldJSON(string(b)))
		} else {
			res.Docs = append(res.Docs, "{}")
		}
	}
	for i, n := range names {
		t := ktypes[n]
		if len(seen[i]) > 1 {
			delete(seen[i], "null")
		}
		switch len(seen[i]) {
		case 0:
		case 1:
			for k := range seen[i] {
				t = k
			}
		default:
			t = "mixed"
		}
		res.Columns[i] = db.ResultColumn{Name: n, Type: t}
	}
	return res
}

// project keeps only the wanted columns of res (Docs stay whole); unknown names are ignored.
func project(res *db.Result, want []string) *db.Result {
	if len(want) == 0 {
		return res
	}
	var keep []int
	for _, w := range want {
		for i, c := range res.Columns {
			if c.Name == w {
				keep = append(keep, i)
			}
		}
	}
	if len(keep) == 0 {
		return res
	}
	cols := make([]db.ResultColumn, len(keep))
	for j, i := range keep {
		cols[j] = res.Columns[i]
	}
	for r, row := range res.Rows {
		out := make([]any, len(keep))
		for j, i := range keep {
			out[j] = row[i]
		}
		res.Rows[r] = out
	}
	res.Columns = cols
	return res
}
