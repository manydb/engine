package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

func TestM11TriggerEditorMakesTheSameScript(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	ref := db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}
	tr := db.Trigger{Name: "audit", Timing: "AFTER", Event: "INSERT", Statement: "FOR EACH ROW EXECUTE FUNCTION f()"}
	d := h.a.ws().newTriggerEdit(ref, tr)
	d.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	d.Update(tea.KeyPressMsg{Code: tea.KeyLeft}) // AFTER -> BEFORE
	got := d.trigger()
	if got.Timing != "BEFORE" || got.Name != "audit" || got.Event != "INSERT" {
		t.Fatalf("grid fields: %+v", got)
	}
	want := db.TriggerSQL(h.a.ws().caps.Dialect, ref, got)
	n := len(h.a.ws().tabs)
	d.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if len(h.a.ws().tabs) != n+1 {
		t.Fatalf("ctrl+s should open the script tab (%d tabs)", len(h.a.ws().tabs))
	}
	tab, ok := h.a.ws().tab().(*queryTab)
	if !ok || !strings.Contains(tab.ed.Text(), want) || !strings.Contains(want, "BEFORE") {
		t.Errorf("the script tab does not hold the generated trigger SQL:\n tab: %q\nwant: %q", tab.ed.Text(), want)
	}
}

// P1-016: a multi-statement MySQL trigger body stays one CREATE statement.
func TestTriggerSQLMultiStatementMySQL(t *testing.T) {
	s := db.TriggerSQL("mysql", db.ObjRef{Name: "t"}, db.Trigger{Name: "tr", Timing: "BEFORE", Event: "INSERT", Statement: "BEGIN SET @a = 1; SET @b = 2; END"})
	var creates int
	for _, st := range db.Split("mysql", s) {
		if strings.HasPrefix(strings.TrimSpace(st.Text), "CREATE TRIGGER") {
			creates++
			if !strings.Contains(st.Text, "SET @b = 2; END") {
				t.Fatalf("cut body: %q", st.Text)
			}
		}
	}
	if creates != 1 {
		t.Fatalf("script %q", s)
	}
}
