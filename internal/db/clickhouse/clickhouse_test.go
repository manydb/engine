package clickhouse

import (
	"context"
	"math/big"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestNormalize(t *testing.T) {
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	u := uuid.MustParse("61f0c404-5cb3-11e7-907b-a6006ad3dba0")
	var nilStr *string
	s, i8, u32, f32 := "x", int8(-3), uint32(7), float32(0.1)
	for _, c := range []struct {
		in   any
		typ  string
		want any
	}{
		{nilStr, "Nullable(String)", nil},
		{&s, "Nullable(String)", "x"},
		{new(*string), "Nullable(String)", nil},
		{&i8, "Int8", int64(-3)},
		{&u32, "UInt32", uint64(7)},
		{&f32, "Float32", 0.1},
		{decimal.RequireFromString("120.5"), "Decimal(10, 2)", "120.50"},
		{decimal.RequireFromString("5"), "Nullable(Decimal(10, 2))", "5.00"},
		{decimal.RequireFromString("1.25"), "Array(Decimal(10, 2))", "1.25"},
		{ts, "DateTime", ts},
		{ts, "Date", db.Day(ts)},
		{&ts, "Nullable(Date32)", db.Day(ts)},
		{ts, "LowCardinality(Nullable(Date))", db.Day(ts)},
		{ts, "DateTime64(3)", ts},
		{u, "UUID", u.String()},
		{net.ParseIP("10.0.0.1"), "IPv4", "10.0.0.1"},
		{[]string{"a", "b"}, "Array(String)", `["a","b"]`},
		{map[string]uint8{"k": 1}, "Map(String, UInt8)", `{"k":1}`},
		{[]any{uint8(1), "x"}, "Tuple(UInt8, String)", `[1,"x"]`},
		{[]*time.Time{&ts, nil}, "Array(Nullable(DateTime))", `["2024-01-02 03:04:05",null]`},
		{map[string]any{"n": *big.NewInt(5), "m": (*big.Int)(nil)}, "Tuple(n Int256, m Nullable(Int256))", `{"m":null,"n":5}`},
		{ch.NewVariantWithType([]uint8{1, 2}, "Array(UInt8)"), "Dynamic", "[1,2]"},
		{ch.NewVariantWithType(nil, "Tuple(UInt8, Tuple(UInt8))"), "Dynamic", `"(Tuple(UInt8, Tuple(UInt8)): not shown)"`},
	} {
		if got := normalize(c.in, c.typ); !reflect.DeepEqual(got, c.want) {
			t.Errorf("normalize(%#v, %s) = %#v, want %#v", c.in, c.typ, got, c.want)
		}
	}
}

// What the client makes of the values was compared with toJSONString for 1500 random types on ClickHouse 24.8.
func TestTypesTheClientMisreads(t *testing.T) {
	for typ, ok := range map[string]bool{
		"Tuple(Int8, String)": true, "Array(Array(Tuple(Int8, String)))": true, "Tuple(a Int8, b Tuple(c Int8))": true, "Tuple(Int8, Tuple(c Int8, d Int8))": true,
		"Map(String, Array(Tuple(Int8, String)))": true, "Tuple(Map(String, Tuple(Int8, String)), Int8)": true, "Nested(a Int8, b Nested(c Int8))": true,
		"Tuple(a Array(Nested(b Int8)), c Int8)": true, "Tuple(Point, Array(Array(Int8)))": true, "Tuple(a Int256, b Array(LowCardinality(Nullable(String))))": true,
		"Tuple(LowCardinality(Nullable(String)), Nullable(Int256), Array(Int256))": true, "Map(String, Nullable(Int256))": true, "Map(String, Array(JSON))": true, "JSON(a.b Int8, SKIP c)": true,

		"Tuple(Int8, Tuple(Int8))": false, "Array(Tuple(Int32, Tuple(String, Nullable(String))))": false, "Tuple(a Int8, b Tuple(Int8, Int8))": false, "Tuple(Int8, Array(Tuple(Int8)))": false,
		"Tuple(Int8, Array(Array(Tuple(c Int8))))": false, "Map(String, Tuple(Int8, Tuple(Int8)))": false, "Nested(a Int8, b Array(Tuple(Int8)))": false, "Tuple(a LowCardinality(Nullable(String)))": false,
		"Tuple(Int256, Int8)": false, "Map(String, UInt128)": false, "Map(String, JSON)": false, "Variant(String, Tuple(Int8, Tuple(Int8)))": false, "JSON(a.b Tuple(Int8, Tuple(Int8)))": false,
		"SimpleAggregateFunction(anyLast, Tuple(Int8, Tuple(Int8)))": false,
	} {
		if err := readable(typ); (err == nil) != ok {
			t.Errorf("%s: %v", typ, err)
		}
	}
	if as := readAs("c", "AggregateFunction(groupArray, Tuple(Int8, Tuple(Int8)))"); as != "toString(finalizeAggregation(`c`))" {
		t.Error(as)
	}
}

func TestTLSConfig(t *testing.T) {
	for _, m := range []string{"", "prefer", "disable"} {
		if c, err := tlsConfig(config.Connection{SSLMode: m}); c != nil || err != nil {
			t.Errorf("%q: %v %v", m, c, err)
		}
	}
	c, err := tlsConfig(config.Connection{SSLMode: "require", Host: "h"})
	if err != nil || !c.InsecureSkipVerify || c.ServerName != "h" {
		t.Errorf("require: %+v %v", c, err)
	}
	c, _ = tlsConfig(config.Connection{SSLMode: "verify-full", Host: "h"})
	if c.InsecureSkipVerify || c.VerifyPeerCertificate != nil {
		t.Errorf("verify-full must verify: %+v", c)
	}
	c, _ = tlsConfig(config.Connection{SSLMode: "verify-ca", Host: "h"})
	if !c.InsecureSkipVerify || c.VerifyPeerCertificate == nil {
		t.Errorf("verify-ca: %+v", c)
	}
	for _, bad := range []config.Connection{{SSLMode: "bogus"}, {SSLMode: "require", SSLCA: "/nonexistent"}, {SSLMode: "require", SSLCert: "a"}} {
		if _, err := tlsConfig(bad); err == nil {
			t.Errorf("%+v should fail", bad)
		}
	}
}

func TestBootstrapSet(t *testing.T) {
	m := setRe.FindStringSubmatch("SET max_threads = 4;")
	if m == nil || m[1] != "max_threads" || settingValue(m[2]) != int64(4) {
		t.Errorf("%v", m)
	}
	if settingValue("'UTC'") != "UTC" || setRe.MatchString("SELECT 1") {
		t.Error("settingValue / setRe")
	}
}

func texts(st []db.Statement) []string {
	var out []string
	for _, s := range st {
		out = append(out, s.Text)
	}
	return out
}

func TestPlanAdmin(t *testing.T) {
	s := &session{}
	tbl := db.ObjRef{Name: "t", Kind: db.KindTable}
	for _, c := range []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
		want []string
	}{
		{db.OpDropObject, tbl, nil, []string{"DROP TABLE `t`"}},
		{db.OpDropObject, db.ObjRef{Name: "v", Kind: db.KindView}, nil, []string{"DROP VIEW `v`"}},
		{db.OpTruncate, tbl, nil, []string{"TRUNCATE TABLE `t`"}},
		{db.OpClone, tbl, map[string]string{"new_name": "t2"}, []string{"CREATE TABLE `t2` AS `t`"}},
		{db.OpClone, tbl, map[string]string{"new_name": "t2", "with_data": "true"}, []string{"CREATE TABLE `t2` AS `t`", "INSERT INTO `t2` SELECT * FROM `t`"}},
		{db.OpRenameObject, tbl, map[string]string{"new_name": "t3"}, []string{"RENAME TABLE `t` TO `t3`"}},
		{db.OpCreateDatabase, db.ObjRef{Name: "d"}, nil, []string{"CREATE DATABASE `d`"}},
		{db.OpDropDatabase, db.ObjRef{Name: "d"}, nil, []string{"DROP DATABASE `d`"}},
		{db.OpRenameDatabase, db.ObjRef{Name: "d"}, map[string]string{"new_name": "e"}, []string{"RENAME DATABASE `d` TO `e`"}},
	} {
		got, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil || !reflect.DeepEqual(texts(got), c.want) {
			t.Errorf("%s: %q %v, want %q", c.op, texts(got), err, c.want)
		}
	}
	if _, err := s.PlanAdmin(db.OpClone, tbl, nil); err == nil {
		t.Error("clone without new_name must fail")
	}
}

