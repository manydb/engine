package ui

import (
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

// Every Text() the tests make is compared with a fresh join of the lines, so an edit that forgets touch() fails
// whichever test reaches it.
func init() { checkJoined = true }

// largeScript is n statements, one per line, the way a seed script or a dump has them.
func largeScript(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "SELECT o.id, c.name FROM shop.orders o JOIN customers c ON c.id = o.customer_id WHERE o.id = %d; -- row %d\n", i, i)
	}
	return b.String()
}

func largeEditor(tb testing.TB, lines int) *harness {
	h := newHarness(tb, func(_ *config.Connection, c *config.Config) {})
	h.a.d.NoTimers = true
	h.connect()
	h.prefix("e")
	h.queryTab().ed.SetText(largeScript(lines))
	return h
}

// One iteration is a typed character and a backspace, each followed by the frame Bubble Tea draws after a key.
func BenchmarkTypeInLargeScript(b *testing.B) {
	for _, lines := range []int{500, 5000} {
		b.Run(fmt.Sprintf("lines=%d", lines), func(b *testing.B) {
			h := largeEditor(b, lines)
			checkJoined = false
			defer func() { checkJoined = true }()
			b.ReportAllocs()
			for b.Loop() {
				h.a.Update(keyMsg("x"))
				_ = h.a.render()
				h.a.Update(keyMsg("backspace"))
				_ = h.a.render()
			}
		})
	}
}

// A key that changes the text makes one pass for the table names and one for the statements, not several: what a
// key allocates stays under three allocations per line of the script (it was 19 with the frame, 8 without).
func TestTypingAllocationsPerLine(t *testing.T) {
	const lines = 2000
	h := largeEditor(t, lines)
	checkJoined = false
	defer func() { checkJoined = true }()
	keys := testing.AllocsPerRun(3, func() {
		h.a.Update(keyMsg("x"))
		h.a.Update(keyMsg("backspace"))
	}) / 2 / lines
	if keys > 3 {
		t.Errorf("a key allocates %.1f times per line of the script, want at most 3", keys)
	}
}

// The joined text follows every kind of edit, and the statement under the cursor is the one a fresh split gives.
func TestEditorTextFollowsEveryEdit(t *testing.T) {
	h := largeEditor(t, 20)
	e := h.queryTab().ed
	checkJoined = false // this test compares by itself, to name the step
	defer func() { checkJoined = true }()
	check := func(step string) {
		t.Helper()
		want := strings.Join(e.lines, "\n")
		if got := e.Text(); got != want {
			t.Fatalf("after %s: Text() is stale\n got %q\nwant %q", step, got, want)
		}
		got, ok := e.CurrentStatement()
		if want, wok := db.StatementAt(db.Split(e.Dialect, want), e.Offset()); ok != wok || got != want {
			t.Fatalf("after %s: CurrentStatement = %+v %v, want %+v %v", step, got, ok, want, wok)
		}
	}
	check("SetText")
	for _, k := range []string{"x", "backspace", "enter", "backspace", "delete", "tab", "shift+tab", "ctrl+k", "ctrl+z", "ctrl+y", "ctrl+w", "(", "'", "down", "shift+down", "x", "ctrl+z", "ctrl+z"} {
		h.press(k)
		check(k)
	}
	_, cmd := h.a.Update(tea.PasteMsg{Content: "select 1;\nselect 2;\n"})
	h.pump(cmd)
	check("paste")
	e.ToggleComment()
	check("ToggleComment")
	e.ToggleBlockComment()
	check("ToggleBlockComment")
	e.ToggleFold()
	check("ToggleFold")
	e.Replace("zz")
	check("Replace")
	e.ReplaceAll("SELECT", "select")
	check("ReplaceAll")
	e.SelectAll()
	h.press("ctrl+x")
	check("cut")
	e.Undo()
	check("Undo")
	e.Redo()
	check("Redo")
	e.Opts.Autocomplete = true
	h.typeText("sel")
	check("typing with completion")
	if e.openComplete() {
		e.acceptComplete()
		check("acceptComplete")
	}
	e.vim.on = true
	for _, k := range []string{"esc", "g", "g", "d", "d", "p", "o", "x", "esc", "u", ">", ">", "x", "J"} {
		h.press(k)
		check("vim " + k)
	}
}

// The plain scans find what the regular expressions they replaced found.
var (
	oldRefKwRe   = regexp.MustCompile(`(?i)\b(from|join|update|into|table)\s+`)
	oldRefItemRe = regexp.MustCompile(`(?i)^\s*(?:only\s+)?((?:"[^"]+"|\w+)(?:\.(?:"[^"]+"|\w+))?)(?:\s+(?:as\s+)?(\w+))?`)
	oldQualRe    = regexp.MustCompile(`\b(\w+)\.`)
)

func refKeywordsByRegexp(sql string) (out []string) {
	for _, m := range oldRefKwRe.FindAllStringSubmatchIndex(sql, -1) {
		out = append(out, fmt.Sprintf("%s@%d", strings.ToLower(sql[m[2]:m[3]]), m[1]))
	}
	return out
}

