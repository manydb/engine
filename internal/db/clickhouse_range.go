// clickhouse_range.go: Values a ClickHouse column cannot hold. The server wraps numbers (300 in a UInt8 is 44) and moves
// dates into the range of their type without a word, and a mutation cannot be taken back, so such a value is refused
// before anything is sent.

package db

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

var (
	chIntRe      = regexp.MustCompile(`^(U?)Int(8|16|32|64|128|256)$`)
	chDecimalRe  = regexp.MustCompile(`^Decimal\(\s*(\d+)\s*,\s*(\d+)\s*\)$`)
	chDateTimeRe = regexp.MustCompile(`^DateTime(64)?(?:\(\s*(\d+)?\s*,?\s*(?:'([^']+)')?\s*\))?$`)
	chWholeRe    = regexp.MustCompile(`^[+-]?\d+$`)
	chUnixRe     = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
	chCompactRe  = regexp.MustCompile(`^(\d{4})(\d\d)(\d\d)$`)
	chDayRe      = regexp.MustCompile(`^(\d{4})\D(\d\d?)\D(\d\d?)(?:[ T](\d\d?):(\d\d?):(\d\d?)(?:\.\d+)?)?$`)
)

// ClickHouseHolds says why a column of the type typ cannot hold v, "" when it can or when the server judges by itself
// (text that is no number, an expression). zone is the server's time zone, asked for only when it decides.
func ClickHouseHolds(typ string, v any, zone func() *time.Location) string {
	t := chBase(typ)
	switch x := v.(type) {
	case time.Time:
		v = x.Format("2006-01-02 15:04:05.999999999")
	case Expr, []byte, bool:
		return ""
	}
	if IsNull(v) || v == Default || v == Empty {
		return ""
	}
	s := FormatValue(v)
	switch {
	case chContainer(t):
		return chItemsHold(t, s, zone)
	case t == "Float32" || t == "Float64":
		bits := 64
		if t == "Float32" {
			bits = 32
		}
		if f, err := strconv.ParseFloat(s, bits); err != nil && math.IsInf(f, 0) {
			return chOutOfRange(s, t, "up to "+map[int]string{32: "3.4e38", 64: "1.8e308"}[bits])
		}
	case t == "Date" || t == "Date32":
		return chDateHolds(t, s)
	}
	if m := chIntRe.FindStringSubmatch(t); m != nil && chWholeRe.MatchString(s) {
		n, _ := new(big.Int).SetString(strings.TrimPrefix(s, "+"), 10)
		lo, hi := chIntRange(m[1] != "", m[2])
		if n.Cmp(lo) < 0 || n.Cmp(hi) > 0 {
			return chOutOfRange(s, t, lo.String()+" to "+hi.String())
		}
	}
	if m := chDecimalRe.FindStringSubmatch(t); m != nil {
		p, _ := strconv.Atoi(m[1])
		scale, _ := strconv.Atoi(m[2])
		// digits before the point; no arithmetic, which would write out the zeros of 1e999999999
		if d, err := decimal.NewFromString(s); err == nil && !d.IsZero() && d.NumDigits()+int(d.Exponent()) > p-scale {
			return chOutOfRange(s, t, fmt.Sprintf("%d digits before the decimal point", p-scale))
		}
	}
	if m := chDateTimeRe.FindStringSubmatch(t); m != nil {
		return chDateTimeHolds(t, s, m[1] != "", m[2], m[3], zone)
	}
	return ""
}

func chOutOfRange(s, typ, limits string) string {
	return fmt.Sprintf("%s is out of range for %s (%s)", s, typ, limits)
}

func chIntRange(unsigned bool, bits string) (lo, hi *big.Int) {
	n, _ := strconv.Atoi(bits)
	one := big.NewInt(1)
	if unsigned {
		return new(big.Int), new(big.Int).Sub(new(big.Int).Lsh(one, uint(n)), one)
	}
	half := new(big.Int).Lsh(one, uint(n-1))
	return new(big.Int).Neg(half), new(big.Int).Sub(half, one)
}

// chWallClock reads the date and the clock of m, a match of chDayRe or chCompactRe; ok is false for a day or a time that
// does not exist, which the server would turn into another one (February 31 into March 2).
func chWallClock(m []string, loc *time.Location) (at time.Time, ok bool) {
	var n [6]int
	for i := range n {
		if i+1 < len(m) {
			n[i], _ = strconv.Atoi(m[i+1])
		}
	}
	day := time.Date(n[0], time.Month(n[1]), n[2], 0, 0, 0, 0, time.UTC)
	ok = day.Year() == n[0] && int(day.Month()) == n[1] && day.Day() == n[2] && n[3] < 24 && n[4] < 60 && n[5] < 60
	return time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], 0, loc), ok
}

