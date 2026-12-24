package db

import (
	"strings"
	"testing"
	"time"
)

// values a column holds, and values the server would store as something else.
var chRangeCases = map[string]struct{ ok, bad []string }{
	"UInt8":                             {[]string{"0", "255", "+12", "007"}, []string{"256", "300", "-1"}},
	"Int8":                              {[]string{"-128", "127"}, []string{"-129", "128"}},
	"UInt16":                            {[]string{"65535"}, []string{"65536", "70000"}},
	"Int16":                             {[]string{"-32768", "32767"}, []string{"-32769", "32768"}},
	"UInt32":                            {[]string{"4294967295"}, []string{"4294967296"}},
	"Int32":                             {[]string{"-2147483648", "2147483647"}, []string{"3000000000", "-2147483649"}},
	"UInt64":                            {[]string{"18446744073709551615"}, []string{"18446744073709551616"}},
	"Int64":                             {[]string{"-9223372036854775808", "9223372036854775807"}, []string{"9223372036854775808"}},
	"UInt128":                           {[]string{"340282366920938463463374607431768211455"}, []string{"340282366920938463463374607431768211456"}},
	"Int128":                            {[]string{"-170141183460469231731687303715884105728"}, []string{"170141183460469231731687303715884105728"}},
	"UInt256":                           {[]string{"115792089237316195423570985008687907853269984665640564039457584007913129639935"}, []string{"115792089237316195423570985008687907853269984665640564039457584007913129639936"}},
	"Int256":                            {[]string{"-57896044618658097711785492504343953926634992332820282019728792003956564819968"}, []string{"57896044618658097711785492504343953926634992332820282019728792003956564819968"}},
	"Nullable(UInt8)":                   {[]string{"255"}, []string{"256"}},
	"LowCardinality(UInt8)":             {[]string{"255"}, []string{"256"}},
	"Decimal(9, 2)":                     {[]string{"9999999.99", "-9999999.99", "1e3", "0", "0.00"}, []string{"10000000", "123456789.12", "1e999999999"}},
	"Decimal(76, 0)":                    {[]string{strings.Repeat("9", 76)}, []string{"1" + strings.Repeat("0", 76)}},
	"Float32":                           {[]string{"3.4e38", "-inf", "nan", "0.1"}, []string{"1e39", "-1e39"}},
	"Float64":                           {[]string{"1e308", "inf"}, []string{"1e309"}},
	"Date":                              {[]string{"1970-01-01", "2149-06-06", "2020-1-2", "2020/01/02", "20200102", "2020-02-29"}, []string{"1969-12-31", "2149-06-07", "2200-01-01", "22000101", "2021-02-29", "2020-13-45", "0001-01-01"}},
	"Date32":                            {[]string{"1900-01-01", "2299-12-31"}, []string{"1899-12-31", "2300-01-01", "1800-01-01", "2020-04-31"}},
	"DateTime":                          {[]string{"1970-01-01 00:00:00", "2106-02-07 06:28:15", "2020-01-01", "1700000000", "4294967295"}, []string{"1969-12-31 23:59:59", "2106-02-07 06:28:16", "2200-01-01", "2020-01-01 25:00:00", "2020-02-30 00:00:00", "4294967296"}},
	"DateTime('Asia/Tokyo')":            {[]string{"1970-01-01 09:00:00", "2106-02-07 15:28:15"}, []string{"1970-01-01 08:59:59", "2106-02-07 15:28:16"}},
	"DateTime64(3)":                     {[]string{"1900-01-01 00:00:00", "2299-12-31 23:59:59.999", "1700000000.123", "1700000000123", "-1700000000.5"}, []string{"1800-01-01 00:00:00", "2300-01-01 00:00:00", "2020-13-01 05:00:00", "17000000001234", "-3000000000"}},
	"DateTime64(9)":                     {[]string{"2262-04-11 23:47:16"}, []string{"2262-04-11 23:47:17", "2270-01-01 00:00:00"}},
	"DateTime64(3, 'Asia/Tokyo')":       {[]string{"1900-01-01 05:00:00"}, []string{"1899-12-31 23:00:00"}},
	"DateTime64(3, 'America/New_York')": {[]string{"2299-12-31 18:00:00"}, []string{"2299-12-31 23:00:00"}},
	"Array(UInt8)":                      {[]string{"[1, 255]", "[]"}, []string{"[1, 256]"}},
	"Array(Nullable(Int8))":             {[]string{"[null, 1]"}, []string{"[null, 200]"}},
	"Array(Array(Date))":                {[]string{`[["2020-01-01"]]`}, []string{`[["2200-01-01"]]`}},
	"Map(String, UInt8)":                {[]string{`{"k":1}`}, []string{`{"k":300}`}},
	"Map(UInt8, String)":                {[]string{`{"1":"x"}`}, []string{`{"300":"x"}`}},
	"Tuple(UInt8, String)":              {[]string{`[1, "300"]`}, []string{`[300, "x"]`}},
	"Tuple(a String, b Decimal(4, 2))":  {[]string{`["100", 99.99]`}, []string{`["x", 100]`}},
}

func TestClickHouseHolds(t *testing.T) {
	utc := func() *time.Location { return time.UTC }
	for typ, c := range chRangeCases {
		for _, v := range c.ok {
			if why := ClickHouseHolds(typ, v, utc); why != "" {
				t.Errorf("%s refuses %s: %s", typ, v, why)
			}
		}
		for _, v := range c.bad {
			if ClickHouseHolds(typ, v, utc) == "" {
				t.Errorf("%s takes %s", typ, v)
			}
		}
	}
	for _, v := range []any{nil, Null, Default, Empty, Expr("300"), "abc", "12.5", true} { // the server's to judge
		if why := ClickHouseHolds("UInt8", v, utc); why != "" {
			t.Errorf("%v: %s", v, why)
		}
	}
	for _, v := range []any{int64(300), uint64(300), float64(300)} {
		if got := ClickHouseHolds("UInt8", v, utc); got != "300 is out of range for UInt8 (0 to 255)" {
			t.Errorf("%T: %q", v, got)
		}
	}
	if got := ClickHouseHolds("DateTime", "2106-02-07 06:28:15", func() *time.Location { return time.FixedZone("w", -3600) }); got == "" {
		t.Error("a column without a zone has the server's")
	}
}

// A bulk update has no Plan of the engine: TypeValues is where it is checked.
func TestTypeValuesClickHouseRange(t *testing.T) {
	types := map[string]string{"u": "UInt8"}
	if _, err := TypeValues("clickhouse", types, []KeyVal{{Col: "u", Val: "300"}}); err == nil || err.Error() != `column "u": 300 is out of range for UInt8 (0 to 255)` {
		t.Error(err)
	}
	if kvs, err := TypeValues("clickhouse", types, []KeyVal{{Col: "u", Val: "255"}}); err != nil || kvs[0].Val != "255" {
		t.Error(kvs, err)
	}
}
