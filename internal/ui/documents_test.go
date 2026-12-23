package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openForm(t *testing.T, h *harness) *formDlg {
	t.Helper()
	f, ok := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	if !ok {
		t.Fatalf("no form is open:\n%s", h.screen())
	}
	return f
}

// The import dialog of a document engine, from the file to the statements: a field the collection does not show yet was
// mapped to "(skip)" with no way to keep it.
func TestImportKeepsNewFieldsOnDocumentEngines(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.dialect, h.fake.document = "mongo", true
	h.connect()
	h.openCustomers()
	file := filepath.Join(t.TempDir(), "people.json")
	if err := os.WriteFile(file, []byte(`[{"id":7,"zip":"0150"},{"Name":"Z","in":{"b":1,"a":2}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.run("import")
	f := openForm(t, h)
	v := map[string]string{}
	for _, fl := range f.fields {
		v[fl.Key] = fl.Value
		if fl.Key == "create" && fl.Show(map[string]string{"source": "json"}) {
			t.Error(`"Create the table" is offered: MongoDB cannot create one from a column list`)
		}
	}
	v["path"], v["source"], v["create"] = file, "json", "true"
	if err := verified(f, v); err != nil {
		t.Fatal(err)
	}
	h.pump(f.onSubmit(v))
	m := openForm(t, h)
	choice := map[string]string{}
	for _, fl := range m.fields {
		if fl.Kind == fChoice {
			choice[fl.Label] = fl.Value
			v[fl.Key] = fl.Value
			if strings.Join(fl.Options, ",") != map[string]string{"id": "(skip),id,name,email", "zip": "(skip),id,name,email,zip", "Name": "(skip),id,name,email,Name", "in": "(skip),id,name,email,in"}[fl.Label] {
				t.Errorf("choices for %s: %v", fl.Label, fl.Options)
			}
		}
	}
	if len(choice) != 4 || choice["zip"] != "zip" || choice["Name"] != "Name" || choice["in"] != "in" || choice["id"] != "id" {
		t.Fatalf("defaults: %v", choice)
	}
	if err := m.validate(v); err != nil {
		t.Fatal(err)
	}
	h.pump(m.onSubmit(v))
	h.want("processed 2 rows")
	h.fake.mu.Lock()
	defer h.fake.mu.Unlock()
	if len(h.fake.applied) != 1 || len(h.fake.applied[0]) != 2 {
		t.Fatalf("applied %v", h.fake.applied)
	}
	for i, want := range []string{`INSERT INTO "customers" ("id", "zip") VALUES`, `INSERT INTO "customers" ("Name", "in") VALUES`} {
		if got := strings.ReplaceAll(h.fake.applied[0][i].Text, `"public".`, ""); !strings.HasPrefix(got, want) {
			t.Errorf("statement %d = %s, want %s…", i, got, want)
		}
	}
}

// The page export of the terminal wrote cell text where its other exports, and the web, write whole documents.
func TestPageExportWritesDocuments(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.dialect, h.fake.document = "mongo", true
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	doc := `{"_id":{"$oid":"507f1f77bcf86cd799439011"}}`
	tab.docs = []string{doc, doc, doc}
	out := filepath.Join(t.TempDir(), "p.json")
	export := func() string {
		t.Helper()
		h.run("export")
		f := openForm(t, h)
		v := map[string]string{}
		for _, fl := range f.fields {
			v[fl.Key] = fl.Value
		}
		v["path"], v["format"], v["page"] = out, "json", "true"
		h.a.overlays = h.a.overlays[:len(h.a.overlays)-1]
		h.pump(f.onSubmit(v))
		h.want("exported")
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		os.Remove(out)
		return string(b)
	}
	if got := export(); strings.Count(got, doc) != 3 {
		t.Errorf("page export: %s", got)
	}
	tab.grid.SetCell("changed") // an unsent edit is only in the cells
	if got := export(); strings.Contains(got, "$oid") || !strings.Contains(got, "changed") {
		t.Errorf("page export with an unsent edit: %s", got)
	}
}
