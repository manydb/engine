package db

import (
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	mysqlSpatial = regexp.MustCompile(`(?i)^(geometry|point|linestring|polygon|multipoint|multilinestring|multipolygon|geom(etry)?collection)\b`)
	geomStart    = regexp.MustCompile(`(?i)^\s*(SRID\s*=[^;]*;\s*)?(MULTI)?(POINT|LINESTRING|POLYGON|GEOMETRYCOLLECTION)\s*(ZM|Z|M)?\s*(\(|EMPTY\b)`)
)

// holdsGeom: a column of this type takes a geometry only as bytes. PostGIS, CockroachDB and SQL Server read the text themselves.
func holdsGeom(dialect, colType string) bool {
	name, _, _ := strings.Cut(dialect, "+") // Capabilities.Lexer adds the rules for strings
	return name == "mysql" && mysqlSpatial.MatchString(colType)
}

// geomBytes reads the text of WKT as bytes in the layout l. It takes what the servers write as well: blanks anywhere, POINTZ,
// POINT(1 2 3) for a Z, MULTIPOINT(1 2,3 4).
func geomBytes(text string, l geomLayout) ([]byte, error) {
	bad := func() ([]byte, error) {
		return nil, fmt.Errorf("not a geometry: %s. It is written like POINT(1 2) or SRID=4326;POINT(1 2)", clipText(text, 60))
	}
	srid, rest := uint64(0), strings.TrimSpace(text)
	if len(rest) > 4 && strings.EqualFold(rest[:4], "SRID") {
		n, wkt, _ := strings.Cut(rest[4:], ";")
		n, ok := strings.CutPrefix(strings.TrimSpace(n), "=")
		var err error
		if srid, err = strconv.ParseUint(strings.TrimSpace(n), 10, 32); !ok || err != nil {
			return bad()
		}
		rest = wkt
	}
	p := &wktParser{geomLayout: l, order: binary.LittleEndian}
	if l.big {
		p.order = binary.BigEndian
	}
	if !l.mysql && srid != 0 {
		p.srid, p.ewkb = uint32(srid), true
	}
	p.toks = strings.Fields(strings.NewReplacer("(", " ( ", ")", " ) ", ",", " , ").Replace(rest))
	if l.mysql {
		p.b = binary.LittleEndian.AppendUint32(nil, uint32(srid))
	}
	if !p.geom(0, geomDims{}) || len(p.toks) > 0 {
		return bad()
	}
	return p.b, nil
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

type wktParser struct {
	geomLayout
	order interface {
		binary.ByteOrder
		binary.AppendByteOrder
	}
	srid uint32
	toks []string // left to read
	b    []byte
}

func (p *wktParser) take(tok string) bool {
	if len(p.toks) == 0 || !strings.EqualFold(p.toks[0], tok) {
		return false
	}
	p.toks = p.toks[1:]
	return true
}

// geom reads a geometry with its name; in are the dimensions of the collection it is part of.
func (p *wktParser) geom(depth int, in geomDims) bool {
	if len(p.toks) == 0 || depth > 64 {
		return false
	}
	name, tag := strings.ToUpper(p.toks[0]), ""
	p.toks = p.toks[1:]
	kind := slices.Index(geomNames, name)
	for _, t := range []string{"ZM", "Z", "M"} {
		if base, ok := strings.CutSuffix(name, t); ok && kind < 1 {
			kind, tag = slices.Index(geomNames, base), t
		}
		if tag == "" && p.take(t) {
			tag = t
		}
	}
	if kind < 1 {
		return false
	}
	dims := geomDims{strings.HasPrefix(tag, "Z"), strings.HasSuffix(tag, "M")}
	if tag == "" {
		dims = in
		if n := p.numbers(); depth == 0 && n > 2 { // PostGIS writes a Z without saying so
			dims = geomDims{true, n > 3}
		}
	}
	return (depth == 0 || dims == in) && p.body(depth, uint32(kind), dims)
}

// numbers says how many numbers the next coordinate has.
func (p *wktParser) numbers() (n int) {
	for _, t := range p.toks {
		if _, err := strconv.ParseFloat(t, 64); err == nil {
			n++
		} else if n > 0 {
			break
		}
	}
	return n
}

// body reads what follows the name.
func (p *wktParser) body(depth int, kind uint32, dims geomDims) bool {
	code, first := kind+dims.iso(), byte(1)
	if p.big {
		first = 0
	}
	if p.ewkb {
		code = kind
		if dims.z {
			code |= ewkbZ
		}
		if dims.m {
			code |= ewkbM
		}
	}
	srid := depth == 0 && p.srid != 0
	if srid {
		code |= ewkbSRID
	}
	p.b = p.order.AppendUint32(append(p.b, first), code)
	if srid {
		p.b = p.order.AppendUint32(p.b, p.srid)
	}
	coord := func() bool { return p.coord(dims.n()) }
	switch kind {
	case geomPoint:
		if p.take("EMPTY") {
			for range dims.n() {
				p.b = p.order.AppendUint64(p.b, 0x7ff8000000000000) // the NaN that the servers write
			}
			return true
		}
		if !p.take("(") {
			return depth > 0 && coord() // MULTIPOINT(1 2,3 4)
		}
		return coord() && p.take(")")
	case 2:
		return p.list(coord)
	case 3:
		return p.list(func() bool { return p.list(coord) })
	case geomCollection:
		return p.list(func() bool { return p.geom(depth+1, dims) })
	}
	return p.list(func() bool { return p.body(depth+1, kind-geomMulti, dims) })
}

func (p *wktParser) coord(n int) bool {
	for range n {
		if len(p.toks) == 0 {
			return false
		}
		f, err := strconv.ParseFloat(p.toks[0], 64)
		if err != nil {
			return false
		}
		p.toks, p.b = p.toks[1:], p.order.AppendUint64(p.b, math.Float64bits(f))
	}
	return true
}

func (p *wktParser) list(item func() bool) bool {
	at := len(p.b)
	p.b = p.order.AppendUint32(p.b, 0)
	if p.take("EMPTY") {
		return true
	}
	if !p.take("(") {
		return false
	}
	n := uint32(1)
	for ; item(); n++ {
		if !p.take(",") {
			p.order.PutUint32(p.b[at:], n)
			return p.take(")")
		}
	}
	return false
}