func TestPlanTableCreate(t *testing.T) {
	s := &session{}
	got, err := s.PlanTable(nil, &db.TableDef{Name: "t", PrimaryKey: []string{"id"}, Columns: []db.Column{
		{Name: "id", Type: "UInt32"}, {Name: "n", Type: "String", Nullable: true, Default: "'x'", HasDef: true}}})
	want := "CREATE TABLE `t` (\n  `id` UInt32,\n  `n` Nullable(String) DEFAULT 'x'\n) ENGINE = MergeTree ORDER BY (`id`)"
	if err != nil || texts(got)[0] != want {
		t.Errorf("%q %v", texts(got), err)
	}
	got, _ = s.PlanTable(nil, &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", Type: "UInt32"}}})
	if !strings.HasSuffix(texts(got)[0], "ORDER BY tuple()") {
		t.Errorf("%q", texts(got))
	}
}

// The form ticks NULL for a new column, and the server has no Nullable( ) of these types.
func TestNeverNull(t *testing.T) {
	for typ, want := range map[string]string{
		"JSON": "JSON", "JSON(max_dynamic_paths = 3)": "JSON(max_dynamic_paths = 3)", "json": "json", "Dynamic": "Dynamic", "Variant(Int8, String)": "Variant(Int8, String)", "Point": "Point",
		"Nested(a Int8)": "Nested(a Int8)", "Array(JSON)": "Array(JSON)", "AggregateFunction(sum, Int8)": "AggregateFunction(sum, Int8)", "Nullable(JSON)": "Nullable(JSON)", // typed so: a later server may take it
		"String": "Nullable(String)", "Decimal(9, 2)": "Nullable(Decimal(9, 2))", "SimpleAggregateFunction(sum, Int64)": "Nullable(SimpleAggregateFunction(sum, Int64))",
	} {
		if got := effType(db.Column{Type: typ, Nullable: true}); got != want {
			t.Errorf("%s: %s", typ, got)
		}
	}
}

func TestPlanTableAlter(t *testing.T) {
	s := &session{}
	col := func(n, typ string) db.Column { return db.Column{Name: n, OrigName: n, Type: typ} }
	old := &db.TableDef{Name: "t", PrimaryKey: []string{"id"}, Columns: []db.Column{col("id", "UInt32"), col("a", "String"), col("b", "String"), col("c", "Int32")}}
	nw := &db.TableDef{Name: "t2", PrimaryKey: []string{"id"}, Columns: []db.Column{
		col("id", "UInt32"),
		{Name: "n", Type: "UInt8"},                                // new, after id
		{Name: "a2", OrigName: "a", Type: "String"},               // renamed
		{Name: "c", OrigName: "c", Type: "Int32", Nullable: true}, // moved before nothing (b dropped), type changed
	}}
	got, err := s.PlanTable(old, nw)
	want := []string{
		"ALTER TABLE `t` DROP COLUMN `b`",
		"ALTER TABLE `t` RENAME COLUMN `a` TO `a2`",
		"ALTER TABLE `t` ADD COLUMN `n` UInt8 AFTER `id`",
		"ALTER TABLE `t` MODIFY COLUMN `c` Nullable(Int32)",
		"RENAME TABLE `t` TO `t2`",
	}
	if err != nil || !reflect.DeepEqual(texts(got), want) {
		t.Errorf("got  %q\nwant %q\n%v", texts(got), want, err)
	}

	// pure reorder: c first
	nw2 := &db.TableDef{Name: "t", PrimaryKey: []string{"id"}, Columns: []db.Column{col("c", "Int32"), col("id", "UInt32"), col("a", "String"), col("b", "String")}}
	got, _ = s.PlanTable(old, nw2)
	if w := []string{"ALTER TABLE `t` MODIFY COLUMN `c` Int32 FIRST"}; !reflect.DeepEqual(texts(got), w) {
		t.Errorf("reorder: %q", texts(got))
	}

	nw3 := *old
	nw3.PrimaryKey = []string{"a"}
	if _, err := s.PlanTable(old, &nw3); err == nil || !strings.Contains(err.Error(), "sorting key") {
		t.Errorf("pk change: %v", err)
	}
	nw4 := *old
	nw4.ForeignKeys = []db.ForeignKey{{Name: "f"}}
	if _, err := s.PlanTable(old, &nw4); err == nil {
		t.Error("fk must fail")
	}
}

func TestSearchableSkipsHeavyTypes(t *testing.T) {
	for typ, want := range map[string]bool{
		"String": true, "LowCardinality(String)": true, "Nullable(String)": true, "UInt64": true, "DateTime64(9)": true, "UUID": true,
		"Map(LowCardinality(String), String)": false, "Array(String)": false, "Nested(a String)": false, "JSON": false,
		"Tuple(a String, b UInt8)": false, "Array(Tuple(a String))": false, "AggregateFunction(sum, UInt64)": false,
	} {
		if got := searchable(typ); got != want {
			t.Errorf("searchable(%q) = %v, want %v", typ, got, want)
		}
	}
}

func TestUseRe(t *testing.T) {
	for stmt, want := range map[string]string{"USE system": "system", " use `my db` ; ": "my db", `USE "x"`: "x", "use\nmanydb;": "manydb", "-- to system\nUSE system": "system", "/* c */ USE x /* d */;-- e": "x", "USE/**/y": "y"} {
		m := useRe.FindStringSubmatch(stmt)
		if m == nil || m[1]+m[2]+m[3] != want {
			t.Errorf("%q: %q", stmt, m)
		}
	}
	for _, stmt := range []string{"SELECT 1", "USE a b", "user_table", "USE"} {
		if useRe.MatchString(stmt) {
			t.Errorf("%q matched", stmt)
		}
	}
}

// ClickHouse's primary key is a sorting key that rows share, so an edit keyed on it could change many
// rows: Plan only addresses a row by every column value and refuses anything less, saying which.
func TestPlanMatchesRowOnEveryColumn(t *testing.T) {
	s := &session{cur: "app", rowCols: map[string][]rowCol{"app.events": {{"id", "Int64"}, {"kind", "String"}}}}
	ref := db.ObjRef{Name: "events", Kind: db.KindTable}
	both := []db.KeyVal{{Col: "id", Val: int64(1)}, {Col: "kind", Val: "a"}}
	set := []db.KeyVal{{Col: "kind", Val: "b"}}

	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: both, Set: set}, {Kind: db.Delete, ObjRef: ref, Key: both}})
	if err != nil || len(st) != 2 {
		t.Fatalf("full-row match refused: %v", err)
	}
	for _, x := range st {
		if !strings.Contains(x.Text, "`id` = ? AND `kind` = ?") || !strings.Contains(x.Shown(), "the ClickHouse sorting key is not unique") {
			t.Errorf("statement %q / %q must match every column and say so", x.Text, x.Shown())
		}
		if strings.Contains(x.Text, "--") {
			t.Errorf("the note belongs in the preview only: %q", x.Text)
		}
	}
	for _, k := range []db.Change{
		{Kind: db.Update, ObjRef: ref, Key: both[:1], Set: set},
		{Kind: db.Delete, ObjRef: ref, Key: both[:1]},
	} {
		if _, err := s.Plan([]db.Change{k}); err == nil || !strings.Contains(err.Error(), "sorting key is not unique") || !strings.Contains(err.Error(), `"kind"`) {
			t.Errorf("a sorting-key match must be refused with a reason: %v", err)
		}
	}
	// inserts need no key
	if _, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: both}}); err != nil {
		t.Errorf("insert: %v", err)
	}
}

