package commitlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"

	"manydb/internal/db"
)

// value is a cell in the log. Its JSON keeps the Go type, because the value may be written back: null, a string and a
// bool are themselves, everything else is an object with one key naming the type ({"i":"42"}). Numbers are strings
// inside it so no JSON reader rounds a large one.
type value struct{ v any }

func (x value) MarshalJSON() ([]byte, error) {
	tag := func(k string, v any) ([]byte, error) { return json.Marshal(map[string]any{k: v}) }
	switch v := x.v.(type) {
	case nil:
		return []byte("null"), nil
	case bool:
		return json.Marshal(v)
	case string:
		if !utf8.ValidString(v) { // JSON would replace the bytes
			return tag("s", []byte(v))
		}
		return json.Marshal(v)
	case int64:
		return tag("i", strconv.FormatInt(v, 10))
	case uint64:
		return tag("u", strconv.FormatUint(v, 10))
	case float64:
		return tag("f", strconv.FormatFloat(v, 'g', -1, 64))
	case []byte:
		return tag("b", v)
	case time.Time:
		return tag("t", v.Format(time.RFC3339Nano))
	}
	if db.IsNull(x.v) {
		return []byte("null"), nil
	}
	return json.Marshal(db.FormatValue(x.v))
}

func (x *value) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '{' {
		return json.Unmarshal(b, &x.v)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	for k, s := range m {
		var err error
		switch k {
		case "i":
			x.v, err = strconv.ParseInt(s, 10, 64)
		case "u":
			x.v, err = strconv.ParseUint(s, 10, 64)
		case "f":
			x.v, err = strconv.ParseFloat(s, 64)
		case "t":
			x.v, err = time.Parse(time.RFC3339Nano, s)
		case "b", "s":
			var raw []byte
			err = json.Unmarshal([]byte(strconv.Quote(s)), &raw)
			if x.v = raw; k == "s" {
				x.v = string(raw)
			}
		default:
			err = fmt.Errorf("unknown value type %q in the commit log", k)
		}
		return err
	}
	return fmt.Errorf("empty value in the commit log")
}

// same compares two cells as the log writes them, so a value read back from the log equals the one it came from.
func same(a, b any) bool {
	x, err1 := json.Marshal(value{a})
	y, err2 := json.Marshal(value{b})
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}
