package dynamodb

import (
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"manydb/internal/db"
)

func TestCopyKeepsTypes(t *testing.T) {
	item := map[string]types.AttributeValue{
		"id": &types.AttributeValueMemberS{Value: "5"}, "n": &types.AttributeValueMemberN{Value: "5"}, "yes": &types.AttributeValueMemberS{Value: "true"},
		"set": &types.AttributeValueMemberSS{Value: []string{"a"}}, "b": &types.AttributeValueMemberB{Value: []byte{1}},
		"l": &types.AttributeValueMemberL{Value: []types.AttributeValue{&types.AttributeValueMemberNS{Value: []string{"1"}}, &types.AttributeValueMemberS{Value: "2"}}},
	}
	c := db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: "t"}, Like: itemJSON(item)}
	for n, v := range item {
		c.Set = append(c.Set, db.KeyVal{Col: n, Val: db.FormatValue(cell(v))})
	}
	m := &tableMeta{hash: "id", attrs: map[string]string{"id": "S", "n": "mixed", "yes": "mixed", "set": "mixed", "b": "mixed", "l": "mixed"}}
	s := &session{metas: map[string]*tableMeta{"t": m}}
	check := func(want map[string]types.AttributeValue) {
		t.Helper()
		st, err := s.Plan([]db.Change{c})
		if err != nil {
			t.Fatal(err)
		}
		for i, kv := range c.Set {
			if !reflect.DeepEqual(st[0].Args[i], want[kv.Col]) {
				t.Errorf("%s: %#v, want %#v", kv.Col, st[0].Args[i], want[kv.Col])
			}
		}
	}
	check(item)
	c.Set = []db.KeyVal{{Col: "id", Val: "6"}, {Col: "yes", Val: "7"}, {Col: "n", Val: "7"}}
	check(map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: "6"}, "yes": &types.AttributeValueMemberS{Value: "7"}, "n": &types.AttributeValueMemberN{Value: "7"}})
}
