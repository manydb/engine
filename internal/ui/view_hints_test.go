package ui

import (
	"strings"
	"testing"

	"manydb/internal/keymap"
)

// TestReadOnlyViewsOfferTheirOwnKeys (#472): DDL, Json and Tree counted as the structure editor, so the status line, the key
// panel and the help offered edit, add and commit where none of them does anything.
func TestReadOnlyViewsOfferTheirOwnKeys(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.document = true
	h.connect()
	h.openCustomers()
	for _, c := range []struct{ key, label, hints string }{
		{"alt+d", "DDL", "j/k scroll c copy"},
		{"J", "JSON", "j/k scroll c copy"},
		{"T", "TREE", "↵ fold E/C expand/collapse all"},
	} {
		h.prefix(c.key)
		if got := h.a.ws().focusLabel(); got != c.label {
			t.Errorf("%s: the status line says %q", c.label, got)
		}
		if got := strings.Join(h.a.contextHintPairs(), " "); !strings.HasPrefix(got, c.hints+" ") || strings.Contains(got, "edit") || strings.Contains(got, "commit") {
			t.Errorf("%s: hints %q", c.label, got)
		}
		h.press("ctrl+d")
		h.wantNot("add column / index")
		h.press("?")
		for _, r := range h.a.overlays[0].(*helpDlg).rows {
			if r.ctx == keymap.Structure {
				t.Errorf("%s: the help lists %q, which does nothing here", c.label, r.desc)
			}
		}
		h.press("esc")
	}
	h.prefix(")")
	if got := h.a.ws().focusLabel(); got != "STRUCTURE" {
		t.Errorf("structure: %q", got)
	}
	h.press("ctrl+d")
	h.want("add column / index")
	h.press("esc")
}
