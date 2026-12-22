package ui

import (
	"slices"
	"testing"

	"manydb/internal/config"
)

func TestM6CloseOtherConnections(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.pump(h.a.openConnection(h.a.d.Conns[0]))
	if len(h.a.wss) != 2 {
		t.Fatalf("workspaces %d", len(h.a.wss))
	}
	h.run("close_other_connections")
	h.press("y")
	if len(h.a.wss) != 1 || h.a.active != 0 {
		t.Fatalf("workspaces %d active %d", len(h.a.wss), h.a.active)
	}
}

// The form leaves out the login fields an engine has no use for, as the web does.
func TestFormFieldsOfHostedEngines(t *testing.T) {
	h := newHarness(t, nil)
	h.want("1 connection ")
	for driver, gone := range map[string][]string{config.Turso: {"User ", "Port "}, config.LibSQL: {"User "}, config.Athena: {"Port "}, config.Elastic: {"Database "}, config.InfluxDB: nil} {
		h.pump(h.a.welcome.form(config.Connection{Driver: driver}, -1))
		f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
		for i, fl := range f.fields {
			for _, l := range []string{"User ", "Port ", "Database "} {
				if fl.Label+" " == l && f.visible(i) == slices.Contains(gone, l) {
					t.Errorf("%s: field %s visible: %v", driver, l, f.visible(i))
				}
			}
		}
		h.press("esc")
	}
}
