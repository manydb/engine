package menus

import (
	"manydb/internal/backup"
	"manydb/internal/config"
	"manydb/internal/db"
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
	redis := Env{Kind: "database", Caps: map[string]bool{"NoNewDB": true}} // a db index is emptied, not created
	if got := Labels(Database, redis); !reflect.DeepEqual(got, []string{"Open in current tab", "Open in new workspace", "Copy database name", "Drop…"}) {
		t.Errorf("Redis is offered %q", got)
	}
	if got := Labels(SidebarNew, redis); !reflect.DeepEqual(got, []string{"New table…", "New item group…"}) {
		t.Errorf("Redis is offered %q", got)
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

// Oracle's packages, triggers and types are only looked at: what cannot be done to them is not offered.
func TestMenuOfKindsThatAreNotDropped(t *testing.T) {
	caps := func(kind string, noDrop ...db.Kind) map[string]bool {
		return KindCaps(map[string]bool{"Schemas": true, "Triggers": true, "QueryBuilder": true, "NoSchemaDDL": len(noDrop) > 0}, kind, noDrop)
	}
	want := []string{"Open", "Open in new tab", "New table…", "Show DDL", "Copy name", "Copy script: CREATE", "Pin / unpin", "Add to group…"}
	for _, k := range []string{"package", "trigger", "type"} {
		if got := Labels(SidebarObject, Env{Kind: k, Caps: caps(k, db.KindPackage, db.KindTrigger, db.KindType)}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", k, got, want)
		}
	}
	// a type of PostgreSQL can be dropped, but has no rows either
	want = []string{"Open", "Open in new tab", "New table…", "Show DDL", "Copy name", "Copy script: CREATE", "Copy script: DROP", "Delete…", "Pin / unpin", "Mark / unmark", "Add to group…", "New schema…", "Drop schema…"}
	if got := Labels(SidebarObject, Env{Kind: "type", Caps: caps("type")}); !reflect.DeepEqual(got, want) {
		t.Errorf("type:\n got %q\nwant %q", got, want)
	}
}

// Restore opened its form on Redis and was refused after a file was given.
func TestRedisHasABackupAndNoRestore(t *testing.T) {
	c := db.Capabilities{Transactions: true, ProcessList: true, Document: true, Editor: "redis", Dialect: "redis", NoNewDB: true}
	got := Refused(config.Connection{Driver: config.Redis}, c, false)
	if got["restore"] != backup.ErrRedisRestore.Error() || got["backup"] != "" {
		t.Errorf("restore %q, backup %q", got["restore"], got["backup"])
	}
}
