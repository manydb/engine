package menus

import (
	"reflect"
	"testing"
)

func TestHolds(t *testing.T) {
	env := Env{Kind: "view", Caps: map[string]bool{"Schemas": true}}
	got := Labels(SidebarObject, env)
	want := []string{"Open", "Open in new tab", "New table…", "Open structure", "Edit definition", "Show DDL", "Copy name",
		"Copy script: CREATE", "Copy script: DROP", "Export…", "Export several tables…", "Delete…", "Pin / unpin", "Mark / unmark",
		"Add to group…", "Diagram", "Set colour…", "New schema…", "Drop schema…"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("view menu:\n got %q\nwant %q", got, want)
	}
	none := map[string]bool{"NoEdit": true, "NoDesign": true, "NoDrop": true, "NoDatabases": true, "NoBulkUpdate": true}
	if got := Labels(SidebarNew, Env{Caps: none}); !reflect.DeepEqual(got, []string{"New item group…"}) {
		t.Errorf("an engine that can only be read still offers %q", got)
	}
	if got := Labels(Database, Env{Kind: "database", Caps: none}); !reflect.DeepEqual(got, []string{"Open in current tab", "Open in new workspace", "Copy database name"}) {
		t.Errorf("an engine that can only be read still offers %q", got)
	}
	for _, it := range Filter(Grid, Env{Editable: true, Caps: none}) {
		if it.Action == "add_row" || it.Action == "bulk_update" || it.Action == "import" || it.Action == "delete_rows" {
			t.Errorf("a read-only grid offers %s", it.Label)
		}
	}
	for _, l := range Labels(SidebarObject, Env{Kind: "table"}) { // Triggers… needs cap:Triggers
		if l == "Triggers…" {
			t.Fatal("Triggers shown without the capability")
		}
	}
	for name, l := range All() {
		seen := map[string]bool{}
		for _, it := range l {
			if it.Label == "" || it.Action == "" {
				t.Errorf("%s: empty label or action in %+v", name, it)
			}
			if seen[it.Label] {
				t.Errorf("%s: duplicate label %q", name, it.Label)
			}
			seen[it.Label] = true
		}
	}
}

// P2-15: "Rename…" follows Capabilities.RenameDB (Vertica turns it off).
func TestDatabaseRenameNeedsTheCapability(t *testing.T) {
	has := func(env Env) bool {
		for _, l := range Labels(Database, env) {
			if l == "Rename…" {
				return true
			}
		}
		return false
	}
	if has(Env{Kind: "database", Caps: map[string]bool{"RenameDB": false}}) {
		t.Fatal("Rename offered without RenameDB")
	}
	if !has(Env{Kind: "database", Caps: map[string]bool{"RenameDB": true}}) {
		t.Fatal("Rename missing with RenameDB")
	}
}
