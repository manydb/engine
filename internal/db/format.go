package db

import (
	"fmt"
	"time"
)

// dayOnly is the zone of a time that is a calendar day.
var dayOnly = time.FixedZone("date", 0)

// Day marks the value of a DATE column: FormatValue prints it without a clock. It stays a time for whatever has a type for
// one (a Parquet column, a key, the commit log).
func Day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, dayOnly)
}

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
		if x.Location() == dayOnly {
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
	default:
		return fmt.Sprint(x)
	}
}

// IsNull reports whether a pending-edit value means SQL NULL.
func IsNull(v any) bool { return v == nil || v == Null }
