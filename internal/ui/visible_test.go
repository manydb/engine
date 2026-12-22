package ui

import (
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/safemode"
)

func TestVisible(t *testing.T) {
	for in, want := range map[string]string{
		"a\x1b[31mb\x07\x7f":            "a␛[31mb␇␡",
		"a\u202eb\u009b":               "a<U+202E>b<U+009B>",
		"select 1\r\n\tfrom t -- é 日本": "select 1\n→from t -- é 日本",
		"👩\u200d💻":                     "👩\u200d💻",
	} {
		if got := visible(in); got != want {
			t.Errorf("visible(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every way a statement is shown for a decision draws its control characters.
func TestDecisionsShowControlCharacters(t *testing.T) {
	d := &confirmDlg{title: "Drop a\x1b[31mb?", lines: []string{"UPDATE t SET a = 1 -- \x1b[31mx"}, yes: "Send"}
	h := newHarness(t, nil)
	h.connect()
	th := h.a.th
	w := h.a.ws()
	w.level, w.o.Password = safemode.Safe1, "pw"
	w.gate([]db.Statement{{Text: "UPDATE t SET a = 1 -- \x1b[31mx"}}, nil)
	pw := h.a.overlays[len(h.a.overlays)-1].View(th, 100, 30)
	for name, out := range map[string]string{"confirm": d.View(th, 100, 30), "password": pw, "preview": strings.Join(sqlLines("-- \x1b[31mx"), "\n")} {
		if strings.Contains(out, "\x1b[31m") || !strings.Contains(stripANSI(out), "␛[31mx") {
			t.Errorf("%s: %q", name, out)
		}
	}
	if out := stripANSI(d.View(th, 100, 30)); !strings.Contains(out, "Drop a␛[31mb?") {
		t.Errorf("title: %q", out)
	}
}
