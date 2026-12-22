package oracle

import (
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestTypeName(t *testing.T) {
	for _, c := range []struct {
		typ          string
		length, char int64
		used         string
		p, s         any
		want         string
	}{
		{"VARCHAR2", 40, 10, "C", nil, nil, "VARCHAR2(10 CHAR)"}, {"VARCHAR2", 40, 40, "B", nil, nil, "VARCHAR2(40)"},
		{"NVARCHAR2", 80, 40, "C", nil, nil, "NVARCHAR2(40)"}, {"RAW", 16, 0, "", nil, nil, "RAW(16)"},
		{"NUMBER", 22, 0, "", nil, nil, "NUMBER"}, {"NUMBER", 22, 0, "", int64(10), int64(0), "NUMBER(10)"}, {"NUMBER", 22, 0, "", int64(10), int64(2), "NUMBER(10,2)"},
		{"NUMBER", 22, 0, "", "8", nil, "NUMBER(8)"}, {"FLOAT", 22, 0, "", int64(126), nil, "FLOAT"}, {"FLOAT", 22, 0, "", int64(53), nil, "FLOAT(53)"},
		{"TIMESTAMP(6)", 11, 0, "", nil, int64(6), "TIMESTAMP(6)"}, {"DATE", 7, 0, "", nil, nil, "DATE"}, {"CLOB", 4000, 0, "", nil, nil, "CLOB"},
	} {
		if got := typeName(c.typ, c.length, c.char, c.used, c.p, c.s); got != c.want {
			t.Errorf("%+v = %s, want %s", c, got, c.want)
		}
	}
}

func TestURL(t *testing.T) {
	c := config.Connection{Name: "o", Driver: config.Oracle, Host: "h", User: "u", Password: "p@ss/w:rd", Database: "SVC"}
	u, err := URL(c)
	if err != nil || !strings.HasPrefix(u, "oracle://u:") || !strings.Contains(u, "@h:1521/SVC") || strings.Contains(u, "ss/w") {
		t.Errorf("%s %v", u, err)
	}
	c.Port = 1522
	if u, _ := URL(c); !strings.Contains(u, "@h:1522/SVC") {
		t.Errorf("port: %s", u)
	}
	c.SSLMode = "require"
	if u, _ := URL(c); !strings.Contains(u, "SSL=true") || !strings.Contains(u, "SSL VERIFY=false") {
		t.Errorf("ssl: %s", u)
	}
	c.SSLMode, c.Database, c.Options = "", "", map[string]string{"sid": "XE"}
	if u, err := URL(c); err != nil || !strings.Contains(u, "SID=XE") {
		t.Errorf("sid: %s %v", u, err)
	}
	for name, bad := range map[string]config.Connection{
		"no host": {Name: "o", Database: "S"}, "blank host": {Name: "o", Host: "  ", Database: "S"}, "no service": {Name: "o", Host: "h"}, "bad ssl": {Name: "o", Host: "h", Database: "S", SSLMode: "sideways"},
	} {
		if _, err := URL(bad); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestColumnAndModifySQL(t *testing.T) {
	if got := columnSQL(db.Column{Name: "ID", Type: "NUMBER", Extra: "GENERATED ALWAYS AS IDENTITY", Default: `"S"."ISEQ$$_1".nextval`}); got != `"ID" NUMBER GENERATED ALWAYS AS IDENTITY NOT NULL` {
		t.Errorf("identity: %s", got)
	}
	if got := columnSQL(db.Column{Name: "N", Type: "VARCHAR2(5)", Default: "'x'", HasDef: true, Nullable: true}); got != `"N" VARCHAR2(5) DEFAULT 'x'` {
		t.Errorf("default: %s", got)
	}
	old := db.Column{Name: "A", Type: "NUMBER(5)", Nullable: true, Default: "0"}
	for _, c := range []struct {
		new  db.Column
		want string
	}{
		{db.Column{Name: "A", Type: "NUMBER(10)", Nullable: true, Default: "0"}, `ALTER TABLE T MODIFY ("A" NUMBER(10))`},
		{db.Column{Name: "A", Type: "number(5)", Default: "0"}, `ALTER TABLE T MODIFY ("A" NOT NULL)`},
		{db.Column{Name: "A", Type: "NUMBER(5)", Nullable: true}, `ALTER TABLE T MODIFY ("A" DEFAULT NULL)`},
		{db.Column{Name: "A", Type: "CLOB", Default: "1"}, `ALTER TABLE T MODIFY ("A" CLOB DEFAULT 1 NOT NULL)`},
	} {
		got, _ := modifyColumn("T", old, c.new)
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%+v: %q, want %q", c.new, got, c.want)
		}
	}
	if got, _ := modifyColumn("T", old, old); got != nil {
		t.Errorf("unchanged: %q", got)
	}
}

func TestNormalizeAndRows(t *testing.T) {
	for _, c := range []struct {
		in   any
		typ  string
		want any
	}{
		{"42", "NUMBER", int64(42)}, {"1.5", "NUMBER", "1.5"}, {"12345678901234567890", "NUMBER", "12345678901234567890"},
		{"42", "VARCHAR2", "42"}, {float64(3), "NUMBER", int64(3)}, {1.25, "NUMBER", 1.25}, {1e20, "NUMBER", 1e20}, {float64(3), "IBDouble", float64(3)}, {nil, "NUMBER", nil},
		{time.Date(2024, 1, 2, 3, 4, 5, 123456000, time.FixedZone("", 19800)), "TimeStampTZ", "2024-01-02 03:04:05.123456 +05:30"},
	} {
		if got := normalize(c.in, c.typ); got != c.want {
			t.Errorf("normalize(%#v, %s) = %#v, want %#v", c.in, c.typ, got, c.want)
		}
	}
	for stmt, want := range map[string]bool{"select 1 from dual": true, "  WITH a AS (SELECT 1 FROM dual) SELECT * FROM a": true, "/* x */ SELECT 1 FROM dual": true,
		"CALL p()": false, "BEGIN p; END;": false, "UPDATE t SET a = 1 RETURNING a INTO :x": false, "": false} {
		if got := returnsRows(stmt); got != want {
			t.Errorf("returnsRows(%q) = %v", stmt, got)
		}
	}
}

func TestAdminRefusals(t *testing.T) {
	if _, _, err := admin(nil, db.OpCreateSchema, db.ObjRef{Name: "x"}, nil); err == nil {
		t.Error("planned CREATE SCHEMA")
	}
	st, handled, err := admin(nil, db.OpDropObject, db.ObjRef{Schema: "S", Name: "T", Kind: db.KindTable}, map[string]string{"cascade": "true"})
	if err != nil || !handled || st[0].Text != `DROP TABLE "S"."T" CASCADE CONSTRAINTS` {
		t.Errorf("%v %v", st, err)
	}
	if _, handled, _ := admin(nil, db.OpDropObject, db.ObjRef{Name: "T", Kind: db.KindTable}, nil); handled {
		t.Error("a plain drop is the generic statement")
	}
	if _, _, err := admin(nil, db.OpRenameObject, db.ObjRef{Name: "T", Kind: db.KindTable}, nil); err == nil {
		t.Error("rename without a name")
	}
}
