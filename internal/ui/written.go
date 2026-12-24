// written.go: which open tables a write from somewhere else in the workspace reached.

package ui

import (
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// oneTable matches the tabs of ref. The kind does not count: an undo knows only that it is a table.
func oneTable(ref db.ObjRef) func(db.ObjRef) bool {
	return func(o db.ObjRef) bool { return o.Schema == ref.Schema && o.Name == ref.Name }
}

func anyTable(db.ObjRef) bool { return true }

// mayBeSaved says whether something of stmts is, or may be, saved after they ended with err.
func mayBeSaved(sess db.Session, stmts []db.Statement, err error) bool {
	return err == nil || db.SavedChanges(stmts, err) != nil || db.MayBePartial(sess, stmts, err) || db.OutcomeUnknown(err)
}

// names says whether text has name in it as a whole word.
func names(text, name string) bool {
	text, name = strings.ToLower(text), strings.ToLower(name)
	part := func(r rune) bool { return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	for from := 0; name != ""; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			return false
		}
		i += from
		before, after := []rune(text[max(0, i-4):i]), []rune(text[i+len(name):min(len(text), i+len(name)+4)])
		if (len(before) == 0 || !part(before[len(before)-1])) && (len(after) == 0 || !part(after[0])) {
			return true
		}
		from = i + len(name)
	}
	return false
}

// noteWrite remembers a statement that may have written. The other tabs hear of it when the run is over and, in a transaction,
// when that has ended: until then the rows are as they were for them.
// shortcut: tables that a trigger, a cascade or a procedure writes to are not named in the statement, and are not read again.
func (t *queryTab) noteWrite(m queryDoneMsg) {
	lexer := t.lexer()
	if db.TxVerb(t.ws.caps.Dialect, m.stmt.Text) < 0 && !db.IsCommit(lexer, m.stmt.Text) {
		t.writes = nil // rolled back
		return
	}
	if !db.IsReadOnly(lexer, m.stmt.Text) {
		t.writes = append(t.writes, m.stmt.Text)
	}
}

func (t *queryTab) tellWrites() tea.Cmd {
	if len(t.writes) == 0 || t.running || t.inTx {
		return nil
	}
	texts := t.writes
	t.writes = nil
	return t.ws.rowsChanged(nil, func(ref db.ObjRef) bool {
		for _, s := range texts {
			if names(s, ref.Name) {
				return true
			}
		}
		return false
	})
}
