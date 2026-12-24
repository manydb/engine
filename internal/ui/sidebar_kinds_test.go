package ui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/menus"
	"manydb/internal/websrc"
)

// Oracle's packages and triggers have sections of their own, and open as their source.
func TestSidebarPackagesAndTriggers(t *testing.T) {
	h := newHarness(t, nil)
	for _, o := range []struct {
		name string
		kind db.Kind
	}{{"addr", db.KindType}, {"audit", db.KindTrigger}, {"billing", db.KindPackage}, {"customers", db.KindTable}} {
		h.fake.objs = append(h.fake.objs, db.Object{ObjRef: db.ObjRef{Schema: "public", Name: o.name, Kind: o.kind}})
	}
	h.connect()
	var heads []string
	sb := h.a.ws().sb
	for _, r := range sb.rows() {
		if r.kind == sbHeader && r.text != "" {
			heads = append(heads, r.text)
		}
	}
	if got := strings.Join(heads, " "); !strings.HasSuffix(got, "Tables Packages Triggers Types") {
		t.Errorf("sections %q", got)
	}
	h.pump(h.a.ws().openObject(db.ObjRef{Schema: "public", Name: "billing", Kind: db.KindPackage}, false))
	if d, ok := h.a.overlays[len(h.a.overlays)-1].(*textViewDlg); !ok || d.title != "billing" {
		t.Errorf("a package opens as its source: %+v", h.a.overlays)
	}
}

// Both sidebars have the same sections in the same order.
func TestParitySidebarSections(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(websrc.Dir(t, "../.."), "src", "components", "sidebar", "Sidebar.tsx"))
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^const KINDS: .*$`).FindString(string(b))
	pairs := regexp.MustCompile(`\['(\w+)', '([^']+)'\]`).FindAllStringSubmatch(line, -1)
	if len(pairs) != len(sectionTitle) {
		t.Errorf("the web has %d sections, the terminal %d", len(pairs), len(sectionTitle))
	}
	for i, p := range pairs {
		k := db.Kind(p[1])
		if sectionTitle[k] != p[2] {
			t.Errorf("%s: %q in the web, %q in the terminal", k, p[2], sectionTitle[k])
		}
		if i > 0 && kindOrder(db.Kind(pairs[i-1][1])) >= kindOrder(k) {
			t.Errorf("%s comes before %s in the web only", pairs[i-1][1], k)
		}
	}
}

// Every entry of the menu on a package, trigger or type of Oracle does something.
func TestMenusOfPackagesTriggersAndTypes(t *testing.T) {
	kinds := []db.Kind{db.KindPackage, db.KindTrigger, db.KindType}
	for _, kind := range kinds {
		h := newHarness(t, nil)
		x := db.Object{ObjRef: db.ObjRef{Schema: "public", Name: "x", Kind: kind}}
		h.fake.objs = []db.Object{{ObjRef: db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}}, x}
		h.connect()
		w := h.a.ws()
		w.caps.Dialect, w.caps.Schemas, w.caps.NoSchemaDDL, w.caps.NoDropKinds = "oracle", true, true, kinds
		w.sb.selectID(rowID(sbRow{kind: sbObject, obj: x}))
		r, ok := w.sb.current()
		if !ok || r.obj.Kind != kind {
			t.Fatalf("%s is not selected: %+v", kind, r)
		}
		for _, it := range menus.Filter(menus.SidebarObject, w.sb.objectEnv(r)) {
			h.a.toast, h.a.toastErr = "", false
			h.pump(w.sb.objectAction(it.Action, r))
			if h.a.toastErr || strings.Contains(h.a.toast, "cannot") || strings.Contains(h.a.toast, "only ") || strings.Contains(h.a.toast, "not available") {
				t.Errorf("%s, %s: %s", kind, it.Label, h.a.toast)
			}
			for len(h.a.overlays) > 0 {
				h.press("esc")
			}
			w.focusSB = true
		}
		h.a.toast = ""
		w.sb.selectID(rowID(r))
		h.pump(w.sb.adminOp(db.OpDropObject)) // its key
		if !strings.Contains(h.a.toast, "cannot drop a "+string(kind)) || len(h.a.overlays) > 0 {
			t.Errorf("%s: the key of Delete says %q", kind, h.a.toast)
		}
	}
}

// A trigger can have the name of a table: marks, pins and Delete tell them apart.
func TestTriggerNamedLikeATable(t *testing.T) {
	h := newHarness(t, nil)
	table := db.Object{ObjRef: db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}}
	trigger := db.Object{ObjRef: db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTrigger}}
	h.fake.objs = []db.Object{table, trigger}
	if a, b := objKey(table.ObjRef), objKey(trigger.ObjRef); a != "public.customers" || b != "public.customers (trigger)" { // the web's keyOf writes the same into the shared state
		t.Errorf("keys %q %q", a, b)
	}
	h.connect()
	sb := h.a.ws().sb
	sb.selectID(rowID(sbRow{kind: sbObject, obj: table}))
	h.pump(sb.toggleMark())
	if refs := sb.markedRefs(); len(refs) != 1 || refs[0] != table.ObjRef {
		t.Fatalf("marked %+v", refs)
	}
	h.pump(sb.adminOp(db.OpDropObject))
	setField(t, h, "confirm", "customers")
	h.press("enter")
	if len(h.fake.applied) != 1 || len(h.fake.applied[0]) != 1 {
		t.Errorf("applied %+v", h.fake.applied)
	}
	sb.selectID(rowID(sbRow{kind: sbObject, obj: table}))
	h.pump(sb.togglePin())
	n := 0
	for _, r := range sb.rows() {
		if r.kind == sbObject && r.star {
			if n++; r.obj.Kind != db.KindTable {
				t.Errorf("the pinned table is shown as %+v", r.obj)
			}
		}
	}
	if n != 2 { // under Pinned and in its own section
		t.Errorf("%d rows with a star", n)
	}
}
