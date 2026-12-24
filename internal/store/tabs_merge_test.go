package store

import (
	"path/filepath"
	"slices"
	"testing"
)

// Two programs have the tabs of one connection open (#659): what one saved since the other read the list is not thrown away.
func TestMergeOpenTabs(t *testing.T) {
	sql := func(texts ...string) []OpenTab {
		l := []OpenTab{}
		for _, x := range texts {
			l = append(l, OpenTab{Kind: "sql", Text: x})
		}
		return l
	}
	table, named := OpenTab{Kind: "table", Name: "public.t", Database: "app"}, OpenTab{Kind: "sql", Text: "a", Name: "mine", SavedAs: "a.sql"}
	for _, tc := range []struct {
		name                 string
		cur, was, mine, want []OpenTab
	}{
		{"nobody else saved", sql("a"), sql("a"), sql("a2"), sql("a2")},
		{"nobody else saved, tabs moved and one closed", sql("a", "b", "c"), sql("a", "b", "c"), sql("c", "a"), sql("c", "a")},
		{"the last editor was emptied", sql("a"), sql("a"), sql(), sql()},
		{"only the other changed it", sql("a finished"), sql("a"), sql("a"), sql("a finished")},
		{"the other wrote the first one", sql("new"), sql(), sql(), sql("new")},
		{"both changed it", sql("a1"), sql("a"), sql("a2"), sql("a1", "a2")},
		{"each goes on in its own", sql("a1", "a2"), sql("a2"), sql("a22"), sql("a1", "a22")},
		{"the other closed it, this one changed it", sql(), sql("a"), sql("a2"), sql("a2")},
		{"this one closed it, the other changed it", sql("a1"), sql("a"), sql(), sql("a1")},
		{"both wrote the same", sql("a"), sql(), sql("a"), sql("a", "a")},
		{"own tabs stay in their place", sql("x", "a", "y"), sql("a"), sql("b", "a"), sql("x", "b", "a", "y")},
		{"one of two equal tabs closed", sql("a", "a"), sql("a", "a"), sql("a"), sql("a")},
		{"tables of the browser", append(sql("a"), table), sql("a"), sql("a2"), append(sql("a2"), table)},
		{"a name the other gave", []OpenTab{named}, sql("a"), sql("a", "b"), append([]OpenTab{named}, sql("b")...)},
		{"a name given here", sql("a"), sql("a"), []OpenTab{named}, []OpenTab{named}},
		{"line ends", sql("a\r\nb"), sql("a\r\nb"), sql("a\nb"), sql("a\nb")},
		{"not known what was read", sql("a", "b"), nil, sql("b", "c"), sql("a", "b", "c")},
	} {
		s, _ := LoadState(filepath.Join(t.TempDir(), "state.json"))
		s.SetOpenTabs("c", tc.cur)
		if err := s.MergeOpenTabs("c", tc.was, tc.mine); err != nil {
			t.Fatal(err)
		}
		if got := s.OpenTabs("c"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
