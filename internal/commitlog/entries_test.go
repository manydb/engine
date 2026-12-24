package commitlog

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/store"
)

func TestEntriesOfASave(t *testing.T) {
	many := func(n int, text string) []db.Statement {
		out := make([]db.Statement, n)
		for i := range out {
			out[i].Text = fmt.Sprintf(text, i)
		}
		return out
	}
	base := store.HistoryEntry{Database: "shop", Original: "{}", Commit: "c"}
	es := Entries("sqlite", many(20, "DELETE FROM t WHERE id = %d"), 20*time.Second, base)
	if len(es) != 20 || es[3].SQL != "DELETE FROM t WHERE id = 3" || es[3].Duration != time.Second || es[0].Original != "{}" || es[1].Original != "" || es[19].Commit != "c" || es[19].Source != "gui" {
		t.Errorf("a small save: %d entries, %+v", len(es), es[0])
	}
	for lexer, c := range map[string]struct{ text, first string }{
		"sqlite":            {"DELETE FROM t WHERE id = %d", "-- 5000 statements saved together, the first 20 of them:\nDELETE FROM t WHERE id = 0;\nDELETE"},
		"mysql+nobackslash": {"DELETE FROM t WHERE id = %d", "-- 5000"},
		"mongo":             {"db.t.deleteOne({_id: %d})", "// 5000"},
		"redis":             {"DEL k%d", "# 5000"},
		"influxql":          {"INSERT m v=%d", "-- 5000"},
		"elasticsearch":     {"DELETE /t/_doc/%d", "# 5000"},
	} {
		es := Entries(lexer, many(5000, c.text), time.Second, base)
		if len(es) != 1 || es[0].Duration != time.Second || es[0].Original != "{}" || !strings.HasPrefix(es[0].SQL, c.first) {
			t.Fatalf("%s: %d entries, %+v", lexer, len(es), es[0])
		}
		got := db.Split(lexer, es[0].SQL) // the entry runs as a script
		if len(got) != 20 || !strings.HasSuffix(got[19].Text, strings.TrimSuffix(fmt.Sprintf(c.text, 19), ")")) && !strings.HasSuffix(got[19].Text, fmt.Sprintf(c.text, 19)) {
			t.Errorf("%s: %d statements, the last %q", lexer, len(got), got[len(got)-1].Text)
		}
	}
	long := many(30, strings.Repeat("x", 20<<10)+"%d")
	if es := Entries("sqlite", long, 0, base); !strings.HasPrefix(es[0].SQL, "-- 30 statements saved together, the first 1 of them:\n") || len(es[0].SQL) > 21<<10 {
		t.Errorf("long statements: %d bytes, %.80s", len(es[0].SQL), es[0].SQL)
	}
}
