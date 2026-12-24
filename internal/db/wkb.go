package db

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
)

// WKT is how both programs show a geometry: the bytes of a cell, (E)WKB (PostGIS) or MySQL's internal value (4-byte SRID and WKB),
// as SRID=4326;POINT(1 2). That is what PostGIS and MySQL print: no blank before the bracket or after a comma, a blank around Z, M
// and ZM, as in POINT Z (1 2 3), and the SRID in front when there is one. The numbers come in the order they are stored in, x
// (longitude) first; MySQL 8 itself prints SRID 4326 latitude first.
// Point, LineString, Polygon, their Multi* forms and GeometryCollection are supported, in little or big endian, with Z/M ordinates
// (ISO or EWKB style). ok is false for anything else, and for what the text could not hold. geomBytes reads the text back.
func WKT(b []byte) (string, bool) {
	s, _, ok := readGeom(b)
	return s, ok
}

var geoType = regexp.MustCompile(`(?i)^(\w+\.)?(geometry|geography)\b`)

// GeomText is WKT for a cell of a column of type typ: PostGIS and CockroachDB send a geometry as the hex digits of its bytes.
func GeomText(v any, typ string) (string, bool) {
	switch x := v.(type) {
	case []byte:
		return WKT(x)
	case string:
		if len(x) >= 18 && geoType.MatchString(typ) {
			if b, err := hex.DecodeString(x); err == nil {
				return WKT(b)
			}
		}
	}
	return "", false
}

// geomLayout is how the bytes of a geometry are laid out.
type geomLayout struct {
	mysql bool // the SRID in 4 bytes, then WKB
	big   bool // big endian
	ewkb  bool // the type code has PostGIS's flags for the SRID, Z and M, not ISO's 1000, 2000 and 3000
}

func readGeom(b []byte) (string, geomLayout, bool) {
	if d, ok := readWKB(b); ok {
		return withSRID(d.srid, d.out), d.top, true
	}
	if len(b) > 4 {
		if d, ok := readWKB(b[4:]); ok && d.srid == 0 {
			d.top.mysql = true
			return withSRID(binary.LittleEndian.Uint32(b), d.out), d.top, true
		}
	}
	return "", geomLayout{}, false
}

func withSRID(srid uint32, wkt []byte) string {
	if srid == 0 {
		return string(wkt)
	}
	return "SRID=" + strconv.FormatUint(uint64(srid), 10) + ";" + string(wkt)
}

func readWKB(b []byte) (*wkbReader, bool) {
	d := &wkbReader{b: b}
	return d, d.geom(0, 0) == nil && len(d.b) == 0
}

type wkbReader struct {
	b, out []byte
	// of the outermost geometry
	top  geomLayout
	srid uint32
	dims geomDims
}

var geomNames = []string{1: "POINT", 2: "LINESTRING", 3: "POLYGON", 4: "MULTIPOINT", 5: "MULTILINESTRING", 6: "MULTIPOLYGON", 7: "GEOMETRYCOLLECTION"}

const (
	geomPoint      = 1
	geomMulti      = 3 // what a Multi* has over the kind of its members
	geomCollection = 7

	ewkbZ, ewkbM, ewkbSRID = 0x80000000, 0x40000000, 0x20000000
)

type geomDims struct{ z, m bool }

func (d geomDims) n() int {
	n := 2
	if d.z {
		n++
	}
	if d.m {
		n++
	}
	return n
}

func (d geomDims) String() string {
	return [...]string{"", "Z", "M", "ZM"}[d.iso()/1000]
}

// iso is what ISO WKB adds to the type code.
func (d geomDims) iso() (n uint32) {
	if d.z {
		n += 1000
	}
	if d.m {
		n += 2000
	}
	return n
}

var errWKB = errors.New("bad wkb")

func (d *wkbReader) u32(o binary.ByteOrder) (uint32, error) {
	if len(d.b) < 4 {
		return 0, errWKB
	}
	v := o.Uint32(d.b)
	d.b = d.b[4:]
	return v, nil
}

