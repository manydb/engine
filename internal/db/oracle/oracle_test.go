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
		{"NUMBER", 22, 0, "", nil, int64(0), "NUMBER(*,0)"}, {"NUMBER", 22, 0, "", nil, int64(2), "NUMBER(*,2)"}, {"NUMBER", 22, 0, "", "8", nil, "NUMBER(8)"}, {"FLOAT", 22, 0, "", int64(126), nil, "FLOAT"}, {"FLOAT", 22, 0, "", int64(53), nil, "FLOAT(53)"},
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
	for extra, want := range map[string]string{"INVISIBLE": `"I" NUMBER INVISIBLE DEFAULT 7`, "GENERATED ALWAYS AS (1) VIRTUAL INVISIBLE": `"I" NUMBER INVISIBLE GENERATED ALWAYS AS (1) VIRTUAL`} {
		if got := columnSQL(db.Column{Name: "I", Type: "NUMBER", Default: "7", HasDef: true, Nullable: true, Extra: extra}); got != want {
			t.Errorf("%s: %s", extra, got)
		}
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
	if !engine.Caps.NoDatabases {
		t.Error("the menus offer to create a database, which is refused")
	}
}

func TestZonesAndBoundValues(t *testing.T) {
	at := time.Date(2024, 5, 6, 7, 8, 9, 500_000_000, time.UTC)
	n := normalizer(sessionZone("+05:30"))
	if got := n(at, "TimeStampLTZ_DTY").(time.Time).Format(time.DateTime); got != "2024-05-06 12:38:09" {
		t.Errorf("local time zone: %s", got)
	}
	if got := n(at.In(time.FixedZone("", -3*3600)), "TimeStampTZ_DTY"); got != "2024-05-06 04:08:09.500000 -03:00" {
		t.Errorf("time zone: %v", got)
	}
	if got := n(at, "TimeStampDTY"); got != at {
		t.Errorf("plain: %v", got)
	}
	if n(float32(0.1), "IBFloat") != 0.1 || n([]byte(`{"a":1}`), "OCIBlobLocator") != `{"a":1}` {
		t.Error("BINARY_FLOAT or JSON")
	}
	for _, z := range []string{"Europe/Berlin", " -03:00", "nonsense"} {
		if sessionZone(z) == nil {
			t.Error(z)
		}
	}
	for _, c := range []struct {
		typ     string
		in, out any
	}{{"DATE", at, "2024-05-06 07:08:09"}, {"TIMESTAMP(6)", at, stamp(at)}, {"TIMESTAMP(6) WITH LOCAL TIME ZONE", at, stamp(at)}, {"TIMESTAMP(9)", "2024-05-06 07:08:09.5", "2024-05-06 07:08:09.5"},
		{"TIMESTAMP(9)", "2024-05-06 07:08:09.5000000", stamp(at)}, {"NUMBER", "5", "5"}, {"VARCHAR2(9)", `\x00`, `\x00`}, {"BLOB", "00ff", "00ff"}} {
		if got := bound(c.typ, c.in); got != c.out {
			t.Errorf("%s: %#v", c.typ, got)
		}
	}
	st, err := db.PlanSQL(dialect, []db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Name: "T"}, Key: []db.KeyVal{{Col: "K", Val: stamp(at)}}}})
	if err != nil || st[0].Text != `DELETE FROM "T" WHERE "K" = TIMESTAMP '2024-05-06 07:08:09.5'` || len(st[0].Args) != 0 {
		t.Errorf("%+v %v", st, err)
	}
	if got, ok := bound("RAW(16)", `\x00ff`).([]byte); !ok || len(got) != 2 {
		t.Errorf("raw %v", got)
	}
}

// What is sent must mean the same whatever ALTER SESSION SET NLS_... the user ran.
func TestValuesDoNotDependOnTheSession(t *testing.T) {
	set := []db.KeyVal{{Col: "D", Val: "2024-03-04 00:00:00"}, {Col: "N", Val: "1.5"}, {Col: "I", Val: "15"}, {Col: "Z", Val: "2024-03-04 01:02:03 -03:00"}}
	types := map[string]string{"D": "DATE", "N": "NUMBER(10,2)", "I": "NUMBER", "Z": "TIMESTAMP(6) WITH TIME ZONE"}
	set, err := db.TypeValues("oracle", types, set)
	if err != nil {
		t.Fatal(err)
	}
	key := []db.KeyVal{{Col: "D", Val: keyed("DATE", `"D"`, bound("DATE", time.Date(2024, 3, 4, 0, 0, 0, 0, time.UTC)))}, {Col: "N", Val: keyed("NUMBER", `"N"`, "-0.5")}, {Col: "E", Val: keyed("DATE", `"E"`, nil)}}
	st, err := db.PlanSQL(dialect, []db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Name: "T"}, Set: set, Key: key}})
	const want = `UPDATE "T" SET "D" = TO_DATE('2024-03-04 00:00:00', 'YYYY-MM-DD HH24:MI:SS'), "N" = 1.5, "I" = '15', "Z" = TO_TIMESTAMP_TZ('2024-03-04 01:02:03.0 -03:00', 'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM') ` +
		`WHERE "D" = TO_DATE('2024-03-04 00:00:00', 'YYYY-MM-DD HH24:MI:SS') AND "N" = -0.5 AND "E" IS NULL`
	if err != nil || st[0].Display != want {
		t.Errorf("%s %v", st[0].Display, err)
	}
	if st[0].Args[1] != 1.5 || !strings.Contains(st[0].Text, `"N" = :2`) { // the rows of an import share the statement
		t.Errorf("%s %v", st[0].Text, st[0].Args)
	}
	if v := db.OracleValue("NUMBER", "1234567890123456.75"); v != db.Expr("1234567890123456.75") { // more digits than a float64 holds
		t.Errorf("%#v", v)
	}
}

// Oracle takes the NOT NULL of a DEFAULT ON NULL away with it.
func TestModifyDefaultOnNull(t *testing.T) {
	old := db.Column{Name: "A", Type: "NUMBER", Default: "ON NULL 7", HasDef: true}
	for def, want := range map[string]string{"ON NULL 8": `ALTER TABLE T MODIFY ("A" DEFAULT ON NULL 8)`, "8": `ALTER TABLE T MODIFY ("A" DEFAULT 8); ALTER TABLE T MODIFY ("A" NOT NULL)`,
		"": `ALTER TABLE T MODIFY ("A" DEFAULT NULL); ALTER TABLE T MODIFY ("A" NOT NULL)`} {
		got, err := modifyColumn("T", old, db.Column{Name: "A", Type: "NUMBER", Default: def})
		if err != nil || strings.Join(got, "; ") != want {
			t.Errorf("%q: %q %v, want %s", def, got, err, want)
		}
	}
	if got, _ := modifyColumn("T", old, db.Column{Name: "A", Type: "NUMBER", Default: "8", Nullable: true}); len(got) != 1 || got[0] != `ALTER TABLE T MODIFY ("A" DEFAULT 8)` {
		t.Errorf("made nullable as well: %q", got)
	}
}
