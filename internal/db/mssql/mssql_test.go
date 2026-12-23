package mssql

import (
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestTypeName(t *testing.T) {
	for _, c := range []struct {
		name    string
		l, p, s int64
		want    string
	}{
		{"varchar", 50, 0, 0, "varchar(50)"}, {"varchar", -1, 0, 0, "varchar(max)"}, {"nvarchar", 100, 0, 0, "nvarchar(50)"},
		{"nvarchar", -1, 0, 0, "nvarchar(max)"}, {"nchar", 20, 0, 0, "nchar(10)"}, {"decimal", 9, 18, 4, "decimal(18,4)"},
		{"datetime2", 8, 27, 7, "datetime2"}, {"datetime2", 7, 23, 3, "datetime2(3)"}, {"int", 4, 10, 0, "int"}, {"varbinary", -1, 0, 0, "varbinary(max)"},
	} {
		if got := typeName(c.name, c.l, c.p, c.s); got != c.want {
			t.Errorf("typeName(%s,%d,%d,%d) = %s, want %s", c.name, c.l, c.p, c.s, got, c.want)
		}
	}
}

func TestUnwrapDefault(t *testing.T) {
	for in, want := range map[string]string{
		"((0))": "0", "('x')": "'x'", "(getdate())": "getdate()", "(N'a)b')": "N'a)b'", "((1)+(2))": "(1)+(2)", "": "", "('it''s (ok)')": "'it''s (ok)'",
		"(newid())": "newid()", "plain": "plain", "('unterminated)": "('unterminated)",
	} {
		if got := unwrap(in); got != want {
			t.Errorf("unwrap(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalize(t *testing.T) {
	guid := []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	if got := normalize(guid, "UNIQUEIDENTIFIER"); got != "00112233-4455-6677-8899-AABBCCDDEEFF" {
		t.Errorf("guid %v", got)
	}
	if got := normalize([]byte("12.50"), "DECIMAL"); got != "12.50" {
		t.Errorf("decimal %v", got)
	}
	if got, ok := normalize([]byte{1, 2}, "VARBINARY").([]byte); !ok || len(got) != 2 {
		t.Errorf("binary stays bytes")
	}
	if got := normalize([]byte{1}, "UNIQUEIDENTIFIER"); len(got.([]byte)) != 1 {
		t.Errorf("a short guid stays as it is")
	}
	at := time.Date(2024, 1, 2, 3, 4, 5, 123456700, time.FixedZone("", 19800))
	if got := normalize(at, "DATETIMEOFFSET"); got != "2024-01-02 03:04:05.1234567 +05:30" {
		t.Errorf("datetimeoffset %v", got)
	}
	if got := db.FormatValue(normalize(at.UTC(), "DATETIME2")); got != "2024-01-01 21:34:05.1234567" {
		t.Errorf("datetime2 %v", got)
	}
	if got := db.FormatValue(normalize(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), "DATE")); got != "2024-01-02" {
		t.Errorf("date %v", got)
	}
	if got := normalize(time.Date(1, 1, 1, 12, 34, 56, 120000000, time.UTC), "TIME"); got != "12:34:56.12" {
		t.Errorf("time: %v", got)
	}
	if got := normalize(float64(float32(0.1)), "REAL"); got != 0.1 {
		t.Errorf("real: %v", got)
	}
	if normalize(int32(5), "INT") != int64(5) || normalize(nil, "INT") != nil {
		t.Error("numbers widen, NULL stays")
	}
}

func TestDSN(t *testing.T) {
	c := config.Connection{Host: "h", Port: 1444, User: "sa", Password: "p@ss/w:rd", Database: "d"}
	got, err := dsn(c, "other")
	if err != nil || !strings.HasPrefix(got, "sqlserver://sa:p%40ss%2Fw%3Ard@h:1444?") || !strings.Contains(got, "database=other") || !strings.Contains(got, "encrypt=false") {
		t.Errorf("%s %v", got, err)
	}
	for mode, want := range map[string]string{"disable": "encrypt=disable", "require": "encrypt=true", "verify-full": "TrustServerCertificate=false"} {
		c.SSLMode = mode
		if got, _ := dsn(c, ""); !strings.Contains(got, want) {
			t.Errorf("%s: %s", mode, got)
		}
	}
	c.SSLMode = "bogus"
	if _, err := dsn(c, ""); err == nil {
		t.Error("unknown ssl_mode accepted")
	}
	c.SSLMode, c.ReadOnly, c.Options = "", true, map[string]string{"instance": "SQLEXPRESS"}
	got, _ = dsn(c, "")
	if !strings.Contains(got, "@h/SQLEXPRESS?") || !strings.Contains(got, "ApplicationIntent=ReadOnly") || strings.Contains(got, "instance=") {
		t.Errorf("named instance: %s", got)
	}
	if _, err := openPool(ctx, config.Connection{Name: "x"}, nil, ""); err == nil {
		t.Error("empty host accepted")
	}
}

func TestModifyColumn(t *testing.T) {
	old := db.Column{Name: "a", Type: "int", Nullable: true, Default: "0", HasDef: true}
	got, _ := modifyColumn("[dbo].[t]", old, db.Column{Name: "a", Type: "bigint", Default: "1", HasDef: true})
	if len(got) != 3 || !strings.Contains(got[0], "DROP CONSTRAINT") || got[1] != "ALTER TABLE [dbo].[t] ALTER COLUMN [a] bigint NOT NULL" || got[2] != "ALTER TABLE [dbo].[t] ADD DEFAULT 1 FOR [a]" {
		t.Errorf("%q", got)
	}
	if got, _ := modifyColumn("[t]", old, old); len(got) != 0 {
		t.Errorf("nothing changed: %q", got)
	}
	if got, _ := modifyColumn("[t]", db.Column{Name: "a", Type: "int"}, db.Column{Name: "a", Type: "int", Default: "5"}); len(got) != 1 || !strings.HasPrefix(got[0], "ALTER TABLE [t] ADD DEFAULT 5") {
		t.Errorf("a first default needs no drop: %q", got)
	}
}

// ALTER COLUMN drops what it does not repeat.
func TestModifyColumnKeepsProperties(t *testing.T) {
	const mask = "MASKED WITH (FUNCTION = 'partial(1,\"SPARSE\",0)')"
	for _, c := range []struct{ typ, extra, to, want string }{
		{"varchar(10)", "COLLATE Latin1_General_BIN", "varchar(30)", "varchar(30) COLLATE Latin1_General_BIN NULL"},
		{"varchar(10)", mask, "varchar(80)", "varchar(80) " + mask + " NULL"},
		{"int", "SPARSE", "bigint", "bigint SPARSE NULL"},
		{"varchar(10)", mask + " SPARSE COLLATE Latin1_General_BIN", "varchar(20)", "varchar(20) COLLATE Latin1_General_BIN SPARSE " + mask + " NULL"},
		{"varchar(10)", "COLLATE Latin1_General_BIN", "int", "int NULL"},
		{"varchar(10)", "COLLATE Latin1_General_BIN", "varchar(10) COLLATE Latin1_General_CI_AS", "varchar(10) COLLATE Latin1_General_CI_AS NULL"},
		{"int", "IDENTITY(1,1) MASKED WITH (FUNCTION = 'default()')", "bigint", "bigint MASKED WITH (FUNCTION = 'default()') NULL"},
	} {
		got, _ := modifyColumn("[t]", db.Column{Name: "a", Type: c.typ, Extra: c.extra, Nullable: true}, db.Column{Name: "a", Type: c.to, Extra: c.extra, Nullable: true})
		if want := "ALTER TABLE [t] ALTER COLUMN [a] " + c.want; len(got) != 1 || got[0] != want {
			t.Errorf("%s %s: %q, want %q", c.typ, c.extra, got, want)
		}
	}
	if got := engine.ColumnSQL(db.Column{Name: "a", Type: "int", Default: "0", HasDef: true, Extra: "IDENTITY(1,1) MASKED WITH (FUNCTION = 'default()')"}); got != "[a] int MASKED WITH (FUNCTION = 'default()') DEFAULT 0 NOT NULL IDENTITY(1,1)" {
		t.Errorf("definition %q", got)
	}
	if fixed := engine.FixedExtra; fixed("IDENTITY(1,1) SPARSE") != "IDENTITY(1,1)" || fixed("AS ([a]+' SPARSE ')") != "AS ([a]+' SPARSE ')" || fixed("SPARSE x") != "x" {
		t.Error("only the properties of ALTER COLUMN may be edited")
	}
}

func TestAdminRefusals(t *testing.T) {
	for name, f := range map[string]func() error{
		"bad collation": func() error {
			_, _, err := admin(nil, db.OpCreateDatabase, db.ObjRef{Name: "d"}, map[string]string{"collation": "x; DROP"})
			return err
		},
		"encoding": func() error {
			_, _, err := admin(nil, db.OpCreateDatabase, db.ObjRef{Name: "d"}, map[string]string{"encoding": "utf8"})
			return err
		},
		"no name": func() error { _, _, err := admin(nil, db.OpCreateDatabase, db.ObjRef{}, nil); return err },
		"schema cascade": func() error {
			_, _, err := admin(nil, db.OpDropSchema, db.ObjRef{Schema: "s"}, map[string]string{"cascade": "true"})
			return err
		},
		"rename nothing": func() error { _, _, err := admin(nil, db.OpRenameObject, db.ObjRef{Name: "t"}, nil); return err },
	} {
		if f() == nil {
			t.Errorf("%s was planned", name)
		}
	}
	st, handled, err := admin(nil, db.OpCreateDatabase, db.ObjRef{Name: "a]b"}, map[string]string{"collation": "Latin1_General_CI_AS"})
	if err != nil || !handled || st[0].Text != "CREATE DATABASE [a]]b] COLLATE Latin1_General_CI_AS" {
		t.Errorf("%v %v", st, err)
	}
	if !engine.Autocommit(" create database x") || engine.Autocommit("CREATE TABLE database_x (a int)") {
		t.Error("only database statements leave the transaction")
	}
}
