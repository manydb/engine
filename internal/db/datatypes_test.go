package db

import (
	"slices"
	"strings"
	"testing"
)

type typesFake struct{ Session }

func (typesFake) Caps() Capabilities { return Capabilities{Dialect: "mysql"} }

type typesOwn struct{ typesFake }

func (typesOwn) Caps() Capabilities { return Capabilities{Dialect: "mysql", Types: []string{"x"}} }

func TestDataTypesOf(t *testing.T) {
	if !slices.Contains(DataTypesOf(typesFake{}), "bigint") {
		t.Error("mysql default list")
	}
	if got := DataTypesOf(typesOwn{}); len(got) != 1 || got[0] != "x" {
		t.Errorf("own list: %v", got)
	}
	for _, d := range []string{"postgres", "mysql", "clickhouse"} {
		for _, ty := range DefaultTypes(d) {
			if strings.ContainsAny(ty, `\ `) && ty != "double precision" {
				t.Errorf("%s: odd type %q", d, ty)
			}
		}
	}
	if !slices.Contains(DefaultTypes("postgres"), "double precision") {
		t.Error("double precision must be one entry")
	}
	if DataTypesOf(&mongoLike{}) != nil {
		t.Error("mongo has no types")
	}
}

// Both UIs take the first type for the id of a new table: a tinyint ends at 127, and an id of 300 in a UInt8 is stored as 44.
func TestFirstTypeHoldsIDs(t *testing.T) {
	for d, want := range map[string]string{"postgres": "bigint", "mysql": "bigint", "clickhouse": "UInt64"} {
		if got := DefaultTypes(d); got[0] != want {
			t.Errorf("%s: %s", d, got[0])
		}
	}
}
