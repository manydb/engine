package cassandra

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

func nested(typ gocql.Type, params string) gocql.TypeInfo { return gocql.NewNativeType(4, typ, params) }

// lp writes values as the protocol does inside another value: each after its length, nil as length -1.
func lp(vals ...[]byte) (out []byte) {
	for _, v := range vals {
		n := int32(len(v))
		if v == nil {
			n = -1
		}
		out = append(binary.BigEndian.AppendUint32(out, uint32(n)), v...)
	}
	return out
}

func coll(n int, vals ...[]byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(n)), lp(vals...)...)
}

// scanned reads one cell the way a result row does.
func scanned(t *testing.T, ti gocql.TypeInfo, data []byte) any {
	t.Helper()
	r, err := newReader([]gocql.ColumnInfo{{Name: "c", TypeInfo: ti}})
	if err != nil {
		t.Fatalf("%s: %v", typeName(ti), err)
	}
	if err := gocql.Unmarshal(ti, data, r.dest[0]); err != nil {
		t.Fatalf("%s: %v", typeName(ti), err)
	}
	return r.row()[0]
}

// The driver panics on a map whose key is no Go map key, also when the cell is NULL, and on a NULL in a tuple inside another
// value.
func TestReadNestedValues(t *testing.T) {
	one, two := []byte{0, 0, 0, 1}, []byte{0, 0, 0, 2}
	x := []byte("x")
	udt := gocql.UDTTypeInfo{Name: "u", Elements: []gocql.UDTField{{Name: "a", Type: nested(gocql.TypeInt, "")}, {Name: "tp", Type: nested(gocql.TypeTuple, "int, text")}}}
	for _, c := range []struct {
		ti   gocql.TypeInfo
		data []byte
		want string
	}{
		{nested(gocql.TypeMap, "inet, text"), coll(1, net.IPv4(1, 2, 3, 4).To4(), x), `{"1.2.3.4":"x"}`},
		{nested(gocql.TypeMap, "blob, text"), coll(2, []byte{0xca, 0xfe}, x, []byte{}, x), `{"0x":"x","0xcafe":"x"}`},
		{nested(gocql.TypeMap, "frozen<list<int>>, text"), coll(1, coll(2, one, two), x), `{"[1,2]":"x"}`},
		{nested(gocql.TypeMap, "frozen<set<text>>, text"), coll(1, coll(1, []byte(`a"b`)), x), `{"[\"a\\\"b\"]":"x"}`},
		{nested(gocql.TypeMap, "frozen<tuple<int, text>>, text"), coll(1, lp(one, nil), x), `{"[1,null]":"x"}`},
		{nested(gocql.TypeMap, "text, frozen<map<inet, text>>"), coll(1, x, coll(1, net.ParseIP("::1"), x)), `{"x":{"::1":"x"}}`},
		{nested(gocql.TypeMap, "int, text"), coll(1, one, x), `{"1":"x"}`},
		{nested(gocql.TypeMap, "int, text"), coll(0), `{}`},
		{nested(gocql.TypeList, "frozen<tuple<int, text>>"), coll(2, lp(two, nil), lp(nil, x)), `[[2,null],[null,"x"]]`},
		{nested(gocql.TypeList, "frozen<tuple<int, text>>"), coll(1, lp(two)), `[[2,null]]`}, // from before the tuple's second element
		{udt, lp(one, lp(one, nil)), `{"a":1,"tp":[1,null]}`},
		{gocql.VectorType{SubType: nested(gocql.TypeTuple, "int, text"), Dimensions: 1}, append([]byte{8}, lp(one, nil)...), `[[1,null]]`},
	} {
		if got := scanned(t, c.ti, c.data); got != c.want {
			t.Errorf("%s: %v, want %s", typeName(c.ti), got, c.want)
		}
		if got := scanned(t, c.ti, nil); got != nil {
			t.Errorf("%s: NULL reads as %v", typeName(c.ti), got)
		}
	}
	for _, data := range [][]byte{{0, 0}, coll(1), coll(1, x), append(coll(1), 0, 0, 0, 9, 1)} { // cut off: an error, not a panic
		var m mapRow
		if err := gocql.Unmarshal(nested(gocql.TypeMap, "blob, text"), data, &m); err == nil {
			t.Errorf("%v reads as %v", data, m)
		}
	}
}

// noForm stands for a type the driver has no Go form for; panics for one whose reading ends in a panic.
type noForm struct{ panics bool }

func (noForm) Type() gocql.Type            { return gocql.TypeCustom }
func (noForm) Marshal(any) ([]byte, error) { return nil, nil }
func (noForm) Unmarshal([]byte, any) error { return nil }
func (n noForm) Zero() any {
	if n.panics {
		panic("no zero value")
	}
	return nil
}

func TestUnknownTypeIsNoPanic(t *testing.T) {
	if got, ok := scanned(t, noForm{}, []byte{1, 2}).([]byte); !ok || string(got) != "\x01\x02" {
		t.Errorf("unknown type: %v", got)
	}
	if _, err := newReader([]gocql.ColumnInfo{{Name: "c", TypeInfo: noForm{panics: true}}}); err == nil || !strings.Contains(err.Error(), "cannot be read: no zero value") {
		t.Errorf("a panic of the driver: %v", err)
	}
}

// Such maps are also keys: what the grid shows goes back as the same literal, a bigint with all its digits.
func TestKeyLiteralOfNestedMapKeys(t *testing.T) {
	for _, c := range []struct {
		ti        gocql.TypeInfo
		text, lit string
	}{
		{nested(gocql.TypeMap, "inet, text"), `{"1.2.3.4":"x"}`, `{'1.2.3.4': 'x'}`},
		{nested(gocql.TypeMap, "blob, int"), `{"0xcafe":1}`, `{0xcafe: 1}`},
		{nested(gocql.TypeMap, "frozen<tuple<bigint, text>>, int"), `{"[9007199254740993,null]":1}`, `{(9007199254740993, null): 1}`},
	} {
		if got, err := keyLiteral(c.ti, c.text); err != nil || got != c.lit {
			t.Errorf("%s: %s %v, want %s", typeName(c.ti), got, err, c.lit)
		}
	}
}
