package commitlog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

// History is what the history keeps of a commit of stmts on sess, which took dur and ended with err: every statement when it went
// through, only the ones that are saved when it broke off half way, and the others too, as not confirmed, when the server did not
// answer. rows is the record that Before started; it is completed here.
func History(ctx context.Context, sess db.Session, stmts []db.Statement, dur time.Duration, rows *Record, err error) []store.HistoryEntry {
	entries := func(stmts []db.Statement, rows *Record, e store.HistoryEntry) []store.HistoryEntry {
		if len(stmts) == 0 {
			return nil
		}
		e.Database = sess.CurrentDatabase()
		if e.Original = rows.String(); e.Original != "" {
			b := make([]byte, 6)
			rand.Read(b)
			e.Commit = hex.EncodeToString(b)
		}
		return Entries(sess.Caps().Lexer(), stmts, dur, e)
	}
	if err == nil {
		rows.After(ctx, sess)
		return entries(stmts, rows, store.HistoryEntry{})
	}
	var saved, rest []db.Statement
	done := db.Done(err)
	for i, st := range stmts {
		if done[i] {
			saved = append(saved, st)
		} else {
			rest = append(rest, st)
		}
	}
	changes := db.SavedChanges(stmts, err)
	kept := rows.only(func(i int) bool { return i < len(changes) && changes[i] })
	kept.After(ctx, sess)
	out := entries(saved, kept, store.HistoryEntry{Partial: true})
	if db.OutcomeUnknown(err) {
		out = append(out, entries(rest, rows.only(func(i int) bool { return i >= len(changes) || !changes[i] }), store.HistoryEntry{Unknown: true})...)
	}
	return out
}

// only is the record of the changes that keep says yes to, by their place in the commit; nil when there are none.
func (r *Record) only(keep func(i int) bool) *Record {
	if r == nil {
		return nil
	}
	out := &Record{Version: r.Version}
	for i, row := range r.Rows {
		if keep(i) {
			out.Rows = append(out.Rows, row)
		}
	}
	for i := range r.More { // the ones past the limit are the last ones
		if keep(len(r.Rows) + i) {
			out.More++
		}
	}
	if len(out.Rows)+out.More == 0 {
		return nil
	}
	return out
}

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
