package mongo

import (
	"context"
	"crypto/tls"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestCell(t *testing.T) {
	oid := bson.NewObjectID()
	tm := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		in, want any
	}{
		{nil, nil}, {int32(3), int64(3)}, {int64(4), int64(4)}, {2.5, 2.5}, {"s", "s"}, {true, true},
		{oid, oid.Hex()}, {bson.NewDateTimeFromTime(tm), tm},
		{bson.D{{Key: "a", Value: int32(1)}}, `{"a":1}`},
		{bson.A{int32(1), "x"}, `[1,"x"]`},
	}
	for _, c := range cases {
		got := cell(c.in)
		if gt, ok := got.(time.Time); ok {
			got = gt.UTC()
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("cell(%#v) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

func TestJSLit(t *testing.T) {
	oid, _ := bson.ObjectIDFromHex("5f0000000000000000000001")
	d := bson.D{{Key: "_id", Value: oid}, {Key: "n", Value: 5.0}, {Key: "m", Value: int64(7)}, {Key: "s", Value: `a"b<`}, {Key: "arr", Value: bson.A{int32(1), nil}}, {Key: "x", Value: rawJS("new Date()")}}
	want := `{"_id": {"$oid":"5f0000000000000000000001"}, "n": {"$numberDouble": "5.0"}, "m": {"$numberLong": "7"}, "s": "a\"b<", "arr": [1, null], "x": new Date()}`
	if got := jsLit(d); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestCoerceSet(t *testing.T) {
	oid, _ := bson.ObjectIDFromHex("5f0000000000000000000001")
	cases := []struct {
		v    any
		typ  string
		want any
		bad  bool
	}{
		{"5", "int32", int32(5), false},
		{"5", "int64", int64(5), false},
		{"1.5", "double", 1.5, false},
		{"true", "bool", true, false},
		{"abc", "int32", nil, true},
		{"5f0000000000000000000001", "objectId", oid, false},
		{"7", "string", "7", false},
		{"7", "mixed", int32(7), false},
		{"hello", "mixed", "hello", false},
		{"null", "", nil, false},
		{`{"a":1}`, "object", bson.D{{Key: "a", Value: int32(1)}}, false},
		{db.Null, "string", nil, false},
		{db.Empty, "int32", "", false},
		{nil, "string", nil, false},
		{"12345678901234567890.123456789", "decimal", mustDec("12345678901234567890.123456789"), false},
		{"x", "decimal", nil, true},
		{`\x0102ff`, "binData", bson.Binary{Data: []byte{1, 2, 0xff}}, false},
		{[]byte{7}, "binData", bson.Binary{Data: []byte{7}}, false},
		{[]byte{0xff}, "", bson.Binary{Data: []byte{0xff}}, false},
		{[]byte{}, "null", bson.Binary{Data: []byte{}}, false},
		{[]byte("ab"), "string", "ab", false},
		{[]byte{0xff}, "string", bson.Binary{Data: []byte{0xff}}, false},
		{[]byte("0123456789abcdef"), "uuid", bson.Binary{Subtype: 4, Data: []byte("0123456789abcdef")}, false},
		{"zz", "binData", nil, true},
	}
	for _, c := range cases {
		got, err := coerceSet(c.v, c.typ, "f")
		if (err != nil) != c.bad || !reflect.DeepEqual(got, c.want) {
			t.Errorf("coerceSet(%#v,%s) = %#v, %v; want %#v bad=%v", c.v, c.typ, got, err, c.want, c.bad)
		}
	}
	d, err := coerceSet("2024-01-02 03:04:05", "date", "f")
	if err != nil || d.(bson.DateTime).Time().UTC().Format(time.RFC3339) != "2024-01-02T03:04:05Z" {
		t.Errorf("date: %v %v", d, err)
	}
	if v, _ := coerceSet(db.Expr("NOW()"), "date", "f"); v != rawJS("new Date()") {
		t.Errorf("NOW(): %v", v)
	}
}

// W-P1-03: on a server east of UTC the grid text of a date, edited back, must keep the same instant.
// The document text of a result reads back as the same document: an int64 of 5 was written as 5, which is an int32.
func TestDocumentTextKeepsTypes(t *testing.T) {
	doc := bson.D{{Key: "l", Value: int64(5)}, {Key: "i", Value: int32(5)}, {Key: "d", Value: 5.0}, {Key: "in", Value: bson.D{{Key: "a", Value: bson.A{int64(7), int32(7), "7"}}}}, {Key: "big", Value: int64(1) << 60}}
	var got bson.D
	if text := render([]bson.D{doc}, nil, nil).Docs[0]; bson.UnmarshalExtJSON([]byte(text), false, &got) != nil || !reflect.DeepEqual(got, doc) {
		t.Errorf("%s reads back as %#v", text, got)
	}
	if v, err := coerceSet(db.JSONValue(`{"$numberLong":"5"}`), "int32", "f"); err != nil || v != int64(5) {
		t.Errorf("imported long = %#v, %v", v, err)
	}
}

func TestImportedJSONValues(t *testing.T) {
	oid, _ := bson.ObjectIDFromHex("507f1f77bcf86cd799439011")
	for _, c := range []struct {
		in, typ string
		want    any
	}{{`"123"`, "", "123"}, {`"true"`, "mixed", "true"}, {`5`, "string", int32(5)}, {`5`, "double", 5.0}, {`5`, "int64", int64(5)}, {`5.5`, "int32", 5.5},
		{`{"$oid":"507f1f77bcf86cd799439011"}`, "", oid}, {`"507f1f77bcf86cd799439011"`, "objectId", oid}, {`"507f1f77bcf86cd799439011"`, "", "507f1f77bcf86cd799439011"},
		{`"2020-01-02"`, "date", bson.NewDateTimeFromTime(time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC))}, {`{"b":1,"a":"2"}`, "object", bson.D{{Key: "b", Value: int32(1)}, {Key: "a", Value: "2"}}}} {
		if got, err := coerceSet(db.JSONValue(c.in), c.typ, "f"); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s in a %q field = %#v, %v; want %#v", c.in, c.typ, got, err, c.want)
		}
	}
}

func TestDateRoundTripNoShift(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("IST", 5*3600+1800)
	defer func() { time.Local = saved }()
	d, err := coerceSet("2024-01-02 03:04:05", "date", "f")
	if err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(cell(d)); got != "2024-01-02 03:04:05" {
		t.Errorf("grid shows %q, want the UTC text the JSON view shows", got)
	}
	if d2, _ := coerceSet(db.FormatValue(cell(d)), "date", "f"); d2 != d {
		t.Errorf("round trip shifted %v -> %v", d, d2)
	}
}

func mustDec(s string) bson.Decimal128 {
	d, err := bson.ParseDecimal128(s)
	if err != nil {
		panic(err)
	}
	return d
}

func TestLikeRegex(t *testing.T) {
	cases := map[string]string{"a%": `^a.*$`, "_x": `^.x$`, `100\%`: `^100%$`, "a.b": `^a\.b$`}
	for in, want := range cases {
		if got := likeRegex(in); got != want {
			t.Errorf("likeRegex(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildFilter(t *testing.T) {
	ci := &colInfo{names: []string{"_id", "name", "age"}, types: map[string]string{"_id": "int32", "name": "string", "age": "int32", "m": "mixed", "tags": "array"}}
	raw := func(s string) (bson.D, error) { return bson.D{{Key: "raw", Value: s}}, nil }
	f := func(col, op, val string) db.Filter { return db.Filter{Column: col, Op: op, Value: val, Enabled: true} }
	cases := []struct {
		name string
		fs   db.FilterSet
		want bson.D
	}{
		{"none", db.FilterSet{}, bson.D{}},
		{"eq coerced", db.FilterSet{Filters: []db.Filter{f("age", "=", "5")}}, bson.D{{Key: "age", Value: bson.D{{Key: "$eq", Value: int32(5)}}}}},
		{"eq bad stays string", db.FilterSet{Filters: []db.Filter{f("age", "=", "x")}}, bson.D{{Key: "age", Value: bson.D{{Key: "$eq", Value: "x"}}}}},
		{"mixed eq", db.FilterSet{Filters: []db.Filter{f("m", "=", "5")}}, bson.D{{Key: "m", Value: bson.D{{Key: "$in", Value: bson.A{int64(5), "5"}}}}}},
		{"in", db.FilterSet{Filters: []db.Filter{f("age", "IN", "1, '2'")}}, bson.D{{Key: "age", Value: bson.D{{Key: "$in", Value: bson.A{int32(1), int32(2)}}}}}},
		{"null", db.FilterSet{Filters: []db.Filter{f("name", "IS NULL", "")}}, bson.D{{Key: "name", Value: nil}}},
		{"between", db.FilterSet{Filters: []db.Filter{f("age", "BETWEEN", "1 AND 3")}}, bson.D{{Key: "age", Value: bson.D{{Key: "$gte", Value: int32(1)}, {Key: "$lte", Value: int32(3)}}}}},
		{"contains", db.FilterSet{Filters: []db.Filter{f("name", "Contains", "a.b")}}, bson.D{{Key: "name", Value: bson.Regex{Pattern: `a\.b`, Options: "i"}}}},
		{"array eq", db.FilterSet{Filters: []db.Filter{f("tags", "=", "007"), f("tags", "=", "5")}}, bson.D{{Key: "$and", Value: bson.A{
			bson.D{{Key: "tags", Value: bson.D{{Key: "$eq", Value: "007"}}}}, bson.D{{Key: "tags", Value: bson.D{{Key: "$in", Value: bson.A{int32(5), "5"}}}}}}}}},
		{"raw", db.FilterSet{Filters: []db.Filter{f(db.RawColumn, "", "x")}}, bson.D{{Key: "raw", Value: "x"}}},
		{"or", db.FilterSet{Or: true, Filters: []db.Filter{f("age", "=", "1"), f("age", "=", "2")}}, bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "age", Value: bson.D{{Key: "$eq", Value: int32(1)}}}}, bson.D{{Key: "age", Value: bson.D{{Key: "$eq", Value: int32(2)}}}}}}}},
		{"any", db.FilterSet{Filters: []db.Filter{f(db.AnyColumn, "=", "1")}}, bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "_id", Value: bson.D{{Key: "$eq", Value: int32(1)}}}},
			bson.D{{Key: "name", Value: bson.D{{Key: "$eq", Value: "1"}}}},
			bson.D{{Key: "age", Value: bson.D{{Key: "$eq", Value: int32(1)}}}}, anywhere(f(db.AnyColumn, "=", "1"))}}}},
		{"any negated", db.FilterSet{Filters: []db.Filter{f(db.AnyColumn, "<>", "1")}}, bson.D{{Key: "$and", Value: bson.A{
			bson.D{{Key: "_id", Value: bson.D{{Key: "$ne", Value: int32(1)}}}},
			bson.D{{Key: "name", Value: bson.D{{Key: "$ne", Value: "1"}}}},
			bson.D{{Key: "age", Value: bson.D{{Key: "$ne", Value: int32(1)}}}}, bson.D{{Key: "$nor", Value: bson.A{anywhere(f(db.AnyColumn, "<>", "1"))}}}}}}},
	}
	for _, c := range cases {
		got, err := buildFilter(c.fs, ci, raw)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v err %v\nwant %#v", c.name, got, err, c.want)
		}
	}
	if _, err := buildFilter(db.FilterSet{Filters: []db.Filter{f("a", "BETWEEN", "1")}}, ci, raw); err == nil {
		t.Error("BETWEEN without AND must fail")
	}
}

