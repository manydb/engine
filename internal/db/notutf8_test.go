package db

import (
	"encoding/json"
	"testing"
)

func TestNotUTF8InJSON(t *testing.T) {
	b, _ := json.Marshal([]string{HoldText("a\xffb"), HoldText("é"), HoldText(`\x61ff62`)})
	text := HeldJSON(string(b))
	if want := `["\u005c\u007861ff62","é","\\x61ff62"]`; text != want {
		t.Fatalf("%s, want %s", text, want)
	}
	var other, back []string
	json.Unmarshal([]byte(text), &other)
	json.Unmarshal([]byte(HoldJSON(text)), &back)
	if other[0] != `\x61ff62` || TextOf(back[0]) != "a\xffb" || TextOf(back[1]) != "é" || TextOf(back[2]) != `\x61ff62` {
		t.Errorf("%q %q", other, back)
	}
	for _, s := range []string{`["\u005c\u0078zz"]`, `["\u005c\u0078f"]`, `["\u005c\u0078"]`, `["a\"\u005c\u007861"]`, `["\\x61"]`, `not json "`} {
		if HasNotUTF8(s) || HoldJSON(s) != s {
			t.Errorf("%s is taken for bytes", s)
		}
	}
}

func TestClickHouseNested(t *testing.T) {
	for _, c := range []struct{ typ, text, want string }{
		{"Array(String)", `["\u005c\u0078ff","\\xff","it's {a:b}"]`, `CAST([X'ff', '\\xff', 'it''s \x7Ba:b}'], 'Array(String)')`},
		{"Map(LowCardinality(String), Array(Nullable(String)))", `{"\u005c\u0078ff":["a",null],"b":[]}`, `CAST(map('b', [], X'ff', ['a', NULL]), 'Map(LowCardinality(String), Array(Nullable(String)))')`},
		{"Tuple(b String, `a b` Int256)", `{"a b":5,"b":"x"}`, "CAST(tuple('x', '5'), 'Tuple(b String, `a b` Int256)')"},
		{"Tuple(String, Bool)", `["\u005c\u0078ff",true]`, `CAST(tuple(X'ff', 'true'), 'Tuple(String, Bool)')`},
		{"Nested(a String, d Date)", `[{"a":"x","d":"2024-01-02 00:00:00"}]`, `CAST([tuple('x', '2024-01-02')], 'Nested(a String, d Date)')`},
		{"Array(String)", `["a"]`, ""},                  // no need
		{"Tuple(a String)", `{"b":"x"}`, ""},            // another field
		{"Tuple(a String)", `{"a":"x","b":1}`, ""},      // one too many
		{"Array(String)", `{"a":"\u005c\u0078ff"}`, ""}, // no array
		{"Array(Dynamic)", `["\u005c\u0078ff"]`, ""},    // not known
		{"String", `["\u005c\u0078ff"]`, ""},            // a text that reads like this
		{"Array(String)", `["\u005c\u0078ff"] and`, ""}, // not JSON
	} {
		got, ok := ClickHouseNested(c.typ, c.text)
		if ok != (c.want != "") || ok && string(got) != c.want {
			t.Errorf("%s %s\n got %v %s\nwant %s", c.typ, c.text, ok, got, c.want)
		}
	}
}
