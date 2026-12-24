package commitlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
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
		if db.IsDay(v) {
			return tag("d", v.Format(time.DateOnly))
		}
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
			x.v, err = parseTime(s)
		case "d":
			var t time.Time
			t, err = parseTime(s + "T00:00:00Z")
			x.v = db.Day(t)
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

// parseTime reads a time in RFC 3339 whose year may have more than four digits: PostgreSQL's go up to 294276, those of a date to 5874897.
func parseTime(s string) (time.Time, error) {
	digits, rest, _ := strings.Cut(s, "-")
	year, err := strconv.Atoi(digits)
	if len(digits) > 4 && err == nil {
		s = fmt.Sprintf("%04d-%s", 2000+year%400, rest) // the calendar repeats every 400 years
	} else {
		year = 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return t, err
	}
	if _, off := t.Zone(); off != 0 {
		t = t.In(time.FixedZone("", off)) // also when it is the one of this machine: db.FormatValue shows an offset without a name
	}
	if year != 0 {
		t = t.AddDate(year-t.Year(), 0, 0)
	}
	return t, nil
}

// moment is v without the mark that a time is a day: the log of an older version does not have it.
func moment(v any) any {
	if t, ok := v.(time.Time); ok && db.IsDay(t) {
		return t.UTC()
	}
	return v
}

// same compares two cells as the log writes them, so a value read back from the log equals the one it came from.
func same(a, b any) bool {
	x, err1 := json.Marshal(value{moment(a)})
	y, err2 := json.Marshal(value{moment(b)})
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}
