package db

import (
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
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
	default:
		return fmt.Sprint(x)
	}
}

var (
	hexValue   = regexp.MustCompile(`(?i)^\\x([0-9a-f]{2})*$`)
	binaryType = regexp.MustCompile(`(?i)^((tiny|medium|long)?blob|(var)?binary|bytea|bytes|image|(long )?raw)\b`)
)

// EditedValue is the value to send for an edited cell. A binary cell is shown and edited as \x and hex digits, which
// only PostgreSQL reads as bytes, so for a binary column (or a cell that held bytes) that text becomes the bytes.
// A SQLite column declared without a type stores what it is given, so there a number stays a number.
func EditedValue(v, orig any, colType string) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if colType == "" {
		switch orig.(type) {
		case int64, float64:
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
				return f
			}
			return v
		}
	}
	if !hexValue.MatchString(s) {
		return v
	}
	if _, bin := orig.([]byte); !bin && !binaryType.MatchString(colType) {
		return v
	}
	b, err := hex.DecodeString(s[2:])
	if err != nil {
		return v
	}
	return b
}

// IsNull reports whether a pending-edit value means SQL NULL.
func IsNull(v any) bool { return v == nil || v == Null }
