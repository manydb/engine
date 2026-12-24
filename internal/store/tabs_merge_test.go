package store

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// A tab that begins with "-- sensitive" is in no file (#665), and one that an older version wrote goes with the next save.
func TestSensitiveTabsAreNotStored(t *testing.T) {
	for text, want := range map[string]bool{
		"-- sensitive\nselect 'pw'": true, "  --SENSITIVE: keys\r\nselect 1": true, "\ufeff-- sensitive": true, "--\tsensitive": true,
		"select 1\n-- sensitive": false, "-- insensitive": false, "-- sensitivexyz": false, "-- not sensitive": false, "": false,
	} {
		if got := Sensitive(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
	p := filepath.Join(t.TempDir(), "state.json")
	secret, plain := OpenTab{Kind: "sql", Text: "-- sensitive\nselect 'pw'"}, OpenTab{Kind: "sql", Text: "select 1"}
	os.WriteFile(p, []byte(`{"open_tabs":{"c":[{"kind":"sql","text":"-- sensitive\\nselect 'pw'"}]}}`), 0o600)
	s, _ := LoadState(p)
	for i, save := range []func() error{
		func() error { return s.MergeOpenTabs("c", []OpenTab{}, []OpenTab{secret, plain}) },
		func() error { return s.MergeOpenTabs("c", []OpenTab{plain}, []OpenTab{secret}) },
		func() error { return s.SetOpenTabs("c", []OpenTab{secret, plain}) },
	} {
		if err := save(); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "pw") {
			t.Errorf("save %d wrote it: %s", i, b)
		}
	}
}
