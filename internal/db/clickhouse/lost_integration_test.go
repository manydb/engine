package clickhouse

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A type is changed only when every value of the column is the same value afterwards. stays goes through the change and
// back to its text; each of lost, alone in the column next to it, is refused before anything is sent.
func TestTypeChangeKeepsEveryValue(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	const big = "toInt64(9007199254740993)"
	for _, c := range []struct {
		from, to    string
		stays, lost []string // expressions
	}{
		{"Int64", "Int32", []string{"-2147483648", "2147483647"}, []string{"5000000000", "-2147483649"}},
		{"Int64", "UInt64", []string{"0", "9223372036854775807"}, []string{"-1"}},
		{"UInt64", "Int64", []string{"9223372036854775807"}, []string{"18446744073709551615"}},
		{"Int32", "UInt32", []string{"7"}, []string{"-1"}},
		{"UInt8", "Int8", []string{"127"}, []string{"128"}},
		{"Int8", "UInt256", []string{"127"}, []string{"-1"}},
		{"Int32", "INT UNSIGNED", []string{"7"}, []string{"-1"}},
		{"Nullable(Int64)", "Nullable(UInt8)", []string{"NULL", "255"}, []string{"256"}},
		{"Nullable(Int64)", "UInt8", []string{"255"}, []string{"256", "NULL"}},
		{"Int64", "Bool", []string{"0", "1"}, []string{"5"}},
		{"Int64", "Float64", []string{"9007199254740992"}, []string{big}},
		{"Int64", "Float32", []string{"16777216"}, []string{"16777217"}},
		{"Int64", "Decimal(9, 2)", []string{"1200", "-9999999"}, []string{"30000000"}},
		{"Int64", "Date", []string{"19675"}, []string{"-1", "1700000000"}},
		{"Int64", "DateTime", []string{"1700000000"}, []string{"-1", "5000000000"}},
		{"Int64", "DateTime64(3)", []string{"1700000000", "-1"}, []string{"99999999999"}},
		{"Int64", "Enum8('a' = 1, 'b' = 2)", []string{"2"}, []string{"3", "257"}},
		{"Float64", "Int32", []string{"-5", "2147483647"}, []string{"1.5", "1e20", "nan"}},
		{"Float64", "Float32", []string{"0.1", "nan", "inf", "-0.5", "1e30"}, []string{"1e300", "3.141592653589793", "1e-60"}},
		{"Float32", "Float64", []string{"0.1", "nan"}, nil},
		{"Float64", "Decimal(18, 2)", []string{"12.5", "-3", "0"}, []string{"1.239", "0.29", "1e-7", "1e30"}},
		{"Decimal(18, 4)", "Decimal(18, 2)", []string{"12.5", "-0.01"}, []string{"1.2345", "-0.0001"}},
		{"Decimal(18, 2)", "Decimal(9, 2)", []string{"1234567.89"}, []string{"30000000.5"}},
		{"Decimal(18, 2)", "Decimal(18, 4)", []string{"12.5"}, []string{"1234567890123456"}},
		{"Decimal(18, 2)", "Int32", []string{"100", "-7"}, []string{"12.5", "3000000000"}},
		{"Decimal(38, 2)", "Float64", []string{"0.29", "123456.78"}, []string{"'123456789012345678.91'", "'1234567890123456789012.91'"}},
		{"Date32", "Date", []string{"'1970-01-01'", "'2149-06-06'"}, []string{"'1950-01-01'", "'2200-01-01'"}},
		{"Date32", "DateTime", []string{"'2106-02-06'"}, []string{"'1950-01-01'", "'2200-01-01'"}},
		{"Date", "DateTime('Asia/Tokyo')", []string{"'2024-05-01'"}, []string{"'2149-01-01'"}},
		{"Date32", "DateTime64(9)", []string{"'1950-01-01'"}, []string{"'2290-01-01'"}},
		{"Date", "UInt8", nil, []string{"'2024-01-01'"}},
		{"DateTime", "Date", []string{"'2024-01-01 00:00:00'"}, []string{"'2024-01-01 10:00:00'"}},
		{"DateTime", "DateTime64(3)", []string{"'2024-01-01 10:00:00'"}, nil},
		{"DateTime", "Int32", []string{"'2024-01-01 10:00:00'"}, []string{"'2100-01-01 00:00:00'"}},
		{"DateTime64(3)", "DateTime", []string{"'2024-01-01 10:00:00.000'"}, []string{"'2150-01-01 00:00:00'", "'1950-01-01 00:00:00'", "'2024-01-01 10:00:00.5'"}},
		{"DateTime64(3)", "Date", []string{"'2024-01-01 00:00:00.000'"}, []string{"'2150-01-01 00:00:00'", "'2024-01-01 00:00:00.5'"}},
		{"DateTime64(6)", "DateTime64(3)", []string{"'2024-01-01 10:00:00.123000'"}, []string{"'2024-01-01 10:00:00.123456'"}},
		{"DateTime64(3)", "DateTime64(9)", []string{"'1950-01-01 10:00:00.123'"}, []string{"'2290-01-01 00:00:00'"}},
		{"DateTime64(3)", "Int64", []string{"'2024-01-01 10:00:00'"}, []string{"'2024-01-01 10:00:00.5'"}},
		{"String", "UInt8", []string{"'255'", "'005'", "'+5'"}, []string{"'300'", "'-1'", "'abc'", "''"}},
		{"String", "Int64", []string{"'-5'"}, []string{"'99999999999999999999'"}},
		{"Nullable(String)", "Nullable(UInt8)", []string{"NULL", "'7'"}, []string{"'300'", "'abc'"}},
		{"String", "Decimal(18, 2)", []string{"'1.50'", "'007'", "'0.5'", "'-0.5'", "'0.000'"}, []string{"'1.239'", "'x'"}},
		{"String", "Float64", []string{"'1.10'", "'1e5'", "'0.0000001'", "'nan'", "'-7'"}, []string{"'1e400'", "'9007199254740993'"}},
		{"String", "Date", []string{"'2024-01-05'", "'20240105'", "'2024-1-5'", "'2024-01-05 00:00:00'"}, []string{"'2200-01-01'", "'2024-01-05 10:00:00'", "'1950-01-01'"}},
		{"String", "DateTime", []string{"'2024-01-05 10:00:00'", "'2024-01-05'", "'1700000000'"}, []string{"'2150-01-01 00:00:00'"}},
		{"String", "DateTime64(3)", []string{"'2024-01-05 10:00:00'", "'2024-01-05 10:00:00.12'"}, []string{"'2024-01-05 10:00:00.123456'"}},
		{"String", "Nullable(Date)", []string{"'2024-01-05'"}, []string{"'x'", "'2200-01-01'"}},
		{"String", "Nullable(UUID)", []string{"'61f0c404-5cb3-11e7-907b-a6006ad3dba0'"}, []string{"'x'"}},
		{"Array(String)", "Array(Nullable(Int32))", []string{"['7']"}, []string{"['7', 'x']"}},
		{"String", "Bool", []string{"'true'", "'0'"}, []string{"'2'"}},
		{"String", "UUID", []string{"'61f0c404-5cb3-11e7-907b-a6006ad3dba0'"}, []string{"'x'"}},
		{"String", "IPv4", []string{"'10.0.0.1'"}, []string{"'10.0.0.256'"}},
		{"String", "FixedString(3)", []string{"'abc'", "'a'"}, []string{"'abcd'"}},
		{"String", "Enum8('a' = 1)", []string{"'a'"}, []string{"'b'"}},
		{"String", "LowCardinality(String)", []string{"'a'", "''"}, nil},
		{"String", "Array(UInt8)", []string{"'[1, 2]'"}, []string{"'[300]'"}},
		{"LowCardinality(String)", "UInt8", []string{"'7'"}, []string{"'300'"}},
		{"LowCardinality(Nullable(String))", "Nullable(UInt8)", []string{"'7'", "NULL"}, []string{"'300'"}},
		{"LowCardinality(Nullable(String))", "LowCardinality(String)", []string{"'7'"}, []string{"NULL"}},
		{"FixedString(6)", "FixedString(3)", nil, []string{"'abcdef'"}},
		{"Enum8('new' = 1, 'paid' = 2)", "Enum8('new' = 1)", []string{"'new'"}, []string{"'paid'"}},
		{"Enum8('new' = 1, 'paid' = 2)", "Enum8('new', 'sent')", []string{"'new'"}, []string{"'paid'"}},
		{"Enum8('new' = 1, 'paid' = 2)", "Enum16('new' = 1, 'paid' = 2, 'it''s, x=9' = 900)", []string{"'new'", "'paid'"}, nil},
		{"Enum16('new' = 1, 'paid' = 900)", "UInt8", []string{"'new'"}, []string{"'paid'"}},
		{"Array(Int64)", "Array(UInt8)", []string{"[]", "[1, 255]"}, []string{"[1, 256]"}},
		{"Array(Nullable(Int64))", "Array(Nullable(UInt8))", []string{"[1, NULL]"}, []string{"[NULL, 256]"}},
		{"Array(Array(Int64))", "Array(Array(UInt8))", []string{"[[1], []]"}, []string{"[[1], [2, 256]]"}},
		{"Map(String, Int64)", "Map(String, UInt8)", []string{"map('a', 1)"}, []string{"map('a', 1, 'b', 256)"}},
		{"Tuple(a Int64, b String)", "Tuple(a UInt8, b String)", []string{"(1, 'x')"}, []string{"(256, 'x')"}},
		{"Tuple(a Int64, b Int64)", "Tuple(a Int64, c Int64)", nil, []string{"(1, 2)"}},
		{"IPv4", "UInt32", []string{"'10.0.0.1'"}, nil},
		{"IPv4", "UInt8", nil, []string{"'10.0.0.1'"}},
		{"UInt64", "IPv4", []string{"1"}, []string{"4294967297"}},
		{"IPv6", "IPv4", []string{"'::ffff:10.0.0.1'"}, []string{"'2001:db8::1'"}},
		{"UUID", "String", []string{"'61f0c404-5cb3-11e7-907b-a6006ad3dba0'"}, nil},
		{"Float64", "String", []string{"0.1", "1e300"}, nil},
	} {
		name := c.from + " to " + c.to
		try := func(values []string) (before string, st []db.Statement, err error, after string) {
			n := tmpTable(t, s, "id UInt32, c "+c.from)
			for _, v := range values {
				if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, "+v, 0); err != nil {
					t.Fatalf("%s: %s: %v", name, v, err)
				}
			}
			was := shape(t, s, n)
			st, err = change(t, s, n, func(cols []db.Column) {
				cols[1].Type, cols[1].Nullable = c.to, strings.HasPrefix(c.to, "Nullable(")
			})
			if err != nil && shape(t, s, n) != was {
				t.Errorf("%s: refused, but the table changed", name)
			}
			readAll(t, s, n, len(values))
			return was, st, err, n
		}
		if len(c.stays) > 0 {
			if _, _, err, _ := try(c.stays); err != nil {
				t.Errorf("%s: refused: %v", name, err)
			}
		}
		for _, v := range c.lost {
			_, st, err, _ := try([]string{v})
			if err == nil || !strings.Contains(err.Error(), "nothing was changed") || db.MayBePartial(s, st, err) {
				t.Errorf("%s: %s: %v", name, v, err)
			} else {
				t.Logf("%s: %v", name, err)
			}
		}
	}
}

