package db

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// dayOnly is the zone of a time that is a calendar day.
var dayOnly = time.FixedZone("date", 0)

// Day marks the value of a DATE column: FormatValue prints it without a clock. It stays a time for whatever has a type for
// one (a Parquet column, a key, the commit log).
func Day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, dayOnly)
}

// IsDay reports whether t is the value of a DATE column (see Day).
func IsDay(t time.Time) bool { return t.Location() == dayOnly }

// FormatValue is how every grid and export prints a cell. NULL renders as "NULL".
func FormatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case special:
		switch x {
		case Default:
			return "DEFAULT"
		case Empty:
			return ""
		}
		return "NULL"
	case Expr:
		return string(x)
	case string:
		return x
	case []byte:
		return fmt.Sprintf("\\x%x", x)
	case time.Time:
		if IsDay(x) {
			return x.Format(time.DateOnly)
		}
		if name, off := x.Zone(); off != 0 && name == "" { // the value came with an offset; a named zone is only where the driver put it
			return x.Format("2006-01-02 15:04:05.999999999-07:00")
		}
		return x.Format("2006-01-02 15:04:05.999999999")
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		if a := math.Abs(x); a >= 1e-6 && a < 1e21 { // 1234567.5, not 1.2345675e+06: an amount in a REAL or DOUBLE column must be readable
			return strconv.FormatFloat(x, 'f', -1, 64)
		}
		return fmt.Sprint(x)
	default:
		return fmt.Sprint(x)
	}
}

// Unicode is v for a place that holds nothing but Unicode text, as JSON does: a text that is not UTF-8 becomes its bytes, which
// FormatValue writes as \x and hex digits. An encoder would put U+FFFD in the place of each wrong byte.
func Unicode(v any) any {
	if s, ok := v.(string); ok && !utf8.ValidString(s) {
		return []byte(s)
	}
	return v
}

var binaryType = regexp.MustCompile(`(?i)^((tiny|medium|long)?blob|(var)?binary|bytea|bytes|image|(long )?raw)\b`)

// HoldsBytes: a column of this type is binary, so that \x and hex digits typed into it are bytes.
func HoldsBytes(colType string) bool { return binaryType.MatchString(colType) }

// EditedValue is the value to send for an edited cell. A binary cell is shown and edited as \x and hex digits, which
// only PostgreSQL reads as bytes, so for a binary column (or a cell that held bytes) that text becomes the bytes.
// A SQLite column declared without a type stores what it is given, so there a number stays a number.
// \x with anything else behind it is refused: it is a slip, and stored as text it would replace the bytes.
// A text that is not UTF-8 is shown and edited the same way (see Unicode), and stays a text.
// A geometry is shown and edited as text (see WKT), which becomes bytes too: those of MySQL for a spatial column of its own,
// and in the layout they had for a cell that held a geometry.
func EditedValue(v, orig any, colType, dialect string) (any, error) {
	s, ok := v.(string)
	was, _ := orig.(string)
	notText := !utf8.ValidString(was)
	if !ok {
		if b, bin := v.([]byte); bin && notText { // edited in a hex view
			return string(b), nil
		}
		return v, nil
	}
	if !utf8.ValidString(s) { // the value itself, not typed
		return v, nil
	}
	if colType == "" {
		switch orig.(type) {
		case int64, float64:
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n, nil
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
				return f, nil
			}
			return v, nil
		}
	}
	old, bin := orig.([]byte)
	spatial := holdsGeom(dialect, colType)
	if len(s) < 2 || !strings.EqualFold(s[:2], `\x`) {
		l := geomLayout{mysql: true}
		if !spatial {
			if !geomStart.MatchString(s) {
				return v, nil
			}
			was := false
			if _, l, was = readGeom(old); !was {
				return v, nil
			}
		}
		return geomValue(s, l)
	}
	if !bin && !notText && !spatial && !HoldsBytes(colType) {
		return v, nil
	}
	b, err := hex.DecodeString(s[2:])
	if err != nil {
		return nil, errors.New("not whole bytes: \\x is followed by two hex digits for each byte")
	}
	if notText {
		return string(b), nil
	}
	return b, nil
}

// SameShown: a and b are the same in a cell, where NULL is not the text of it.
func SameShown(a, b any) bool { return IsNull(a) == IsNull(b) && FormatValue(a) == FormatValue(b) }

func geomValue(s string, l geomLayout) (any, error) {
	b, err := geomBytes(s, l)
	if err != nil {
		return nil, err // not a nil []byte
	}
	return b, nil
}

// IsNull reports whether a pending-edit value means SQL NULL.
func IsNull(v any) bool { return v == nil || v == Null }
