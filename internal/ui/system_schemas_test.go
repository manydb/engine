package ui

import (
	"slices"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

func objSchemas(objs []db.Object) []string {
	var out []string
	for _, o := range objs {
		if !slices.Contains(out, o.Schema) {
			out = append(out, o.Schema)
		}
	}
	return out
}

// engine#913: the setting fills the schema picker with the server's own schemas, and nothing else that lists schemas.
func TestSystemSchemasAreOnlyInThePicker(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, lazy := range []bool{true, false} {
			h := newHarness(t, func(_ *config.Connection, c *config.Config) {
				c.Sidebar.LoadSystemSchemas, c.Sidebar.LazyLoad = on, lazy
			})
			h.connect()
			s := h.a.ws().sb
			if !slices.Equal(s.schemas, []string{"public", "app"}) { // drop schema, and where to go after one
				t.Fatalf("on %v: schemas %v", on, s.schemas)
			}
			if got := objSchemas(s.objs); slices.Contains(got, "pg_catalog") {
				t.Fatalf("on %v, lazy %v: objects of %v", on, lazy, got)
			}
			h.pump(s.pickSchema())
			h.want("app")
			if on {
				h.want("pg_catalog")
				h.want("information_schema")
			} else {
				h.wantNot("pg_catalog")
			}
			h.press("esc")
			h.pump(s.dropSchema())
			h.wantNot("pg_catalog")
			h.press("esc")
			h.pump(h.a.ws().pickExportTables(nil))
			h.want("app.customers")
			h.wantNot("pg_catalog")
		}
	}
}

func TestSystemSchemaThatIsOpen(t *testing.T) {
	for _, lazy := range []bool{true, false} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) {
			c.Sidebar.LoadSystemSchemas, c.Sidebar.LazyLoad = true, lazy
		})
		h.connect()
		w := h.a.ws()
		h.pump(w.useSchema("pg_catalog"))
		if got := objSchemas(w.sb.objs); !slices.Contains(got, "pg_catalog") {
			t.Fatalf("lazy %v: the list shows %v", lazy, got)
		}
		ref := db.ObjRef{Schema: "pg_catalog", Name: "customers", Kind: db.KindTable}
		h.pump(w.pickExportTables(&ref))
		h.want("pg_catalog.customers")
	}
}

// The tables of the server are read-only: no edit, no structure change, and no menu entry or key that leads to one.
func TestSystemTableIsReadOnly(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Sidebar.LoadSystemSchemas = true })
	h.connect()
	w := h.a.ws()
	ref := db.ObjRef{Schema: "pg_catalog", Name: "customers", Kind: db.KindTable}
	h.pump(w.openObject(ref, false))
	tab := w.tab().(*tableTab)
	if tab.grid.Editable || !tab.noDesign() {
		t.Error("a table of pg_catalog can be edited")
	}
	if err := tab.readOnly(); err.Error() != db.SystemNote("pg_catalog") {
		t.Errorf("it says %v", err)
	}
	env := w.sb.objectEnv(sbRow{obj: db.Object{ObjRef: ref}})
	for _, c := range []string{"NoEdit", "NoDesign", "NoDrop"} {
		if !env.Caps[c] {
			t.Errorf("the menu goes without %s", c)
		}
	}
	for name, do := range map[string]func(){
		"clone": func() { h.pump(w.sb.cloneDialog(ref)) }, "rename": func() { h.pump(w.sb.renameDialog(ref)) },
		"drop": func() { h.pump(w.sb.adminMany(db.OpDropObject, []db.ObjRef{ref, ref})) }, "import": func() { h.pump(w.importWizard(ref, true)) },
	} {
		if do(); len(h.a.overlays) > 0 {
			t.Errorf("%s asks for more", name)
			h.press("esc")
		}
	}
	h.pump(w.openObject(db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}, false))
	if !w.tab().(*tableTab).grid.Editable {
		t.Error("a table of public cannot be edited")
	}
}

// Completion after "pg_catalog." needs the setting, and a bare word never brings the server's names.
func TestCompletionOfASystemSchema(t *testing.T) {
	for _, on := range []bool{false, true} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Sidebar.LoadSystemSchemas = on })
		h.connect()
		h.run("new_query_tab")
		q := h.a.ws().tab().(*queryTab)
		q.ed.SetText("select * from pg_catalog.")
		h.pump(q.prefetch())
		if _, ok := q.schemaObjs["pg_catalog"]; ok != on {
			t.Errorf("setting %v: names of pg_catalog read: %v", on, ok)
		}
	}
}
