package commitlog

import (
	"fmt"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/store"
)

const (
	entriesEach = 20       // a save of more statements is one history entry, with that many of them in its text
	entryBytes  = 32 << 10 // of statements in it
)

// Entries is what the history keeps of a save of stmts, which took dur in all: an entry for each statement, or a single one
// when there are many (generated rows, a pasted sheet). The history holds a fixed number of entries, and one save must not
// push out what somebody typed. e has the fields that are the same for all; e.Original goes with the first entry.
func Entries(lexer string, stmts []db.Statement, dur time.Duration, e store.HistoryEntry) []store.HistoryEntry {
	e.Source = "gui"
	if len(stmts) > entriesEach {
		e.SQL, e.Duration = summary(lexer, stmts), dur
		return []store.HistoryEntry{e}
	}
	out := make([]store.HistoryEntry, len(stmts))
	for i, st := range stmts {
		out[i] = e
		out[i].SQL, out[i].Duration = st.Shown(), dur/time.Duration(len(stmts))
		e.Original = ""
	}
	return out
}

// summary is the count of stmts as a comment, and the first of them as a script.
func summary(lexer string, stmts []db.Statement) string {
	dialect, _, _ := strings.Cut(lexer, "+")
	comment, end := "--", ";\n"
	switch dialect {
	case "mongo":
		comment = "//"
	case "redis":
		comment, end = "#", "\n"
	case "elasticsearch":
		comment, end = "#", "\n\n"
	}
	var b strings.Builder
	n := 0
	for n < entriesEach && (n == 0 || b.Len()+len(stmts[n].Shown()) <= entryBytes) {
		b.WriteString(stmts[n].Shown() + end)
		n++
	}
	return fmt.Sprintf("%s %d statements saved together, the first %d of them:\n%s", comment, len(stmts), n, strings.TrimSpace(b.String()))
}
