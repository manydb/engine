package dynamodb

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"manydb/internal/db"
)

// #595: a filter on any column looks inside maps and lists.
func TestSearchInsideItems(t *testing.T) {
	item := func(text string) map[string]types.AttributeValue {
		v, err := parseJSON(text)
		if err != nil {
			t.Fatal(err)
		}
		av, err := fromJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		return av.(*types.AttributeValueMemberM).Value
	}
	items := []map[string]types.AttributeValue{
		item(`{"pk":"1","address":{"city":"Bergen","geo":[1.50,{"x":"deep"}]},"tags":{"$ss":["red","blue"]},"ok":true,"raw":{"$binary":"AAE="}}`),
		item(`{"pk":"2","nums":{"$ns":["7","42"]},"none":null}`),
	}
	for _, c := range []struct {
		op, val string
		want    int
	}{
		{"Contains", "erge", 1}, {"Contains", "deep", 1}, {"Contains", "lu", 1}, {"Contains", "4", 1}, {"Contains", "city", 0}, {"Contains", "bergen", 0}, {"Not contains", "erge", 1},
		{"Not contains", "nowhere", 2}, {"Has prefix", "Ber", 1}, {"=", "1.5", 1}, {"=", "42", 1}, {"=", "Berge", 0}, {"<>", "42", 1}, {"=", "true", 1}, {"=", "AAE=", 1},
	} {
		p, err := buildRead(meta(), db.FilterSet{Filters: []db.Filter{filt(db.AnyColumn, c.op, c.val)}}, []string{"pk"}, nil)
		if err != nil || p.filter != "" || p.proj != "" || len(p.e.names) > 0 {
			t.Fatalf("%+v %v", p, err)
		}
		if got := p.found(append([]map[string]types.AttributeValue{}, items...), nil, 2); got.count != c.want || len(got.items) != c.want {
			t.Errorf("%s %s: %d, want %d", c.op, c.val, got.count, c.want)
		}
	}
	two := db.FilterSet{Or: true, Filters: []db.Filter{filt(db.AnyColumn, "Contains", "x"), filt("age", "=", "5")}}
	if p, err := buildRead(meta(), two, nil, nil); err != nil || len(p.search) != 0 || p.filter == "" {
		t.Errorf("or: %+v %v", p, err)
	}
}
