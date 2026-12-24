package db

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/websrc"
)

// testdata/geom.json holds cells as the two programs get them, and their texts. The web app's tests read the same file.
func TestGeometryTexts(t *testing.T) {
	file, err := os.ReadFile("testdata/geom.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Cell, Type, Text string }
	if err := json.Unmarshal(file, &cases); err != nil || len(cases) == 0 {
		t.Fatal(len(cases), err)
	}
	for _, c := range cases {
		b, err := hex.DecodeString(strings.TrimPrefix(c.Cell, `\x`))
		if err != nil {
			t.Fatal(err)
		}
		var v any = c.Cell
		if strings.HasPrefix(c.Cell, `\x`) {
			v = b
		}
		if got, ok := GeomText(v, c.Type); !ok || got != c.Text {
			t.Errorf("%s: %q %v, want %q", c.Cell, got, ok, c.Text)
		}
		// the text typed into a cell that held the bytes gives the same bytes: the SRID, Z, M, the byte order and the kind of code
		if back, err := EditedValue(c.Text, b, "blob", "sqlite"); err != nil || !bytes.Equal(asSlice(back), b) {
			t.Errorf("%s: read back as %x %v, want %x", c.Text, back, err, b)
		}
		my, err := EditedValue(c.Text, nil, "geometry", "mysql+ansi") // a new row of a spatial column
		if err != nil {
			t.Errorf("%s: %v", c.Text, err)
		}
		if got, ok := WKT(asSlice(my)); !ok || got != c.Text {
			t.Errorf("%s: through MySQL's bytes %q %v", c.Text, got, ok)
		}
	}
	if web, err := os.ReadFile(filepath.Join(websrc.Dir(t, "../.."), "tests", "geom.json")); err != nil {
		t.Skip("this checkout of the web app is older than tests/geom.json")
	} else if !bytes.Equal(web, file) {
		t.Error("tests/geom.json of the web app and internal/db/testdata/geom.json differ")
	}
}

func asSlice(v any) []byte { b, _ := v.([]byte); return b }

func TestGeometryAsServersWriteIt(t *testing.T) {
	for in, want := range map[string]string{
		" srid = 4326 ; point ( 1   2 ) ":              "SRID=4326;POINT(1 2)",
		"POINTZ(1 2 3)":                                "POINT Z (1 2 3)",
		"POINT(1 2 3)":                                 "POINT Z (1 2 3)",
		"POINTM(1 2 3)":                                "POINT M (1 2 3)",
		"POINT(1 2 3 4)":                               "POINT ZM (1 2 3 4)",
		"MULTIPOINT(1 2, 3 4)":                         "MULTIPOINT((1 2),(3 4))",
		"GEOMETRYCOLLECTION(POINT Z (1 2 3))":          "GEOMETRYCOLLECTION Z (POINT Z (1 2 3))",
		"GEOMETRYCOLLECTION M (POINT(1 2 3))":          "GEOMETRYCOLLECTION M (POINT M (1 2 3))",
		"SRID=0;POINT(1 2)":                            "POINT(1 2)",
		"POLYGON ((0 0, 1 0, 1 1, 0 0), EMPTY)":        "POLYGON((0 0,1 0,1 1,0 0),EMPTY)",
		"GEOMETRYCOLLECTION(POINT EMPTY,POINT(1e2 2))": "GEOMETRYCOLLECTION(POINT EMPTY,POINT(100 2))",
	} {
		b, err := geomBytes(in, geomLayout{})
		if got, ok := WKT(b); err != nil || !ok || got != want {
			t.Errorf("%q: %q %v %v, want %q", in, got, ok, err, want)
		}
	}
	for _, bad := range []string{"", "POINT", "POINT()", "POINT(1)", "POINT(1 2", "POINT(1 2))", "POINT 1 2", "POINT(1 2,3 4)", "POINT(1 a)", "SRID=x;POINT(1 2)", "SRID=4326", "SRID=-1;POINT(1 2)",
		"SRID=99999999999;POINT(1 2)", "LINESTRING(0 0,1 1…", "LINESTRING(0 0,1 1 1)", "POINT Z (1 2)", "GEOMETRYCOLLECTION(POINT(1 2),POINT Z (1 2 3))", "MULTIPOINT(POINT(1 2))", "CIRCULARSTRING(0 0,1 1,2 0)",
		strings.Repeat("GEOMETRYCOLLECTION(", 90) + "POINT(1 2)" + strings.Repeat(")", 90)} {
		if b, err := geomBytes(bad, geomLayout{}); err == nil {
			t.Errorf("%q was taken: %x", bad, b)
		}
	}
}

func TestGeometryTypedIntoCell(t *testing.T) {
	pt := wkb(binary.LittleEndian, uint32(1), 1.0, 2.0)
	my := append([]byte{0xE6, 0x10, 0, 0}, pt...)
	for _, c := range []struct {
		text      string
		orig      any
		typ, name string
		want      any // nil: refused
	}{
		{"SRID=4326;POINT(1 2)", nil, "point SRID 4326", "mysql", my},
		{`\x` + hex.EncodeToString(my), nil, "GEOMETRY", "mysql", my},
		{"here", nil, "geometry", "mysql", nil},
		{"POINT(1 2)", nil, "varchar(20)", "mysql", "POINT(1 2)"},
		{"POINT(1 2)", nil, "blob", "mysql", "POINT(1 2)"}, // nothing says that this column holds geometries
		{"POINT(1 2)", pt, "BLOB", "sqlite", pt},
		{"POINT(1 ", pt, "BLOB", "sqlite", nil}, // a slip, as \x with half a byte
		{"other", pt, "BLOB", "sqlite", "other"},
		{"POINT(1 2)", "0101", "geometry", "postgres", "POINT(1 2)"}, // the server reads it
		{"(1,2)", "(3,4)", "point", "postgres", "(1,2)"},
	} {
		got, err := EditedValue(c.text, c.orig, c.typ, c.name)
		same := got == nil && c.want == nil
		if b, ok := c.want.([]byte); ok {
			same = bytes.Equal(asSlice(got), b)
		} else if s, ok := c.want.(string); ok {
			same = got == any(s)
		}
		if !same || (err != nil) != (c.want == nil) {
			t.Errorf("%q into %s %s: %v %v", c.text, c.name, c.typ, got, err)
		}
	}
	if _, ok := GeomText(hex.EncodeToString(pt), "text"); ok {
		t.Error("text that is hex digits was taken for a geometry")
	}
}

func TestFilterByGeometryText(t *testing.T) {
	my := append([]byte{0xE6, 0x10, 0, 0}, wkb(binary.LittleEndian, uint32(1), 1.0, 2.0)...)
	d := MySQL.WithColumns([]Column{{Name: "p", Type: "point SRID 4326"}, {Name: "n", Type: "text"}})
	for _, v := range []string{"SRID=4326;POINT(1 2)", `\x` + hex.EncodeToString(my)} {
		w, args, err := FilterSet{Filters: []Filter{{Column: "p", Op: "=", Value: v, Enabled: true}}}.Where(d, nil, 1)
		if err != nil || w != "`p` = ?" || len(args) != 1 || !bytes.Equal(asSlice(args[0]), my) {
			t.Errorf("%s: %s %v %v", v, w, args, err)
		}
	}
}
