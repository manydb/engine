package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/importer"
)

func TestImportMappingRejectsTwoColumnsOntoOne(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.a.ws().mapColumns("f.csv", importer.Options{Table: db.ObjRef{Name: "t"}}, []string{"email", "name"}, nil, []string{"name", "email"})
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	if err := f.validate(map[string]string{"0": "name", "1": "name"}); err == nil || !strings.Contains(err.Error(), "email") {
		t.Fatalf("duplicate target accepted: %v", err)
	}
	if err := f.validate(map[string]string{"0": "email", "1": "(skip)"}); err != nil {
		t.Fatal(err)
	}
}

// P2-48 / P2-59: the import dialog has the NULL-handling fields.
func TestTUI1ImportDialogHasNullFields(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.run("import")
	seen := map[string]string{}
	for _, fl := range h.a.overlays[len(h.a.overlays)-1].(*formDlg).fields {
		seen[fl.Key] = fl.Label
	}
	if seen["nullas"] != "NULL as" || seen["emptynull"] != "Empty is NULL" || seen["keepquote"] != "Keep formula apostrophe" {
		t.Fatalf("fields %v", seen)
	}
	_ = os.Stdout
}

func TestTUI3ImportNullAsHint(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.run("import")
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	for _, fl := range f.fields {
		if fl.Key == "nullas" {
			if !strings.Contains(fl.Hint, "[csv] null_as") {
				t.Fatalf("hint %q", fl.Hint)
			}
			return
		}
	}
	t.Fatal("no nullas field")
}

func TestM2ImportCSVRunsInserts(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	path := filepath.Join(t.TempDir(), "in.csv")
	os.WriteFile(path, []byte("id,name\n9,Zed\n"), 0o644)
	h.prefix("I")
	h.want("Import data")
	setField(t, h, "path", path)
	h.press("enter")
	h.want("Column mapping")
	h.press("enter")
	h.want("processed 1 rows")
	if len(h.fake.applied) == 0 {
		t.Fatal("nothing was applied")
	}
}

func TestImportOfFilesThatDoNotFit(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	try := func(name, text string) {
		t.Helper()
		writeTo(t, filepath.Join(home, name), text, 0o644)
		h.prefix("I")
		setField(t, h, "path", "~/"+name)
		if strings.HasSuffix(name, ".sql") {
			for _, fl := range h.a.overlays[len(h.a.overlays)-1].(*formDlg).fields {
				if fl.Key == "source" {
					fl.Value = "sql"
				}
			}
		}
		h.press("enter")
	}
	try("empty.csv", "")
	h.want("the file is empty")
	h.press("esc")
	try("header.csv", "id,name\n")
	h.want("no rows")
	h.press("esc")
	try("other.csv", "foo,bar\n1,2\n")
	h.want("Skipped, customers has no column of that name: foo, bar")
	h.press("right") // foo gets the first column of the table: the line is about bar now (#862)
	h.want("has no column of that name: bar")
	h.press("down", "right", "right")
	h.wantNot("Skipped")
	h.press("left", "left", "up", "left")
	h.want("has no column of that name: foo, bar")
	h.press("enter")
	h.want("every file column is skipped")
	if len(h.fake.applied) != 0 {
		t.Fatalf("applied %+v", h.fake.applied)
	}
	h.press("esc")
	try("some.sql", "INSERT INTO a VALUES (1);\nINSERT INTO b VALUES (2);\n")
	h.want("statements of some.sql") // the fake does not count them
}

// #807: a file with semicolons puts its delimiter in the field and says so; the second Enter goes on with what is there.
func TestImportOffersTheDelimiter(t *testing.T) {
	for name, file := range map[string]string{"cannot be read": "name;email\n1;\"a, b\"\n", "one column": "name;email\n1;a\n"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f.csv")
			if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, back := range []bool{false, true} {
				h := newHarness(t, nil)
				h.connect()
				h.openCustomers()
				h.run("import")
				f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
				h.typeText(path)
				h.press("enter")
				if !strings.Contains(f.err, `Read with the delimiter ","`) || f.values()["delim"] != ";" || len(h.a.overlays) != 1 {
					t.Fatalf("%q, delimiter %q", f.err, f.values()["delim"])
				}
				if back {
					for _, fl := range f.fields {
						if fl.Key == "delim" {
							fl.Value, fl.edit = ",", newLine(",")
						}
					}
				}
				h.press("enter")
				top := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
				switch {
				case !back && (top == f || top.fields[0].Kind != fHeading):
					t.Fatalf("the file is not read with the new delimiter: %s", f.err)
				case back && f.values()["delim"] != ",":
					t.Fatal("the user's own delimiter was changed again")
				case back && name == "cannot be read" && (top != f || !strings.Contains(f.err, "bare") || !strings.Contains(f.err, "separated by")):
					t.Fatalf("the error does not name the delimiter: %s", f.err)
				}
			}
		})
	}
}