func TestSortedByIndex(t *testing.T) {
	spec := func(extra bson.D, key ...bson.E) bson.D {
		return append(bson.D{{Key: "key", Value: bson.D(key)}}, extra...)
	}
	k := func(n string, dir any) bson.E { return bson.E{Key: n, Value: dir} }
	up, down := int32(1), int32(-1)
	for _, c := range []struct {
		name string
		spec bson.D
		sort bson.D
		want bool
	}{
		{"same", spec(nil, k("a", up)), bson.D{k("a", up)}, true}, {"reverse", spec(nil, k("a", up)), bson.D{k("a", down)}, true}, {"double in the key", spec(nil, k("a", 1.0)), bson.D{k("a", up)}, true},
		{"prefix", spec(nil, k("a", up), k("b", up)), bson.D{k("a", up)}, true}, {"second field", spec(nil, k("a", up), k("b", up)), bson.D{k("b", up)}, false},
		{"both reversed", spec(nil, k("a", up), k("b", down)), bson.D{k("a", down), k("b", up)}, true}, {"one reversed", spec(nil, k("a", up), k("b", up)), bson.D{k("a", up), k("b", down)}, false},
		{"text", spec(nil, k("a", "text")), bson.D{k("a", up)}, false}, {"partial", spec(bson.D{k("partialFilterExpression", bson.D{})}, k("a", up)), bson.D{k("a", up)}, false},
		{"sparse", spec(bson.D{k("sparse", true)}, k("a", up)), bson.D{k("a", up)}, false}, {"hidden", spec(bson.D{k("hidden", true)}, k("a", up)), bson.D{k("a", up)}, false},
	} {
		if got := sortedByIndex([]bson.D{c.spec}, c.sort); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTLSConfig(t *testing.T) {
	for _, m := range []string{"", "disable", "prefer"} {
		if c, err := tlsConfig(config.Connection{SSLMode: m}); c != nil || err != nil {
			t.Errorf("%q: %v %v", m, c, err)
		}
	}
	c, err := tlsConfig(config.Connection{SSLMode: "require", Host: "h"})
	if err != nil || !c.InsecureSkipVerify || c.ServerName != "h" {
		t.Errorf("require: %+v %v", c, err)
	}
	c, _ = tlsConfig(config.Connection{SSLMode: "verify-full"})
	if c.InsecureSkipVerify || c.MinVersion != tls.VersionTLS12 {
		t.Errorf("verify-full: %+v", c)
	}
	c, _ = tlsConfig(config.Connection{SSLMode: "verify-ca"})
	if !c.InsecureSkipVerify || c.VerifyConnection == nil {
		t.Errorf("verify-ca: %+v", c)
	}
	if _, err := tlsConfig(config.Connection{SSLMode: "bogus"}); err == nil {
		t.Error("bogus mode must fail")
	}
	if _, err := tlsConfig(config.Connection{SSLMode: "require", SSLCA: "/nonexistent"}); err == nil {
		t.Error("missing CA must fail")
	}
}

func TestShellValues(t *testing.T) {
	s := &session{cur: "x"}
	sh, err := s.newShell(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	f, err := sh.eval(`[ObjectId('5f0000000000000000000001'), ISODate('2024-01-02T03:04:05Z'), NumberLong(5), NumberInt(6), /ab/i, {a: [1, 2.5]}]`)
	if err != nil {
		t.Fatal(err)
	}
	arr := f.V.(bson.A)
	if _, ok := arr[0].(bson.ObjectID); !ok {
		t.Errorf("objectid: %#v", arr[0])
	}
	if dt, ok := arr[1].(bson.DateTime); !ok || dt.Time().UTC().Year() != 2024 {
		t.Errorf("date: %#v", arr[1])
	}
	if arr[2] != int64(5) || arr[3] != int32(6) {
		t.Errorf("numbers: %#v %#v", arr[2], arr[3])
	}
	if r, ok := arr[4].(bson.Regex); !ok || r.Pattern != "ab" || r.Options != "i" {
		t.Errorf("regex: %#v", arr[4])
	}
	if f, err := sh.eval(`[UUID(), new UUID(), UUID("01234567-89ab-4cde-8f01-23456789abcd")]`); err != nil {
		t.Errorf("uuid: %v", err)
	} else {
		var got []string
		for _, v := range f.V.(bson.A) {
			if b, ok := v.(bson.Binary); !ok || !isUUID(b) || b.Data[6]>>4 != 4 || b.Data[8]>>6 != 2 {
				t.Errorf("uuid: %#v", v)
			} else {
				got = append(got, uuidText(b.Data))
			}
		}
		if len(got) != 3 || got[0] == got[1] || got[2] != "01234567-89ab-4cde-8f01-23456789abcd" {
			t.Errorf("uuids: %q", got)
		}
	}
	// replacing the shim's globals must not redirect it or crash the process (P1-45)
	if f, err := sh.eval(`__finish = null; __print = null; delete __op; print("hi"); 7`); err != nil || f.V != int32(7) || len(sh.out) != 1 || sh.out[0] != "hi" {
		t.Errorf("replaced globals: %+v %v %v", f, err, sh.out)
	}
	for _, js := range []string{`function f() { f() } f()`, `function f() { [1].forEach(f) } f()`, `var o = {toString: function () { return "" + o }}; "" + o`} { // without a limit they fill the memory
		if _, err := sh.eval(js); err == nil || !strings.Contains(err.Error(), "call itself") {
			t.Errorf("%s: %v", js, err)
		}
	}
	if f, err := sh.eval(`(function f(n) { return n ? f(n - 1) + 1 : 0 })(5000)`); err != nil || f.V != int32(5000) {
		t.Errorf("recursion with an end: %+v, %v", f, err)
	}
	if _, err := sh.eval("db" + strings.Repeat("()", 2_000_000)); err == nil || !strings.Contains(err.Error(), "too deep") {
		t.Errorf("a chain of calls: %v", err)
	}
	if _, err := sh.eval(`db.`); err == nil {
		t.Error("syntax error expected")
	}
	if _, err := sh.eval(`foo.bar`); err == nil {
		t.Error("reference error expected")
	}
}

func TestShellEvalRecovers(t *testing.T) {
	sh, err := (&session{cur: "x"}).newShell(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	sh.fin = nil // a nil callable panics when called
	if _, err := sh.eval(`1`); err == nil {
		t.Error("panic must become an error")
	}
}

func TestParseDoc(t *testing.T) {
	d, err := rawFilter(`{status: 'paid', _id: ObjectId('507f1f77bcf86cd799439011'), d: ISODate('2024-01-01'), n: -NumberLong(5), ` +
		`b: BinData(0, "AAE="), ts: Timestamp(1, 2), lo: MinKey(), hi: MaxKey(), nd: new Date('2024-01-01'), dec: NumberDecimal("1.5"), r: /x/i, a: [1, , null]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"status": "string", "_id": "objectId", "d": "date", "b": "binData", "ts": "timestamp", "nd": "date", "dec": "decimal", "a": "array"}
	for _, e := range d {
		if w, ok := want[e.Key]; ok && typeName(e.Value) != w {
			t.Errorf("%s: %T, want %s", e.Key, e.Value, w)
		}
	}
	if _, ok := d[len(d)-2].Value.(bson.Regex); !ok || len(d) != 12 {
		t.Errorf("doc %#v", d)
	}
	d, err = rawFilter(`{a: NaN, b: {$gt: -Infinity}, c: -0, d: 0}`)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := d[0].Value.(float64); !ok || !math.IsNaN(n) {
		t.Errorf("NaN became %#v", d[0].Value)
	}
	if n, _ := lookup(d, "b.$gt"); n != math.Inf(-1) {
		t.Errorf("-Infinity became %#v", n)
	}
	if n, ok := d[2].Value.(float64); !ok || !math.Signbit(n) || d[3].Value != int32(0) {
		t.Errorf("-0 and 0 became %#v and %#v", d[2].Value, d[3].Value)
	}
	if d, err = rawFilter(`{a: UUID(), b: ObjectId()}`); err != nil || typeName(d[0].Value) != "uuid" || typeName(d[1].Value) != "objectId" {
		t.Errorf("new ids: %v %v", d, err)
	}
	if _, err := rawFilter(`{a: ISODate('x')}`); err == nil {
		t.Error("an invalid date became null")
	}
	bad := []string{"{a: db.manydb_test_x.drop()}", "db.dropDatabase`x`", "new db.c.drop", "{a: (function(){return 1})()}", `{$where: "1"}`,
		`{"$where": "1"}`, `{a: {$expr: {$function: {body: "1", args: [], lang: "js"}}}}`, "{a: `x`}", "{a: db.x}", "{a: x = 1}", "{a: (1, 2)}",
		"{a: () => 1}", "{a: x++}", "{[k]: 1}", "{a}", "{...o}", "{get a() { return 1 }}", "{a: ObjectId.constructor('x')()}", "{a: 1}); db.c.drop(", "[1]"}
	for _, b := range bad {
		if d, err := rawFilter(b); err == nil {
			t.Errorf("%s: accepted as %v", b, d)
		}
	}
	d, err = rawFilter("{name: \"wait for it\", 'function': /while/, t: 'a => `b`', e: \"\\u00e9\"}")
	if err != nil || d[0].Value != "wait for it" || d[1].Key != "function" || d[2].Value != "a => `b`" || d[3].Value != "é" {
		t.Errorf("words of a script inside values: %v %v", d, err)
	}
}

func TestIndexOf(t *testing.T) {
	if _, ok := indexOf(bson.D{{Key: "name", Value: "x"}}); ok {
		t.Error("spec without key must be skipped")
	}
	if _, ok := indexOf(bson.D{{Key: "name", Value: "x"}, {Key: "key", Value: "bad"}}); ok {
		t.Error("spec with a non-document key must be skipped")
	}
	ix, ok := indexOf(bson.D{{Key: "name", Value: "t"}, {Key: "key", Value: bson.D{{Key: "a", Value: "hashed"}}}, {Key: "unique", Value: true}})
	if !ok || ix.Algorithm != "hashed" || !ix.Unique || ix.Columns[0] != "a" {
		t.Errorf("index %+v", ix)
	}
}

func TestShellInterrupt(t *testing.T) {
	s := &session{cur: "x"}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	sh, _ := s.newShell(ctx)
	defer sh.Close()
	start := time.Now()
	if _, err := sh.eval(`while(true){}`); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("expected interrupt, got %v after %v", err, time.Since(start))
	}
}

func TestPlan(t *testing.T) {
	s := &session{cur: "d", cache: map[string]*colInfo{"d.customers": {types: map[string]string{"_id": "int32", "n": "double", "name": "string", "when": "date"}}}}
	ref := db.ObjRef{Name: "customers"}
	st, err := s.Plan([]db.Change{
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: "1"}}, Set: []db.KeyVal{{Col: "name", Val: "x"}, {Col: "n", Val: "5"}, {Col: "when", Val: "2024-01-02T03:04:05Z"}, {Col: "gone", Val: db.Default}, {Col: "e", Val: db.Empty}}},
		{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: "2"}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "_id", Val: "9"}, {Col: "name", Val: db.Null}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`db.customers.updateOne({"_id": 1}, {"$set": {"name": "x", "n": {"$numberDouble": "5.0"}, "when": {"$date":"2024-01-02T03:04:05Z"}, "e": ""}, "$unset": {"gone": ""}})`,
		`db.customers.deleteOne({"_id": 2})`,
		`db.customers.insertOne({"_id": 9, "name": null})`,
	}
	for i, w := range want {
		if st[i].Text != w || st[i].Display != w {
			t.Errorf("stmt %d:\n got %s\nwant %s", i, st[i].Text, w)
		}
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: "1"}}, Set: []db.KeyVal{{Col: "_id", Val: "2"}}}}); err == nil {
		t.Error("another _id must fail before anything is sent")
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref}}); err == nil {
		t.Error("delete without key must fail")
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: "1"}}, Set: []db.KeyVal{{Col: "n", Val: "zz"}}}}); err == nil {
		t.Error("bad double must fail")
	}
}

// #1042: a collection without documents says nothing about its _ids, and one that was never looked at neither.
func TestFirstID(t *testing.T) {
	ids := map[any]string{"SKU-1": `"SKU-1"`, "5": "5", `"5"`: `"5"`, "65f0c0ffee65f0c0ffee65f0": `{"$oid":"65f0c0ffee65f0c0ffee65f0"}`, `"65f0c0ffee65f0c0ffee65f0"`: `"65f0c0ffee65f0c0ffee65f0"`,
		db.JSONValue(`"65f0c0ffee65f0c0ffee65f0"`): `"65f0c0ffee65f0c0ffee65f0"`}
	for v, want := range ids {
		for _, cache := range []map[string]*colInfo{{}, {"d.c": {types: map[string]string{"_id": "objectId"}, empty: true}}} {
			st, err := (&session{cur: "d", cache: cache}).Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "c"}, Set: []db.KeyVal{{Col: "_id", Val: v}}}})
			if err != nil || st[0].Text != `db.c.insertOne({"_id": `+want+`})` {
				t.Errorf("%v: %v %v, want %s", v, st, err, want)
			}
		}
	}
	s := &session{cur: "d", cache: map[string]*colInfo{"d.c": {types: map[string]string{"_id": "objectId"}}}}
	if _, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "c"}, Set: []db.KeyVal{{Col: "_id", Val: "SKU-1"}}}}); err == nil {
		t.Error("a text among ObjectIds is not refused")
	}
}

// #1038: a text that is not UTF-8 makes the collection unreadable for other programs.
func TestTextThatIsNotUTF8IsRefused(t *testing.T) {
	for _, set := range []db.KeyVal{{Col: "a", Val: "x\xff"}, {Col: "a\xff", Val: "x"}, {Col: "a", Val: db.JSONValue("{\"b\":[\"\xff\"]}")}, {Col: "a", Val: db.DocValue("\"\xff\"")}} {
		st, err := (&session{}).Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "c"}, Set: []db.KeyVal{set}}})
		if err == nil {
			for _, e := range st[0].Args[1].(planned).args[0].(bson.D) {
				if s, bad := notText(bson.D{e}); bad {
					t.Errorf("%q: sent %q", set, s)
				}
			}
		} else if !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("%q: %v", set, err)
		}
	}
	if _, err := (&session{}).Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "c"}, Set: []db.KeyVal{{Col: "a", Val: "x\xff"}}}}); err == nil {
		t.Error("not refused")
	}
}

func TestPlanAdmin(t *testing.T) {
	s := &session{}
	ref := db.ObjRef{Name: "my coll"}
	cases := []struct {
		op   db.AdminOp
		opts map[string]string
		want string
	}{
		{db.OpDropObject, nil, `db.getCollection("my coll").drop()`},
		{db.OpTruncate, nil, `db.getCollection("my coll").deleteMany({})`},
		{db.OpClone, map[string]string{"new_name": "c2", "with_data": "true"}, `db.getCollection("my coll").aggregate([{"$match": {}}, {"$out": "c2"}])`},
		{db.OpClone, map[string]string{"new_name": "c2"}, `db.createCollection("c2")`},
		{db.OpRenameObject, map[string]string{"new_name": "c2"}, `db.getCollection("my coll").renameCollection("c2")`},
		{db.OpDropDatabase, nil, `db.getSiblingDB("my coll").dropDatabase()`},
		{db.OpCreateDatabase, map[string]string{"collection": "c"}, `db.getSiblingDB("my coll").createCollection("c")`},
	}
	for _, c := range cases {
		st, err := s.PlanAdmin(c.op, ref, c.opts)
		if err != nil || st[0].Text != c.want {
			t.Errorf("%s: %v %v, want %s", c.op, st, err, c.want)
		}
	}
	if _, err := s.PlanAdmin(db.OpCreateDatabase, ref, nil); err == nil {
		t.Error("create_database without collection must fail")
	}
	if _, err := s.PlanAdmin(db.OpRenameDatabase, ref, map[string]string{"new_name": "x"}); err == nil {
		t.Error("rename_database must fail")
	}
	if _, err := s.PlanTable(nil, &db.TableDef{}); err == nil {
		t.Error("PlanTable must fail")
	}
}

func TestRenderTypes(t *testing.T) {
	docs := []bson.D{
		{{Key: "a", Value: int32(1)}, {Key: "_id", Value: int32(1)}, {Key: "m", Value: "s"}, {Key: "n", Value: nil}},
		{{Key: "_id", Value: int32(2)}, {Key: "m", Value: int32(2)}, {Key: "n", Value: "x"}},
	}
	r := render(docs, nil, nil)
	got := map[string]string{}
	for _, c := range r.Columns {
		got[c.Name] = c.Type
	}
	if r.Columns[0].Name != "_id" || got["m"] != "mixed" || got["n"] != "string" || got["a"] != "int32" || len(r.Docs) != 2 {
		t.Errorf("%+v %+v", r.Columns, got)
	}
}

func TestProjectColumns(t *testing.T) {
	r := project(render([]bson.D{{{Key: "_id", Value: 1}, {Key: "a", Value: "x"}, {Key: "b", Value: "y"}}}, nil, nil), []string{"b"})
	if len(r.Columns) != 1 || r.Columns[0].Name != "b" || len(r.Rows[0]) != 1 || r.Rows[0][0] != "y" {
		t.Errorf("project = %+v", r)
	}
}

func TestProcessFromOp(t *testing.T) {
	p := processFromOp(bson.M{"opid": int32(42), "ns": "app.users", "op": "query", "secs_running": int64(3),
		"effectiveUsers": bson.A{bson.M{"user": "ann", "db": "admin"}}, "command": bson.M{"find": "users"}})
	want := db.ProcessInfo{ID: "42", User: "ann", DB: "app", State: "query", Elapsed: 3 * time.Second, Query: `{"find":"users"}`}
	if p != want {
		t.Errorf("got %+v want %+v", p, want)
	}
	if p := processFromOp(bson.M{"opid": int32(1), "desc": "conn1"}); p.State != "conn1" || p.User != "" || p.Query != "" {
		t.Errorf("bare op: %+v", p)
	}
}

func TestProcessDBFromNS(t *testing.T) {
	if p := processFromOp(bson.M{"opid": "s:1", "ns": "shop.orders"}); p.DB != "shop" || p.ID != "s:1" {
		t.Errorf("%+v", p)
	}
}
