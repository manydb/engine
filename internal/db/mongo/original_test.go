package mongo

import (
	"reflect"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestKeepTypesAndIDCandidates(t *testing.T) {
	old := bson.D{{Key: "l", Value: int64(1)}, {Key: "a", Value: bson.A{1.0, "x"}}}
	v, _ := parseJSONValue(`{"l":2,"a":[3,"y"],"new":4}`)
	want := bson.D{{Key: "l", Value: int64(2)}, {Key: "a", Value: bson.A{3.0, "y"}}, {Key: "new", Value: int32(4)}}
	if got := keepTypes(v, old); !reflect.DeepEqual(got, want) {
		t.Errorf("keepTypes = %v, want %v", got, want)
	}
	if got := idCandidates("1"); got[0] != "1" {
		t.Errorf("a string _id is a candidate for its own text: %v", got)
	}
	for _, id := range []string{`{"$gt":1}`, `{"$regularExpression":{"pattern":"a","options":""}}`, `[1]`} {
		if got := idCandidates(id); !reflect.DeepEqual(got, bson.A{id}) {
			t.Errorf("idCandidates(%s) = %v", id, got)
		}
	}
	if _, err := coerceSet(`{"a":1`, "object", "doc"); err == nil {
		t.Error("broken JSON was stored as text")
	}
	for _, typ := range []string{"", "null", "mixed", "string"} { // only a field that holds a document can have such a typo
		if got, err := coerceSet("[draft] call back", typ, "notes"); err != nil || got != "[draft] call back" {
			t.Errorf("text in a %q field = %#v, %v", typ, got, err)
		}
	}
	for text, bad := range map[string]bool{`{"a":1,}`: true, `"a":1}`: true, `{"a":1}}, "b":2}`: true, "now a text": true, "": true, `"now a text"`: false, "null": false, `[1]`: false, "5": false} {
		for _, old := range []any{bson.D{{Key: "a", Value: int32(1)}}, bson.A{int32(1)}, bson.Regex{Pattern: "a"}} {
			if err := checkDocText(old, text, "doc"); (err != nil) != bad || bad && !strings.Contains(err.Error(), "field doc: not valid JSON: ") {
				t.Errorf("%s in place of %v: %v", text, old, err)
			}
		}
		for _, old := range []any{`{"a":1}`, int32(1), nil} {
			if err := checkDocText(old, text, "doc"); err != nil {
				t.Errorf("%s in place of %v: %v", text, old, err)
			}
		}
	}
	if got, _ := coerceSet(int64(5), "int32", "n"); got != int32(5) {
		t.Errorf("a duplicated int32 cell became %T", got)
	}
	if got := jsLit(1e20); got != `{"$numberDouble": "1e+20"}` {
		t.Errorf("a large double = %s", got)
	}
}
