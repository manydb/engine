package guard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// bigLog writes a log of about 62 MB, near the size it is rotated at. The first ten entries are on the connection "early".
func bigLog(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "audit.log")
	f, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	for i := 0; i < 150_000; i++ {
		conn := "shop"
		if i < 10 {
			conn = "early"
		}
		enc.Encode(Entry{Time: t0.Add(time.Duration(i) * time.Second), UI: "tui", User: "ann", Connection: conn, Driver: "postgres", Database: "shop", Action: "exec",
			Statement: fmt.Sprintf("SELECT * FROM orders WHERE id = %d AND note <> '%s'", i, strings.Repeat("x", 180)), OK: true, Millis: 3, Rows: 1})
	}
	if st, err := f.Stat(); err != nil || st.Size() < 55<<20 {
		tb.Fatalf("the log is too small: %v %v", st, err)
	}
	return path
}

// The newest 200 entries of a large log are read from its end; a filter whose matches are all at the start, and
// all entries, have to go through the whole file.
func BenchmarkReadAuditLog(b *testing.B) {
	path := bigLog(b)
	for _, c := range []struct {
		name, filter string
		limit, want  int
	}{{"newest200", "", 200, 200}, {"newest2000", "", 2000, 2000}, {"filterAtStart", "early", 200, 10}, {"all", "", 0, 150_000}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if es, err := Read(path, c.filter, c.limit); err != nil || len(es) != c.want {
					b.Fatalf("%d entries, %v", len(es), err)
				}
			}
		})
	}
}
