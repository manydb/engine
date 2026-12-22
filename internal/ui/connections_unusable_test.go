package ui

import (
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
)

// An entry this version cannot use does not get in the way of the others, can be deleted, and says why it does not open.
func TestUnusableConnectionInTheList(t *testing.T) {
	h := newHarness(t, nil)
	entry := "[[connection]]\nname = \"future\"\ndriver = \"newdb\"\nhost = \"h\"\npassword = \"ask\"\n"
	if err := os.WriteFile(h.a.d.ConnPath, []byte("[[connection]]\nname = \"shop\"\ndriver = \"postgres\"\nhost = \"h\"\n"+entry), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if h.a.d.Conns, err = config.LoadConnections(h.a.d.ConnPath); err != nil {
		t.Fatal(err)
	}
	future := h.a.d.Conns[1]
	ask := askSecret
	askSecret = func(config.Connection) (string, error) { t.Error("asked for the password"); return "", nil }
	defer func() { askSecret = ask }()
	if _, err := DefaultConnect(t.Context(), future); err == nil || !strings.Contains(err.Error(), `"future" is unusable: driver "newdb" is not supported`) {
		t.Fatalf("open: %v", err)
	}
	w := h.a.welcome
	at := func(name string) {
		t.Helper()
		for i := range 20 {
			w.sel = i
			if r, ok := w.current(); ok && r.conn.Name == name {
				return
			}
		}
		t.Fatalf("no row for %s", name)
	}
	at("shop")
	h.press("e")
	setField(t, h, "host", "h2")
	h.press("enter")
	saved, err := config.LoadConnections(h.a.d.ConnPath)
	if err != nil || len(saved) != 2 || saved[0].Host != "h2" || !config.SameSaved(saved[1], future) || h.a.d.Conns[1].Unusable == "" {
		t.Fatalf("saving another: %v %+v", err, saved)
	}
	at("future")
	h.press("c") // a copy is a new entry: refused, as in the browser
	if len(h.a.d.Conns) != 2 {
		t.Fatalf("copied: %+v", h.a.d.Conns)
	}
	h.want("unknown driver")
	// a delete that cannot be saved leaves it in the list
	b, _ := os.ReadFile(h.a.d.ConnPath)
	os.WriteFile(h.a.d.ConnPath, append(b, "new_setting = 1\n"...), 0o600)
	h.press("d")
	h.press("y")
	if len(h.a.d.Conns) != 2 {
		t.Fatalf("shown as deleted: %+v", h.a.d.Conns)
	}
	os.WriteFile(h.a.d.ConnPath, b, 0o600)
	h.a.overlays = nil
	at("future")
	h.press("d")
	h.press("y")
	if saved, err := config.LoadConnections(h.a.d.ConnPath); err != nil || len(saved) != 1 || saved[0].Name != "shop" {
		t.Fatalf("delete: %v %+v", err, saved)
	}
}