// geom reads a geometry; in is the kind of the one it is part of, 0 for the outermost.
func (d *wkbReader) geom(depth int, in uint32) error {
	if depth > 64 || len(d.b) < 5 { // each level costs >= 9 bytes, so this only bounds the recursion
		return errWKB
	}
	var o binary.ByteOrder = binary.LittleEndian
	switch d.b[0] {
	case 0:
		o = binary.BigEndian
	case 1:
	default:
		return errWKB
	}
	big := d.b[0] == 0
	d.b = d.b[1:]
	t, err := d.u32(o)
	if err != nil {
		return err
	}
	dims, ewkb, srid := geomDims{t&ewkbZ != 0, t&ewkbM != 0}, t&(ewkbZ|ewkbM|ewkbSRID) != 0, uint32(0)
	if t&ewkbSRID != 0 {
		if srid, err = d.u32(o); err != nil {
			return err
		}
	}
	t &= 0x0fffffff
	switch t / 1000 { // ISO codes: 1000 Z, 2000 M, 3000 ZM
	case 0:
	case 1:
		dims.z = true
	case 2:
		dims.m = true
	case 3:
		dims = geomDims{true, true}
	default:
		return errWKB
	}
	t %= 1000
	if t == 0 || int(t) >= len(geomNames) {
		return errWKB
	}
	if depth == 0 {
		d.top, d.srid, d.dims = geomLayout{big: big, ewkb: ewkb}, srid, dims
	} else if dims != d.dims || srid != 0 && srid != d.srid || in != geomCollection && t != in-geomMulti { // the text has one SRID and one Z or M for all
		return errWKB
	}
	named := depth == 0 || in == geomCollection // members of Multi* omit their type name: MULTIPOINT((1 2),(3 4))
	if named {
		d.out = append(d.out, geomNames[t]...)
		if tag := dims.String(); tag != "" {
			d.out = append(append(d.out, ' '), tag...)
		}
	}
	at := len(d.out)
	switch t {
	case geomPoint:
		err = d.point(o)
	case 2:
		err = d.list(o, func() error { return d.coords(o) })
	case 3:
		err = d.list(o, func() error { return d.list(o, func() error { return d.coords(o) }) })
	default:
		err = d.list(o, func() error { return d.geom(depth+1, t) })
	}
	if err == nil && named && (dims.iso() != 0 || d.out[at] == 'E') { // POINT(1 2), but POINT EMPTY and POINT Z (1 2 3)
		d.out = slices.Insert(d.out, at, ' ')
	}
	return err
}

// point is a coordinate in brackets; one of nothing but NaN is the empty point.
func (d *wkbReader) point(o binary.ByteOrder) error {
	at, n := len(d.out), 8*d.dims.n()
	empty := len(d.b) >= n
	for i := 0; empty && i < n; i += 8 {
		empty = math.IsNaN(math.Float64frombits(o.Uint64(d.b[i:])))
	}
	d.out = append(d.out, '(')
	err := d.coords(o)
	d.out = append(d.out, ')')
	if empty {
		d.out = append(d.out[:at], "EMPTY"...)
	}
	return err
}

func (d *wkbReader) coords(o binary.ByteOrder) error {
	n := d.dims.n()
	if len(d.b) < 8*n {
		return errWKB
	}
	for i := range n {
		if i > 0 {
			d.out = append(d.out, ' ')
		}
		f := math.Float64frombits(o.Uint64(d.b))
		d.b = d.b[8:]
		d.out = append(d.out, FormatValue(f)...)
	}
	return nil
}

// list writes "(" item,item ")" where the count precedes the items.
func (d *wkbReader) list(o binary.ByteOrder, item func() error) error {
	n, err := d.u32(o)
	if err != nil || int(n) > len(d.b) {
		return errWKB
	}
	if n == 0 {
		d.out = append(d.out, "EMPTY"...)
		return nil
	}
	for i := range n {
		if i == 0 {
			d.out = append(d.out, '(')
		} else {
			d.out = append(d.out, ',')
		}
		if err := item(); err != nil {
			return err
		}
	}
	d.out = append(d.out, ')')
	return nil
}
