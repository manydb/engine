package ui

import (
	"testing"

	"manydb/internal/config"
)

// A saved query that something else changed is not overwritten by the auto-save of a tab without asking.
func TestAutoSaveAsksWhenTheQueryChanged(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveQueries = true })
	h.connect()
	st := h.a.d.Queries
	stored := func() string { q, _ := st.Read("daily.sql"); return q.SQL }
	open := func() {
		q, err := st.Save("", "daily", nil, "select 1")
		if err != nil {
			t.Fatal(err)
		}
		h.pump(h.a.ws().openSaved(q))
		h.typeText("9") // saved: the file is what the tab wrote
		if stored() != "9select 1" {
			t.Fatalf("auto-save: %q", stored())
		}
		if err := st.Update("daily.sql", "select 'theirs'"); err != nil {
			t.Fatal(err)
		}
		h.typeText("8")
		h.want("has another text now")
		if stored() != "select 'theirs'" {
			t.Fatalf("overwritten: %q", stored())
		}
	}
	open()
	h.press("n")
	h.want("no longer writes to daily")
	h.typeText("7")
	if stored() != "select 'theirs'" || h.queryTab().ed.Text() != "987select 1" {
		t.Fatalf("after No: %q, tab %q", stored(), h.queryTab().ed.Text())
	}
	open()
	h.press("y")
	h.typeText("7")
	if stored() != "987select 1" {
		t.Fatalf("after Yes: %q", stored())
	}
}