func TestRowMutationMatcher(t *testing.T) {
	for _, q := range []string{"ALTER TABLE `a`.`t` UPDATE `x` = ? WHERE 1", "ALTER TABLE `t` DELETE WHERE 1", "INSERT INTO t (a) VALUES (1)"} {
		if !rowMutation.MatchString(q) {
			t.Errorf("%q is a row edit", q)
		}
	}
	for _, q := range []string{"ALTER TABLE t ADD COLUMN x Int8", "DROP TABLE t", "RENAME TABLE a TO b"} {
		if rowMutation.MatchString(q) {
			t.Errorf("%q changes the columns", q)
		}
	}
}

func TestHTTPPortIsNamed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Read(make([]byte, 512))
			c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			c.Close()
		}
	}()
	_, err = driver{}.Open(context.Background(), config.Connection{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, SSLMode: "disable"}, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP port") {
		t.Errorf("%v", err)
	}
}

// #1158: the client takes {a:b} for a parameter of its own, in a string of the statement and over more than one of them too.
func TestMapCellWithBraces(t *testing.T) {
	const typ, cell = "Map(String, String)", `{"{a":"b}","k":"\\{a:b}"}`
	const want = `CAST(map('k', '\\\x7Ba:b}', '\x7Ba', 'b}'), 'Map(String, String)')`
	if got := cellValue(typ, cell, nil); got != db.Expr(want) {
		t.Errorf("the cell: %v", got)
	}
	if got := keyValue("m", typ, cell); got != (db.Match{Pre: "mapSort(`m`) = mapSort(" + want + ")"}) {
		t.Errorf("the key: %v", got)
	}
}
