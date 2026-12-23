package oracle

import (
	"errors"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/menus"
)

// Packages, triggers and types are listed, and their source can be read and run again.
func TestIntegrationPackagesTriggersTypes(t *testing.T) {
	s := open(t, nil)
	drop := func() {
		for _, st := range []string{"DROP PACKAGE manydb_pkg", "DROP TRIGGER books", "DROP TYPE manydb_point", "DROP TYPE manydb_list", "DROP TABLE manydb_coll PURGE"} {
			s.Exec(ctx, st, 0)
		}
	}
	drop()
	t.Cleanup(drop)
	for _, st := range db.Split("oracle", `CREATE OR REPLACE PACKAGE manydb_pkg AS
  TYPE names IS TABLE OF VARCHAR2(10); -- becomes a type of the server's own when it is used in SQL
  FUNCTION twice(n NUMBER) RETURN NUMBER;
  FUNCTION all_names RETURN names PIPELINED;
END;
/
CREATE OR REPLACE PACKAGE BODY manydb_pkg AS
  FUNCTION twice(n NUMBER) RETURN NUMBER IS BEGIN RETURN n * 2; END;
  FUNCTION all_names RETURN names PIPELINED IS BEGIN PIPE ROW ('a'); RETURN; END;
END;
/
CREATE OR REPLACE TYPE manydb_point AS OBJECT (x NUMBER, y NUMBER, MEMBER FUNCTION len RETURN NUMBER);
/
CREATE OR REPLACE TYPE BODY manydb_point AS
  MEMBER FUNCTION len RETURN NUMBER IS BEGIN RETURN SQRT(x * x + y * y); END;
END;
/
CREATE OR REPLACE TYPE manydb_list AS TABLE OF NUMBER;
/
CREATE OR REPLACE TRIGGER books BEFORE INSERT ON authors FOR EACH ROW
BEGIN
  NULL;
END;
/
`) {
		if _, err := s.Exec(ctx, st.Text, 0); err != nil {
			t.Fatalf("%s: %v", st.Text, err)
		}
	}
	if _, err := s.Exec(ctx, "SELECT * FROM TABLE(manydb_pkg.all_names)", 0); err != nil {
		t.Fatal(err)
	}
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[db.Kind][]string{}
	for _, o := range objs {
		got[o.Kind] = append(got[o.Kind], strings.TrimSpace(o.Name+" "+o.Detail))
	}
	for kind, want := range map[db.Kind]string{db.KindPackage: "MANYDB_PKG", db.KindTrigger: "BOOKS on AUTHORS, BOOKS_TOUCH on BOOKS", db.KindType: "MANYDB_LIST, MANYDB_POINT"} {
		if g := strings.Join(got[kind], ", "); g != want {
			t.Errorf("%s: %s, want %s", kind, g, want)
		}
	}
	for ref, want := range map[db.ObjRef][]string{
		{Schema: "MANYDB", Name: "MANYDB_PKG", Kind: db.KindPackage}:  {"CREATE OR REPLACE PACKAGE manydb_pkg AS\n", "END;\n/\n\nCREATE OR REPLACE PACKAGE BODY manydb_pkg AS\n", "RETURN n * 2; END;"},
		{Schema: "MANYDB", Name: "MANYDB_POINT", Kind: db.KindType}:   {"CREATE OR REPLACE TYPE manydb_point AS OBJECT", "CREATE OR REPLACE TYPE BODY manydb_point AS\n"},
		{Schema: "MANYDB", Name: "MANYDB_LIST", Kind: db.KindType}:    {"CREATE OR REPLACE TYPE manydb_list AS TABLE OF NUMBER"},
		{Schema: "MANYDB", Name: "BOOKS_TOUCH", Kind: db.KindTrigger}: {"CREATE OR REPLACE TRIGGER books_touch BEFORE UPDATE ON books FOR EACH ROW\nBEGIN\n"},
		{Name: "BOOKS", Kind: db.KindTrigger}:                         {"CREATE OR REPLACE TRIGGER books BEFORE INSERT ON authors"},
	} {
		text, err := s.DDL(ctx, ref)
		if err != nil {
			t.Errorf("%s: %v", ref.Name, err)
			continue
		}
		at := 0
		for _, w := range want {
			i := strings.Index(text[at:], w)
			if i < 0 {
				t.Errorf("%s: no %q after byte %d in\n%s", ref.Name, w, at, text)
				break
			}
			at += i
		}
		if ref.Name == "MANYDB_POINT" { // a type in use by its own body is replaced all the same
			continue
		}
		for _, st := range db.Split("oracle", text) {
			if res, err := s.Exec(ctx, st.Text, 0); err != nil || res.Message != "Statement executed" {
				t.Errorf("%s does not run again: %v %+v\n%s", ref.Name, err, res, st.Text)
			}
		}
	}
	// the menu on each offers only what the driver can do
	for _, o := range objs {
		if o.Kind != db.KindPackage && o.Kind != db.KindTrigger && o.Kind != db.KindType {
			continue
		}
		caps := menus.KindCaps(map[string]bool{"Schemas": s.Caps().Schemas, "NoSchemaDDL": s.Caps().NoSchemaDDL}, string(o.Kind), s.Caps().NoDropKinds)
		for _, it := range menus.Filter(menus.SidebarObject, menus.Env{Kind: string(o.Kind), Caps: caps}) {
			var err error
			switch it.Action {
			case "open", "open_new_tab", "show_ddl", "script_create":
				_, err = s.Script(ctx, db.ScriptCreate, o.ObjRef)
			case "new_table", "copy_name", "pin", "group_add": // nothing to do with the object on the server
			default:
				err = errors.New("nothing here knows that it works")
			}
			if err != nil {
				t.Errorf("%s %s, %s: %v", o.Kind, o.Name, it.Label, err)
			}
		}
	}
	if _, err := s.DDL(ctx, db.ObjRef{Schema: "MANYDB", Name: "NOPE", Kind: db.KindPackage}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("%v", err)
	}
}