func chDateHolds(t, s string) string {
	m := chDayRe.FindStringSubmatch(s)
	if m == nil {
		if m = chCompactRe.FindStringSubmatch(s); m == nil {
			return ""
		}
	}
	at, ok := chWallClock(m, time.UTC)
	if !ok {
		return s + " is not a date"
	}
	first, last := "1970-01-01", "2149-06-06"
	if t == "Date32" {
		first, last = "1900-01-01", "2299-12-31"
	}
	if day := at.Format(time.DateOnly); day < first || day > last {
		return chOutOfRange(s, t, first+" to "+last)
	}
	return ""
}

func chDateTimeHolds(t, s string, is64 bool, precision, name string, zone func() *time.Location) string {
	first, last := time.Unix(0, 0).UTC(), time.Unix(math.MaxUint32, 0).UTC()
	if is64 {
		first, last = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2299, 12, 31, 23, 59, 59, 0, time.UTC)
		if precision == "9" { // counted in nanoseconds
			last = time.Unix(math.MaxInt64/1_000_000_000, 0).UTC()
		}
	}
	const layout = "2006-01-02 15:04:05"
	bad := func() string { return chOutOfRange(s, t, first.Format(layout)+" to "+last.Format(layout)+" UTC") }
	if chUnixRe.MatchString(s) { // seconds since 1970
		d, err := decimal.NewFromString(s)
		if err != nil {
			return ""
		}
		if digits := len(strings.TrimPrefix(s, "-")); is64 && digits > 10 && !strings.Contains(s, ".") { // so many digits count the fraction too
			p, _ := strconv.Atoi(precision)
			d = d.Shift(-int32(p))
		}
		if d.LessThan(decimal.NewFromInt(first.Unix())) || d.GreaterThanOrEqual(decimal.NewFromInt(last.Unix()+1)) {
			return bad()
		}
		return ""
	}
	m := chDayRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	wall, ok := chWallClock(m, time.UTC)
	switch {
	case !ok:
		return s + " is not a date and time"
	case is64 && wall.Before(first): // the server compares the wall clock here
		return bad()
	case wall.After(first.AddDate(0, 0, 1)) && wall.Before(last.AddDate(0, 0, -1)):
		return ""
	}
	loc, err := time.LoadLocation(name)
	if name == "" || err != nil {
		loc = zone()
	}
	if at, _ := chWallClock(m, loc); !is64 && at.Before(first) || at.After(last) || is64 && wall.After(last) {
		return bad()
	}
	return ""
}

// chItemsHold looks at the values of a JSON array, map or tuple, as the grid shows them.
func chItemsHold(t, s string, zone func() *time.Location) string {
	open := strings.IndexByte(t, '(')
	if open < 0 || !strings.HasSuffix(t, ")") {
		return ""
	}
	inner := chSplit(t[open+1 : len(t)-1])
	item := func(typ string, raw json.RawMessage) string {
		text := strings.TrimSpace(string(raw))
		if text == "null" {
			return ""
		}
		var str string
		if json.Unmarshal(raw, &str) == nil {
			text = str
		}
		return ClickHouseHolds(typ, text, zone)
	}
	switch t[:open] {
	case "Array", "Tuple":
		var list []json.RawMessage
		if json.Unmarshal([]byte(s), &list) != nil {
			return ""
		}
		for i, raw := range list {
			typ := inner[0]
			if t[:open] == "Tuple" {
				if i >= len(inner) {
					return ""
				}
				typ = inner[i]
				if name, rest, ok := strings.Cut(typ, " "); ok && !strings.Contains(name, "(") { // a named field
					typ = rest
				}
			}
			if why := item(typ, raw); why != "" {
				return why
			}
		}
	case "Map":
		var m map[string]json.RawMessage
		if len(inner) != 2 || json.Unmarshal([]byte(s), &m) != nil {
			return ""
		}
		for k, raw := range m {
			if why := ClickHouseHolds(inner[0], k, zone); why != "" {
				return why
			}
			if why := item(inner[1], raw); why != "" {
				return why
			}
		}
	}
	return ""
}

// chBase strips Nullable( ) and LowCardinality( ).
func chBase(typ string) string {
	for {
		t := strings.TrimPrefix(strings.TrimPrefix(typ, "LowCardinality("), "Nullable(")
		if t == typ {
			return t
		}
		typ = strings.TrimSuffix(t, strings.Repeat(")", strings.Count(typ[:len(typ)-len(t)], "(")))
	}
}

func chContainer(t string) bool {
	return strings.HasPrefix(t, "Array(") || strings.HasPrefix(t, "Map(") || strings.HasPrefix(t, "Tuple(")
}

// chSplit cuts the arguments of a type at their outer commas.
func chSplit(args string) (out []string) {
	depth, from, quoted := 0, 0, false
	for i, r := range args {
		switch {
		case r == '\'' || r == '`':
			quoted = !quoted
		case quoted:
		case r == '(':
			depth++
		case r == ')':
			depth--
		case r == ',' && depth == 0:
			out, from = append(out, strings.TrimSpace(args[from:i])), i+1
		}
	}
	return append(out, strings.TrimSpace(args[from:]))
}