func refKeywordsByScan(sql string) (out []string) {
	for kw, at, ok := nextRefKeyword(sql, 0); ok; kw, at, ok = nextRefKeyword(sql, at) {
		out = append(out, fmt.Sprintf("%s@%d", kw, at))
	}
	return out
}

func qualifiersByRegexp(text string) (out []string) {
	seen := map[string]bool{}
	for _, m := range oldQualRe.FindAllStringSubmatch(text, -1) {
		if q := strings.ToLower(m[1]); !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	return out
}

func checkScans(t *testing.T, s string) {
	t.Helper()
	if got, want := refKeywordsByScan(s), refKeywordsByRegexp(s); !slices.Equal(got, want) {
		t.Fatalf("table keywords of %q: scan %v, regular expression %v", s, got, want)
	}
	if got, want := qualifiers(s), qualifiersByRegexp(s); !slices.Equal(got, want) {
		t.Fatalf("qualifiers of %q: scan %v, regular expression %v", s, got, want)
	}
	want := []int{-1, -1, -1, -1}
	if im := oldRefItemRe.FindStringSubmatchIndex(s); im != nil {
		want = im[2:6]
	}
	n0, n1, a0, a1, ok := refItem(s)
	if got := []int{n0, n1, a0, a1}; ok != (want[0] >= 0) || ok && !slices.Equal(got, want) {
		t.Fatalf("table reference at the start of %q: scan %v %v, regular expression %v", s, got, ok, want)
	}
	if len(s) <= 9 && !strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII || !isWordByte(byte(r)) }) && endsListWord(s) != endsList[strings.ToLower(s)] {
		t.Fatalf("endsListWord(%q) = %v", s, endsListWord(s))
	}
}

var scanPieces = []string{"from", "FROM", "From", "join", "JOIN", "update", "into", "INTO", "table", "Table", "fromage", "xfrom", "from1", "_from", "ſrom", "t\u212able", "\u212a", "ſ", "Kelvin",
	"only", "ONLY", "Only", "as", "AS", "aſ", "Aſ", "aS", "ass", "\"q\"", "\"a b\"", "\"\"", "\"q", "where", "WHERE", "Returning", "intersect", "group",
	" ", "  ", "\t", "\n", "\r\n", "\f", "\v", "\u00a0", "\u2003", ".", "..", ",", ";", "(", ")", "\"", "'", "`", "a", "B", "c1", "_x", "é", "ü", "漢", "0", "9", "shop", "o", "--", "/*", "*/", "=", "*"}

func TestScansMatchTheRegularExpressions(t *testing.T) {
	for _, s := range []string{"", "from", "from ", " from x", "select * from a, b where x in (select 1 from c)", "FROM\n\tshop.orders o JOIN\r\n customers", "update t set a = 1", "insert into\ft values (1)",
		"create table a.b (id int)", "from.x", "x.from y", "a.b.c.d", "a..b", ".a", "a.", "from\vx", "from\u00a0x", "éfrom x", "from x.éy.z", "FROMfrom from", "join join join ", "a1.b2 c_3.d", "shop.Orders SHOP.orders",
		"only", "only ", "only  t", "ONLY t x", "only, t", "only.t", "onlyx", "  \"Shop\".\"Orders\" AS o", "\"a\".b c", "a.\"b\"", "a.\"\" c", "\"unclosed", "\"\"", "t as", "t as ", "t as  x", "t AS\nx", "t aſ x", "t asx y",
		"t  where", "t\tx\ty", "t.", "t. x", "t .x", "1t 2", "_", "t as as", "only only", "only as", "t\u212a x\u212a", "ſt aſ ſ", "0ſromAſ_xWHEREaſt\u212able", "only \"q\" as \"z\"", "where", "WHERE", "returning", "INTERSECT", "window1"} {
		checkScans(t, s)
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for n := rng.Intn(12); n > 0; n-- {
			b.WriteString(scanPieces[rng.Intn(len(scanPieces))])
		}
		checkScans(t, b.String())
	}
}

// (?i) folds by Unicode: the long s matches "s" and the Kelvin sign "k". No letter of the keywords has such a
// partner, so comparing ASCII letters is the same test; wordEnd and asLen know the two that exist.
func TestCaseFoldingOutsideASCII(t *testing.T) {
	for _, k := range append([]string{"only"}, refKeywords...) {
		for _, r := range k {
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				if f > unicode.MaxASCII {
					t.Errorf("%q in %q also folds to %q", r, k, f)
				}
			}
		}
	}
	var partners []rune
	for r := rune(0); r <= unicode.MaxASCII; r++ {
		if isWordByte(byte(r)) {
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				if f > unicode.MaxASCII && !slices.Contains(partners, f) {
					partners = append(partners, f)
				}
			}
		}
	}
	if slices.Sort(partners); string(partners) != "ſ\u212a" {
		t.Errorf("letters outside ASCII that fold to a word character: %q, wordEnd knows ſ and the Kelvin sign", string(partners))
	}
}

func FuzzScansMatchTheRegularExpressions(f *testing.F) {
	for _, s := range []string{"select * from a, b", "FROM\n\tshop.orders o JOIN\r\n customers", "a.b.c", "from\vx éfrom y"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { checkScans(t, s) })
}
