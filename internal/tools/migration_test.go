package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

func TestNarrows(t *testing.T) {
	for _, c := range []struct {
		dialect, from, to string
		lossy             bool
	}{
		{"postgres", "integer", "bigint", false}, {"postgres", "bigint", "integer", true}, {"postgres", "integer", "numeric(12,2)", false}, {"postgres", "integer", "numeric(10,2)", true},
		{"postgres", "character varying(10)", "character varying(20)", false}, {"postgres", "character varying(20)", "character varying(10)", true}, {"postgres", "character varying", "character varying(10)", true},
		{"postgres", "character varying(10)", "text", false}, {"postgres", "text", "character varying(10)", true}, {"postgres", "uuid", "text", false}, {"postgres", "text", "uuid", true}, {"postgres", "mood", "text", true},
		{"postgres", "numeric(10,2)", "numeric(12,4)", false}, {"postgres", "numeric(10,2)", "numeric(10,4)", true}, {"postgres", "numeric(10,2)", "numeric", false}, {"postgres", "numeric", "numeric(10,2)", true},
		{"postgres", "timestamp without time zone", "date", true}, {"postgres", "date", "timestamp without time zone", false}, {"postgres", "timestamp(3) with time zone", "timestamp with time zone", false},
		{"postgres", "timestamp without time zone", "timestamp with time zone", true}, {"postgres", "integer[]", "integer", true}, {"postgres", "integer", "text[]", true}, {"postgres", "real", "double precision", false}, {"postgres", "bigint", "double precision", true},
		{"mysql", "int", "int unsigned", true}, {"mysql", "int unsigned", "bigint", false}, {"mysql", "int(11)", "int", false}, {"mysql", "tinyint(1)", "tinyint", false}, {"mysql", "mediumint unsigned", "varchar(9)", false},
		{"mysql", "enum('a','b')", "enum('b','a','c')", false}, {"mysql", "enum('a','b,c')", "enum('a')", true}, {"mysql", "enum('a','long')", "varchar(4)", false}, {"mysql", "enum('a','long')", "varchar(3)", true},
		{"mysql", "text", "varchar(255)", true}, {"mysql", "text", "longtext", false}, {"mysql", "longtext", "text", true}, {"mysql", "varchar(255)", "text", false}, {"mysql", "varchar(255)", "tinytext", true},
		{"mysql", "datetime(3)", "datetime", true}, {"mysql", "datetime", "datetime(6)", false}, {"mysql", "date", "timestamp", true}, {"mysql", "varchar(9) COLLATE latin1_bin", "varchar(9) COLLATE utf8mb4_bin", false},
		{"mysql", "varchar(9) COLLATE utf8mb4_bin", "varchar(9) COLLATE latin1_bin", true}, {"mysql", "varbinary(9)", "blob", false}, {"mysql", "json", "int", true},
	} {
		if why := narrows(c.from, c.to, c.dialect); (why != "") != c.lossy {
			t.Errorf("%s: %s -> %s: %q", c.dialect, c.from, c.to, why)
		}
	}
}

func TestRespell(t *testing.T) {
	for _, c := range [][4]string{
		{"next.mood", "next", "public", "public.mood"}, {`"Next one".mood`, "Next one", "", "mood"}, {"mood", "next", "public", "mood"},
		{"'next.x'::text", "next", "public", "'next.x'::text"}, {"nextval('next.t_id_seq'::regclass)", "next", "", "nextval('t_id_seq'::regclass)"},
		{"annext.f(next.g(1))", "next", "My $1", `annext.f("My $1".g(1))`}, {"'it''s next.a' || next.b()", "next", "p", "'it''s next.a' || p.b()"},
	} {
		if got := respell(c[0], c[1], c[2]); got != c[3] {
			t.Errorf("respell(%q, %q, %q) = %q, want %q", c[0], c[1], c[2], got, c[3])
		}
	}
}

// A column loaded without OrigName (PostgreSQL) or with one that FROM lacks (MySQL) is matched by name.
func TestSchemaDiffMatchesColumnsByName(t *testing.T) {
	from := db.TableDef{Schema: "a", Name: "t", Columns: []db.Column{{Name: "id", Type: "int"}, {Name: "m", Type: "mood"}, {Name: "gone", Type: "int"}}}
	to := []db.TableDef{{Schema: "b", Name: "t", Columns: []db.Column{{Name: "id", Type: "int"}, {Name: "m", Type: "b.mood"}, {Name: "new", OrigName: "new", Type: "int"}}}}
	Rebase(to, "a")
	var got []string
	_, err := SchemaDiff([]db.TableDef{from}, to, func(_, n *db.TableDef) ([]db.Statement, error) {
		for _, c := range n.Columns {
			got = append(got, c.OrigName+">"+c.Name+" "+c.Type)
		}
		return nil, nil
	}, "postgres")
	if s := strings.Join(got, ","); err != nil || s != "id>id int,m>m mood,>new int" {
		t.Errorf("%s %v", s, err)
	}
}

