package ui

import (
	"strings"
	"testing"

	"manydb/internal/menus"
)

// Every entry of the result menu does something or says why not, whatever the result is.
func TestEveryEntryOfTheResultMenuAnswers(t *testing.T) {
	for _, c := range []struct {
		name, sql string
		empty     bool
		look      string // what Quick look leads to
	}{
		{"editable", "select * from customers", false, "Quick look: id"},
		{"read only", "select name from customers", false, "Quick look: n"},
		{"editable, no rows", "select * from customers", true, "this result has no rows"},
		{"a message", "update customers set name = 'x'", false, "this result has no rows"},
	} {
		for _, it := range menus.Result {
			h := newHarness(t, nil)
			if c.empty {
				h.fake.rows = nil
			}
			h.connect()
			queryResult(h, c.sql)
			h.a.overlays = nil // the question before a write
			q := h.queryTab()
			rv := q.curResult()
			if rv == nil {
				t.Fatalf("%s: no result:\n%s", c.name, h.screen())
			}
			if it.When == "editable" && q.editableResult() == nil {
				continue
			}
			h.pump(q.resultMenu())
			menu := h.a.overlays[len(h.a.overlays)-1].(*pickerDlg)
			state := func() string { return h.a.toast + q.View(h.a.th, 100, 30) }
			for _, row := range menu.items {
				if row.Value.(menus.Item).Action != it.Action {
					continue
				}
				h.a.overlays, h.a.toast = nil, ""
				before := state()
				h.pump(menu.onPick(row, false))
				if strings.Contains(h.a.toast, "nothing to do here") || len(h.a.overlays) == 0 && state() == before {
					t.Errorf("%s, %s: nothing happens (%q)", c.name, it.Label, h.a.toast)
				}
				if it.Action == "quick_look" && !strings.Contains(h.a.toast+h.screen(), c.look) {
					t.Errorf("%s: quick look: %q\n%s", c.name, h.a.toast, h.screen())
				}
			}
		}
	}
}
