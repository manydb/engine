package db

import (
	"fmt"
	"testing"
)

var splitCorpus = []string{
	"", ";", "select 1", "  \n\t select 1 ; ", "-- only a comment", "# hash comment\nselect 1", "/* block */ select 1", "/*! select 1 */", "/* open",
	"-- name: first\nselect 1", "  # label : second \nselect 2", "--tab:third\nselect 3", "select 1 -- name: not at the line start",
	"--\nname: on the next line\nselect 1", "-- name:\nvalue on the next line", "\n\n \t-- LABEL: x\n", "select ':' -- x", "select a::int # name: x", "\v-- name: after a vertical tab",
	"select '-- name: in a string'", "$$ -- name: in a dollar quote $$", "select 1 /* -- name: in a block comment\n-- name: its second line */",
	"db.users.find({a: 1}) // name: js", "SET x 1", "[a] 'b' \"c\" `d` $tag$e$tag$ q'[f]' E'g\\'h'", "\"\"\"triple\"\"\" '''quoted'''", "- - x", "--x", "/", "$", "é",
}

// scanN with a limit returns the first tokens of scan, so hasCode answers what it answered when it scanned everything.
func TestScanNIsAPrefixOfScan(t *testing.T) {
	for _, d := range fuzzDialects {
		for _, s := range splitCorpus {
			all := scan(d, s)
			for limit := 1; limit <= 3; limit++ {
				got := scanN(d, s, limit)
				if want := all[:min(limit, len(all))]; fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s: scanN(%q, %d) = %v, want %v", d, s, limit, got, want)
				}
			}
			if hasCode(d, s) != (len(all) > 0) {
				t.Errorf("%s: hasCode(%q) = %v with %d tokens", d, s, hasCode(d, s), len(all))
			}
		}
	}
}

// mayHaveLabel may say yes too often, never no: every text the label expression matches passes it.
func TestMayHaveLabelCoversLabelRe(t *testing.T) {
	matched := 0
	for _, s := range splitCorpus {
		if labelRe.MatchString(s) {
			matched++
			if !mayHaveLabel(s) {
				t.Errorf("labelRe matches %q but mayHaveLabel says no", s)
			}
		}
	}
	if matched < 5 {
		t.Fatalf("only %d corpus entries carry a label: the corpus no longer tests this", matched)
	}
	for _, s := range []string{"select 1", "select a::int", "select 1 -- name: x", "-- a comment without the colon\nselect 1"} {
		if mayHaveLabel(s) {
			t.Errorf("mayHaveLabel(%q) = true: the expression would run for nothing", s)
		}
	}
}

func FuzzMayHaveLabel(f *testing.F) {
	for _, s := range splitCorpus {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if labelRe.MatchString(s) && !mayHaveLabel(s) {
			t.Fatalf("labelRe matches %q but mayHaveLabel says no", s)
		}
	})
}