func TestLostValuesAreCountedAndNamed(t *testing.T) {
	s := open(t)
	n := tmpTable(t, s, "id UInt32, n Int64, e Enum8('new' = 1, 'paid' = 2), s String")
	if _, err := s.Exec(context.Background(), "INSERT INTO "+n+" VALUES (1, 5000000000, 'paid', 'hush'), (2, 5000000001, 'new', '1'), (3, 7, 'new', '2')", 0); err != nil {
		t.Fatal(err)
	}
	for typ, c := range map[int]struct{ to, want string }{
		1: {"Int32", "2 rows hold a value that Int32 cannot hold, such as 5000000000, which would become 705032704"},
		2: {"Enum8('new' = 1)", "1 row holds a value that Enum8('new' = 1) cannot hold, such as paid ("},
		3: {"Nullable(Int32)", "1 row holds a value that Nullable(Int32) cannot hold, such as hush, which would become NULL"},
	} {
		if _, err := change(t, s, n, func(cols []db.Column) {
			cols[typ].Type, cols[typ].Nullable = c.to, strings.HasPrefix(c.to, "Nullable(")
		}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v", err)
		}
	}
	// a masked column: no value of it, neither ours nor the server's
	for col, typ := range map[string]string{"n": "Int32", "e": "Enum8('new' = 1)", "s": "Int32"} {
		err := s.(*session).convertible(context.Background(), &db.Conversion{Ref: db.ObjRef{Name: n}, Column: col, Type: typ, Hide: true})
		if err == nil || strings.Contains(err.Error(), "5000000000") || strings.Contains(err.Error(), "705032704") || strings.Contains(err.Error(), "paid") || strings.Contains(err.Error(), "hush") {
			t.Errorf("%s: %v", col, err)
		}
	}
	// the damage of an older version can be repaired: the member comes back
	if _, err := s.Exec(context.Background(), "ALTER TABLE "+n+" MODIFY COLUMN e Enum8('new' = 1)", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := change(t, s, n, func(cols []db.Column) { cols[2].Type = "Enum8('new' = 1, 'paid' = 2)" }); err != nil {
		t.Errorf("repair: %v", err)
	}
	readAll(t, s, n, 3)
}
