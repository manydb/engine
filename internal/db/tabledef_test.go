package db

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestKeysAsText(t *testing.T) {
	cols := []string{"id", "Weird, col", `a"b`, " edge ", "f(x)", "city", "UPPER"}
	isCol := func(n string) bool { return slices.Contains(cols, n) }
	for _, keys := range [][]string{{"id", "city"}, {"Weird, col", "id"}, {`a"b`, " edge ", "f(x)"}, {"city DESC NULLS LAST", "city text_pattern_ops"}, {"Weird, col(10) DESC", "(coalesce(`a`,'x, y'))"},
		{"lower((city)::text)", "COALESCE(city, 'x'::text)"}, {`city COLLATE "de-AT, x" DESC`}} {
		if got := SplitKeys(JoinKeys(keys, isCol), isCol); !slices.Equal(got, keys) {
			t.Errorf("%q -> %q -> %q", keys, JoinKeys(keys, isCol), got)
		}
	}
	if got := SplitKeys("`a, b` DESC, `x``y`, `no column`", func(n string) bool { return n == "a, b" || n == "x`y" }); !slices.Equal(got, []string{"a, b DESC", "x`y", "`no column`"}) {
		t.Errorf("backticks: %q", got)
	}
	if got := SplitKeys(` "UPPER" DESC , id,, "no column"`, isCol); !slices.Equal(got, []string{"UPPER DESC", "id", `"no column"`}) {
		t.Errorf("typed: %q", got)
	}
}

func TestRenameOrder(t *testing.T) {
	for _, tc := range []struct {
		cols []Column
		want [][2]string
	}{
		{[]Column{{Name: "b", OrigName: "a"}, {Name: "n"}}, [][2]string{{"a", "b"}}},
		{[]Column{{Name: "b", OrigName: "a"}, {Name: "c", OrigName: "b"}}, [][2]string{{"b", "c"}, {"a", "b"}}},
		{[]Column{{Name: "b", OrigName: "a"}, {Name: "a", OrigName: "b"}, {Name: "manydb_swap", OrigName: "manydb_swap"}}, [][2]string{{"a", "manydb_swap_"}, {"b", "a"}, {"manydb_swap_", "b"}}},
	} {
		if got := RenameOrder(&TableDef{Columns: tc.cols}); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("got %v, want %v", got, tc.want)
		}
	}
}

func TestFollowRenames(t *testing.T) {
	old := &TableDef{Name: "t", Columns: []Column{{Name: "a"}, {Name: "b"}}, Indexes: []Index{{Name: "i", Columns: []string{"a DESC", "lower(b)"}, Options: "INCLUDE (b)"}},
		ForeignKeys: []ForeignKey{{Name: "f", Columns: []string{"b"}, RefTable: "t", RefColumns: []string{"a"}, Options: "DEFERRABLE"}}}
	nw := &TableDef{Name: "t", Columns: []Column{{Name: "x", OrigName: "a"}, {Name: "b", OrigName: "b"}}, Indexes: []Index{{Name: "i", Columns: []string{"a DESC", "lower(b)"}}},
		ForeignKeys: []ForeignKey{{Name: "f", Columns: []string{"b"}, RefTable: "t", RefColumns: []string{"a"}}}}
	o, n := FollowRenames(old, nw)
	if !reflect.DeepEqual(o.Indexes, n.Indexes) || !reflect.DeepEqual(o.ForeignKeys, n.ForeignKeys) || n.Indexes[0].Columns[0] != "x DESC" || n.ForeignKeys[0].RefColumns[0] != "x" {
		t.Errorf("old %+v\nnew %+v", o, n)
	}
	if nw.Indexes[0].Columns[0] != "a DESC" {
		t.Error("the caller's definition was changed")
	}
}

func TestChangedSince(t *testing.T) {
	base := func() *TableDef {
		return &TableDef{Columns: []Column{{Name: "a", Type: "int", PK: true}, {Name: "b", Type: "text", Nullable: true, Default: "'x'"}}, Indexes: []Index{{Name: "i", Columns: []string{"b"}}}, ForeignKeys: []ForeignKey{{Name: "f", Columns: []string{"b"}, RefTable: "p", RefColumns: []string{"id"}}}}
	}
	if got := ChangedSince(base(), base()); got != "" {
		t.Fatal(got)
	}
	for want, change := range map[string]func(*TableDef){
		"column a is now bigint":                 func(d *TableDef) { d.Columns[0].Type = "bigint" },
		"column b is now NOT NULL":               func(d *TableDef) { d.Columns[1].Nullable = false },
		"the default of column b is another one": func(d *TableDef) { d.Columns[1].Default = "'y'" },
		"the primary key is another one":         func(d *TableDef) { d.Columns[0].PK, d.Columns[1].PK = false, true },
		"index i is another one":                 func(d *TableDef) { d.Indexes[0].Columns = []string{"b", "a"} },
		"foreign key f is another one":           func(d *TableDef) { d.ForeignKeys[0].OnDelete = "CASCADE" },
	} {
		live := base()
		change(live)
		if got := ChangedSince(base(), live); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestCheckNames(t *testing.T) {
	long := strings.Repeat("x", 63)
	if err := CheckNames("postgres", long, "😀"); err != nil {
		t.Error(err)
	}
	if CheckNames("postgres", long+"y") == nil || CheckNames("mysql", "a 😀") == nil || CheckNames("mysql", "é ü 表") != nil {
		t.Error("PostgreSQL cuts at 63 bytes, MySQL has no characters above U+FFFF in names")
	}
	old := &TableDef{Name: "t", Columns: []Column{{Name: "a"}}}
	if got := NewNames(old, &TableDef{Name: "t", Columns: []Column{{Name: "a"}, {Name: "b"}}, Indexes: []Index{{Name: "i"}}}); !reflect.DeepEqual(got, []string{"b", "i"}) {
		t.Errorf("%q", got)
	}
}
