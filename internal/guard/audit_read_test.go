package guard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// line is one entry of the log as Write stores it, without the line break.
func line(tb testing.TB, i int, conn, stmt string) string {
	tb.Helper()
	b, err := json.Marshal(Entry{Time: time.Unix(int64(i), int64(i)).UTC(), UI: "tui", User: "ann", Connection: conn, Statement: stmt, OK: true})
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

func logFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func statements(es []Entry) []string {
	out := []string{}
	for _, e := range es {
		out = append(out, e.Statement)
	}
	return out
}

func TestReadAuditLogEnds(t *testing.T) {
	a, b, c := line(t, 1, "shop", "a"), line(t, 2, "other", "b"), line(t, 3, "shop", "c")
	long := line(t, 4, "shop", strings.Repeat("long ", readBlock)) // five blocks
	for _, tc := range []struct {
		name, text string
		q          Query
		want       []string
		older      bool
	}{
		{"empty file", "", Query{Limit: 2}, []string{}, false},
		{"only line breaks", "\n\n\n", Query{Limit: 2}, []string{}, false},
		{"newest two", a + "\n" + b + "\n" + c + "\n", Query{Limit: 2}, []string{"b", "c"}, true},
		{"exactly all", a + "\n" + b + "\n", Query{Limit: 2}, []string{"a", "b"}, false},
		{"a last line that is half written", a + "\n" + b + "\n" + c[:len(c)/2], Query{Limit: 1}, []string{"b"}, true},
		{"a last line without its line break", a + "\n" + b, Query{Limit: 1}, []string{"b"}, true},
		{"only half a line", a[:20], Query{Limit: 1}, []string{}, false},
		{"lines that are no entries", a + "\n\nnot json\n{}\n  \r\n" + c + "\r\n", Query{Limit: 5}, []string{"a", "c"}, false},
		{"a line longer than a block, first", long + "\n" + a + "\n", Query{}, []string{strings.Repeat("long ", readBlock), "a"}, false},
		{"a line longer than a block, last", a + "\n" + long + "\n", Query{}, []string{"a", strings.Repeat("long ", readBlock)}, false},
		{"a filter that matches nothing", a + "\n" + b + "\n", Query{Filter: "nowhere", Limit: 1}, []string{}, false},
		{"one connection", a + "\n" + b + "\n" + c + "\n", Query{Connection: "shop", Limit: 2}, []string{"a", "c"}, false},
		{"a connection is a whole name, a filter is not", a + "\n" + b + "\n", Query{Connection: "sho", Limit: 2}, []string{}, false},
		{"the filter ignores case and reads the user", a + "\n" + b + "\n", Query{Filter: "ANN"}, []string{"a", "b"}, false},
	} {
		es, older, err := ReadPage(logFile(t, tc.text), tc.q)
		if err != nil || !reflect.DeepEqual(statements(es), tc.want) || (older != "") != tc.older {
			t.Errorf("%s: %d entries, older %q, %v", tc.name, len(es), older, err)
		}
	}
	if es, older, err := ReadPage(filepath.Join(t.TempDir(), "none"), Query{}); es != nil || older != "" || err != nil {
		t.Errorf("no file: %v %q %v", es, older, err)
	}
}

// readAll is the plain way to read the log: every line, from the start.
func readAll(text string, q Query) []Entry {
	var out []Entry
	for _, l := range strings.Split(text, "\n") {
		var e Entry
		if json.Unmarshal([]byte(l), &e) != nil || e.Time.IsZero() || q.Connection != "" && e.Connection != q.Connection ||
			!strings.Contains(strings.ToLower(e.Connection+"\n"+e.Statement+"\n"+e.User+"\n"+e.Error), strings.ToLower(q.Filter)) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func TestReadAuditLogPagesAreTheWholeLog(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for round := 0; round < 60; round++ {
		var sb strings.Builder
		for i := 1; i <= r.Intn(60); i++ {
			switch n := r.Intn(12); {
			case n == 0:
				sb.WriteString("broken {\n")
			case n == 1:
				sb.WriteString("\n")
			case n == 2:
				sb.WriteString(line(t, i, "shop", strings.Repeat("é", r.Intn(3*readBlock))) + "\n")
			default:
				sb.WriteString(line(t, i, []string{"shop", "other"}[n%2], strings.Repeat("x", r.Intn(9000))+fmt.Sprint(i)) + "\n")
			}
		}
		text := sb.String()
		path := logFile(t, text)
		for _, q := range []Query{{}, {Limit: 1}, {Limit: 7}, {Limit: 7, Connection: "shop"}, {Limit: 3, Filter: "X1"}} {
			want := readAll(text, q)
			var got []Entry
			for pages := 0; ; pages++ {
				es, older, err := ReadPage(path, q)
				if err != nil || q.Limit > 0 && len(es) > q.Limit || pages > 100 {
					t.Fatalf("round %d, %+v: page %d has %d entries, %v", round, q, pages, len(es), err)
				}
				got = append(es, got...)
				if q.Before = older; older == "" {
					break
				}
			}
			if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d, %+v: %d entries in pages, %d in the log", round, q, len(got), len(want))
			}
		}
	}
}

// A page is also bounded by the size of its statements. A log of entries of very different sizes is still read whole,
// and an entry larger than the bound comes alone.
func TestReadAuditLogPagesByText(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	var sb strings.Builder
	const budget, n = 20_000, 400
	for i := 1; i <= n; i++ {
		size := r.Intn(50)
		switch r.Intn(8) {
		case 0:
			size = budget + r.Intn(budget) // too large for any page
		case 1:
			size = r.Intn(budget)
		}
		sb.WriteString(line(t, i, "shop", strings.Repeat("x", size)) + "\n")
	}
	text := sb.String()
	path := logFile(t, text)
	size := func(es []Entry) (n int) {
		for _, e := range es {
			n += len(e.Statement) + len(e.Error)
		}
		return n
	}
	q := Query{Limit: 6, Text: budget}
	var got []Entry
	alone, byText, byCount := 0, 0, 0
	for {
		es, older, err := ReadPage(path, q)
		if err != nil || len(es) == 0 || len(es) > q.Limit || size(es) > budget && len(es) > 1 {
			t.Fatalf("a page of %d entries with %d bytes, %v", len(es), size(es), err)
		}
		switch {
		case size(es) > budget:
			alone++
		case len(es) == q.Limit:
			byCount++
		case older != "": // it ended early: the entry before it did not fit
			byText++
			if before := got; size(es)+len(readAll(text, Query{})[n-len(before)-len(es)-1].Statement) <= budget {
				t.Errorf("a page of %d bytes ended before an entry that fits", size(es))
			}
		}
		got = append(es, got...)
		if q.Before = older; older == "" {
			break
		}
	}
	if !reflect.DeepEqual(got, readAll(text, Query{})) {
		t.Errorf("the pages hold %d entries, the log %d", len(got), n)
	}
	if alone == 0 || byText == 0 || byCount == 0 {
		t.Errorf("not every kind of page was read: %d alone, %d by text, %d by count", alone, byText, byCount)
	}
	if es, err := Read(path, "", 300); err != nil || len(es) != 300 { // the command line prints as many as it was asked for
		t.Errorf("Read: %d entries, %v", len(es), err)
	}
}

// countingFile counts the bytes read, and calls onRead before each read.
type countingFile struct {
	io.ReaderAt
	n      int64
	onRead func()
}

func (c *countingFile) ReadAt(p []byte, off int64) (int, error) {
	if c.onRead != nil {
		c.onRead()
	}
	n, err := c.ReaderAt.ReadAt(p, off)
	c.n += int64(n)
	return n, err
}

func TestReadAuditLogReadsOnlyWhatAPageNeeds(t *testing.T) {
	path := bigLog(t)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	c := &countingFile{ReaderAt: f}
	es, older, err := readPage(c, st.Size(), Query{Limit: 200})
	if err != nil || len(es) != 200 || !strings.Contains(es[199].Statement, "id = 149999 ") || c.n > 3*readBlock {
		t.Errorf("newest 200: %d entries, %d bytes read, %v", len(es), c.n, err)
	}
	c.n = 0
	es, _, err = readPage(c, st.Size(), Query{Limit: 200, Before: older})
	if err != nil || len(es) != 200 || !strings.Contains(es[199].Statement, "id = 149799 ") || c.n > 3*readBlock {
		t.Errorf("the 200 before: %d entries, %d bytes read, %v", len(es), c.n, err)
	}
	es, older, err = ReadPage(path, Query{Connection: "early", Limit: 200}) // all matches are at the start of the file
	if err != nil || len(es) != 10 || older != "" || !strings.Contains(es[0].Statement, "id = 0 ") {
		t.Errorf("matches at the start: %d entries, older %q, %v", len(es), older, err)
	}
	// a line of the file's whole length (a broken log) is read once, not copied again for each block
	junk := &countingFile{ReaderAt: strings.NewReader(strings.Repeat("x", 32<<20))}
	calls := 0
	junk.onRead = func() { calls++ }
	if es, _, err := readPage(junk, 32<<20, Query{Limit: 1}); err != nil || len(es) != 0 || junk.n != 32<<20 || calls > 40 {
		t.Errorf("one long line: %d entries, %d bytes in %d reads, %v", len(es), junk.n, calls, err)
	}
}

func TestReadAuditLogWhileItGrowsAndRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	log := Open(path)
	write := func(i int) {
		if err := log.Write(Entry{Time: time.Unix(int64(i), 0), Statement: fmt.Sprintf("%d %s", i, strings.Repeat("y", 3000))}); err != nil {
			t.Error(err)
		}
	}
	for i := 1; i <= 100; i++ {
		write(i)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	next := 101
	grow := &countingFile{ReaderAt: f, onRead: func() { write(next); next++ }}
	es, older, err := readPage(grow, st.Size(), Query{Limit: 60})
	if err != nil || len(es) != 60 || es[0].Time.Unix() != 41 || es[59].Time.Unix() != 100 || next < 103 {
		t.Fatalf("a growing log: %d entries, %d written meanwhile, %v", len(es), next-101, err)
	}
	// what was added since does not move the older entries
	rest, end, err := ReadPage(path, Query{Limit: 60, Before: older})
	if err != nil || len(rest) != 40 || rest[0].Time.Unix() != 1 || rest[39].Time.Unix() != 40 || end != "" {
		t.Errorf("older entries of a log that grew: %d, %q, %v", len(rest), end, err)
	}
	// after a rotation the place is in another file, whatever its size
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadPage(path, Query{Before: older}); !errors.Is(err, ErrMoved) {
		t.Errorf("no log: %v", err)
	}
	for i := 1000; i < 1100; i++ {
		if i == 1001 || i == 1099 {
			if _, _, err := ReadPage(path, Query{Before: older}); !errors.Is(err, ErrMoved) {
				t.Errorf("a new log: %v", err)
			}
		}
		write(i)
	}
	for _, m := range []string{"x", "0-00000000", "-5-00000000", "12"} {
		if _, _, err := ReadPage(path, Query{Before: m}); !errors.Is(err, ErrBefore) {
			t.Errorf("before %q: %v", m, err)
		}
	}
}
