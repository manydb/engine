package db

import (
	"fmt"
	"strings"
	"testing"
)

// splitScript is n statements the way a seed script has them: a comment line, then a statement on its own line.
func splitScript(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "-- row %d\nINSERT INTO customers (id, name, note) VALUES (%d, 'name %d', 'it''s; a note');\n", i, i, i)
	}
	return b.String()
}

// One iteration splits a 5,000-statement script, which is what the editor does after every change to such a file.
func BenchmarkSplitScript(b *testing.B) {
	text := splitScript(5000)
	for _, d := range []string{"postgres", "mysql", "sqlite"} {
		b.Run(d, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for b.Loop() {
				if n := len(Split(d, text)); n != 5000 {
					b.Fatalf("%d statements", n)
				}
			}
		})
	}
}

// A statement without a label costs the splitter no regular expression and no token list: allocations stay at a
// handful per statement however long the script is.
func TestSplitAllocationsPerStatement(t *testing.T) {
	const n = 2000
	text := splitScript(n)
	for _, d := range []string{"postgres", "mysql", "clickhouse", "duckdb"} {
		per := testing.AllocsPerRun(5, func() { Split(d, text) }) / n
		// 1.0 here; 1.8 under the race detector, where sync.Pool (the regular expression in mayHaveBody takes its
		// machine from one) drops entries at random. It was 16.
		if per > 4 {
			t.Errorf("%s: %.1f allocations per statement, want at most 4", d, per)
		}
	}
}
