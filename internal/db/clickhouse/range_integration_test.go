package clickhouse

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

// The ends of each range reach the table as they were typed, and what lies beyond is refused before it is sent.
func TestSavedValuesAreNotChanged(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for typ, c := range map[string]struct{ first, last, below, above string }{
		"UInt8": {"0", "255", "-1", "300"}, "Int8": {"-128", "127", "-129", "128"}, "UInt16": {"0", "65535", "-1", "70000"}, "Int16": {"-32768", "32767", "-32769", "32768"},
		"UInt32": {"0", "4294967295", "-1", "4294967296"}, "Int32": {"-2147483648", "2147483647", "-2147483649", "3000000000"},
		"UInt64": {"0", "18446744073709551615", "-1", "18446744073709551616"}, "Int64": {"-9223372036854775808", "9223372036854775807", "-9223372036854775809", "9223372036854775808"},
		"UInt128":       {"0", "340282366920938463463374607431768211455", "-1", "340282366920938463463374607431768211456"},
		"Int256":        {"-57896044618658097711785492504343953926634992332820282019728792003956564819968", "0", "-57896044618658097711785492504343953926634992332820282019728792003956564819969", "57896044618658097711785492504343953926634992332820282019728792003956564819968"},
		"Decimal(9, 2)": {"-9999999.99", "9999999.99", "-10000000", "10000000"}, "Nullable(UInt8)": {"0", "255", "-1", "256"},
		"Date": {"1970-01-01", "2149-06-06", "1969-12-31", "2200-01-01"}, "Date32": {"1900-01-01", "2299-12-31", "1800-01-01", "2300-01-01"},
		"DateTime('UTC')":        {"1970-01-01 00:00:00", "2106-02-07 06:28:15", "1969-12-31 23:59:59", "2200-01-01 00:00:00"},
		"DateTime('Asia/Tokyo')": {"1970-01-01 09:00:00", "2106-02-07 15:28:15", "1970-01-01 08:59:59", "2106-02-07 15:28:16"},
		"DateTime64(3, 'UTC')":   {"1900-01-01 00:00:00.000", "2299-12-31 23:59:59.999", "1800-01-01 00:00:00", "2300-01-01 00:00:00"},
		"DateTime64(9, 'UTC')":   {"1900-01-01 00:00:00.000000000", "2262-04-11 23:47:16.000000000", "1899-12-31 00:00:00", "2262-04-11 23:47:17"},
		"Array(UInt8)":           {"[0]", "[255]", "[-1]", "[256]"},
		"Map(String, UInt8)":     {`{"k":0}`, `{"k":255}`, `{"k":-1}`, `{"k":256}`},
	} {
		n := tmpTable(t, s, "id UInt32, c "+typ)
		ref := db.ObjRef{Name: n, Kind: db.KindTable}
		insert := func(id, v string) error {
			st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: id}, {Col: "c", Val: v}}}})
			if err != nil {
				return err
			}
			return s.Apply(ctx, st)
		}
		for id, v := range map[string]string{"1": c.first, "2": c.last} {
			if err := insert(id, v); err != nil {
				t.Errorf("%s: %s: %v", typ, v, err)
			}
		}
		for _, v := range []string{c.below, c.above} {
			if err := insert("3", v); err == nil || !strings.Contains(err.Error(), "column \"c\": ") || !strings.Contains(err.Error(), "out of range") {
				t.Errorf("%s: %s: %v", typ, v, err)
			}
		}
		res, err := s.Exec(ctx, "SELECT toString(c) FROM "+n+" ORDER BY id", 0)
		if err != nil || len(res.Rows) != 2 || strings.ReplaceAll(str(res.Rows[0][0]), "'", `"`) != c.first || strings.ReplaceAll(str(res.Rows[1][0]), "'", `"`) != c.last {
			t.Errorf("%s: stored %v, want %s and %s (%v)", typ, res, c.first, c.last, err)
		}
	}
}

func TestEditOutOfRangeIsRefused(t *testing.T) {
	s := open(t)
	n := tmpTable(t, s, "id UInt32, u8 UInt8, d Date")
	if _, err := s.Exec(context.Background(), "INSERT INTO "+n+" VALUES (1, 1, '2020-01-01')", 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Name: n, Kind: db.KindTable}
	res, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	var key []db.KeyVal
	for i, c := range res.Columns {
		key = append(key, db.KeyVal{Col: c.Name, Val: res.Rows[0][i]})
	}
	for col, v := range map[string]string{"u8": "300", "d": "2200-01-01"} {
		_, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: col, Val: v}}}})
		if err == nil || !strings.Contains(err.Error(), "column \""+col+"\": "+v+" is out of range") {
			t.Errorf("%s = %s: %v", col, v, err)
		}
	}
}
