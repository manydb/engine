package db

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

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

// IsNull reports whether a pending-edit value means SQL NULL.
func IsNull(v any) bool { return v == nil || v == Null }