func TestMigrationNames(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 5, 0, 0, time.UTC)
	for _, c := range []struct {
		files       []string
		style, want string
	}{
		{nil, Numbered, "000001_x"},
		{nil, Timestamped, "20261223100500_x"},
		{[]string{"0009_a.up.sql", "0002_b.up.sql", "0009_a.down.sql", "README.md", "77_notes.txt", "x_100.sql"}, Numbered, "0010_x"},
		{[]string{"9_a.sql"}, Numbered, "10_x"},
		{[]string{"20270101000000_future.up.sql"}, Timestamped, "20270101000001_x"}, // a clock behind the last file still sorts after it
		{[]string{"20260101000000_a.up.sql"}, Numbered, "20260101000001_x"},
		{[]string{"0009_a.sql"}, Timestamped, "20261223100500_x"},
	} {
		dir := t.TempDir()
		for _, f := range c.files {
			os.WriteFile(filepath.Join(dir, f), nil, 0o600)
		}
		up, down, err := MigrationNames(dir, c.style, "x", now)
		if err != nil || up != c.want+".up.sql" || down != c.want+".down.sql" {
			t.Errorf("%v %s: %s %s %v", c.files, c.style, up, down, err)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "99999999999999999999999_a.sql"), nil, 0o600)
	if _, _, err := MigrationNames(dir, Numbered, "x", now); err == nil {
		t.Error("a number that cannot be continued must be an error, not a file that sorts first")
	}
	if _, _, err := MigrationNames(t.TempDir(), "roman", "x", now); err == nil {
		t.Error("unknown style")
	}
	for in, want := range map[string]string{"": "schema_diff", "../../etc/passwd": "etc_passwd", "Add  Größe-2!": "add_größe_2", "..": "schema_diff"} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q", in, got)
		}
	}
}

func TestSaveMigrationNeverOverwrites(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "folder")
	m := &Migration{Up: []Step{{Statement: db.Statement{Text: "CREATE TABLE a ()"}}}}
	now := time.Date(2026, 12, 23, 10, 5, 0, 0, time.UTC)
	seen := map[string]bool{}
	for range 3 { // the same second, the same name
		up, down, err := SaveMigration(dir, Timestamped, "x", m, now)
		if err != nil || seen[up] || seen[down] {
			t.Fatalf("%s %s %v", up, down, err)
		}
		seen[up], seen[down] = true, true
	}
	if err := writeNew(filepath.Join(dir, "20261223100500_x.up.sql"), "other"); err == nil {
		t.Error("an existing file must be refused")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "20261223100500_x.up.sql")); !strings.Contains(string(b), "CREATE TABLE a ();") {
		t.Errorf("the file changed: %s", b)
	}
	if _, _, err := SaveMigration(" ", Numbered, "x", m, now); err == nil {
		t.Error("no folder")
	}
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, nil, 0o600)
	if _, _, err := SaveMigration(file, Numbered, "x", m, now); err == nil {
		t.Error("a folder that is a file")
	}
}

// A name with a line break must not end the comment it is written in.
func TestMigrationTextKeepsNamesInComments(t *testing.T) {
	from := []db.TableDef{{Name: "a\nDROP TABLE users", Columns: []db.Column{{Name: "id", Type: "int"}}}}
	plan := func(o, n *db.TableDef) ([]db.Statement, error) { return []db.Statement{{Text: "CREATE TABLE x"}}, nil }
	m, err := PlanMigration(from, nil, plan, MigrationOptions{Dialect: "mysql", Drops: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, down := range []bool{false, true} {
		for _, l := range strings.Split(strings.ReplaceAll(m.Text(down), "`a\nDROP TABLE users`", "NAME"), "\n") {
			if strings.HasPrefix(l, "DROP TABLE users") {
				t.Errorf("down %v: a comment was broken:\n%s", down, m.Text(down))
			}
		}
	}
	if m, err = PlanMigration(from, nil, func(o, n *db.TableDef) ([]db.Statement, error) { return nil, nil }, MigrationOptions{Dialect: "mysql"}); err != nil || !m.Empty() || len(m.Kept) != 1 {
		t.Errorf("without drops the table stays: %+v %v", m, err)
	}
}
