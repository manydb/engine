package ui

import (
	"os"
	"strings"
	"testing"
)

func TestHistoryTroubleOutlivesTheNextToast(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	dir := h.a.d.Hist.Dir
	os.RemoveAll(dir)
	os.WriteFile(dir, nil, 0o600)
	h.a.ws().record("delete from t", "gui", 0, nil)
	if !strings.Contains(h.a.toast, "not written to the history") {
		t.Fatalf("toast %q", h.a.toast)
	}
	h.a.say("saved")
	if !strings.Contains(h.a.toast, "saved") || !strings.Contains(h.a.toast, "not written to the history") || !h.a.toastErr {
		t.Fatalf("wiped by the next one: %q", h.a.toast)
	}
	h.a.ws().record("delete from t", "gui", 0, nil)
	if h.a.say("saved"); h.a.toast != "saved" {
		t.Fatalf("told again: %q", h.a.toast)
	}
}
