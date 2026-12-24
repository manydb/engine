package duckdb

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

var floatRe = regexp.MustCompile(`\bFLOAT\b`)

// shortFloats writes the FLOAT numbers inside a value of type typ (a list, struct, map or union, as JSON) with the digits that
// name them: the tool prints them as doubles, 0.1 as 0.10000000149011612. All else stays as it is.
func shortFloats(raw json.RawMessage, typ string) json.RawMessage {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || !floatRe.MatchString(typ) {
		return raw
	}
	if typ == "FLOAT" {
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil { // null, "NaN"
			return raw
		}
		if s := sqlbase.Short(float32(f)); s != f {
			return jsonNumber(s)
		}
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	open, err := dec.Token()
	if err != nil {
		return raw
	}
	var out bytes.Buffer
	switch open {
	case json.Delim('['):
		at := strings.LastIndexByte(typ, '[')
		if at < 0 || !strings.HasSuffix(typ, "]") {
			return raw
		}
		for dec.More() {
			var v json.RawMessage
			if dec.Decode(&v) != nil {
				return raw
			}
			out.WriteByte(',')
			out.Write(shortFloats(v, typ[:at]))
		}
		return closed(out.Bytes(), '[', ']')
	case json.Delim('{'):
		of := fieldTypes(typ)
		if of == nil {
			return raw
		}
		for dec.More() {
			k, err := dec.Token()
			var v json.RawMessage
			if err != nil || dec.Decode(&v) != nil {
				return raw
			}
			name, _ := k.(string)
			out.WriteByte(',')
			enc := json.NewEncoder(&out)
			enc.SetEscapeHTML(false)
			if enc.Encode(name) != nil {
				return raw
			}
			out.WriteByte(':')
			out.Write(shortFloats(v, of(name)))
		}
		return closed(out.Bytes(), '{', '}')
	}
	return raw
}

// jsonNumber writes f as DuckDB's to_json does, which a filter compares with (db's duckShown): 3.4e38, 10000000000000000.0.
func jsonNumber(f float64) json.RawMessage {
	b, err := json.Marshal(f)
	if err != nil {
		return nil // no NaN and no Infinity gets here
	}
	b = bytes.Replace(b, []byte("e+"), []byte("e"), 1)
	if !bytes.ContainsAny(b, ".e") {
		b = append(b, ".0"...)
	}
	return b
}

// closed puts brackets around parts that each start with a comma.
func closed(parts []byte, open, end byte) json.RawMessage {
	return append(append([]byte{open}, bytes.TrimPrefix(parts, []byte{','})...), end)
}

// fieldTypes answers the type of a field of STRUCT(a FLOAT, "b c" INTEGER) or UNION(...), and of the values of MAP(VARCHAR, FLOAT);
// nil for any other type.
func fieldTypes(typ string) func(name string) string {
	word, names, types := db.DuckDBFields(typ)
	switch word {
	case "":
		return nil
	case "MAP":
		return func(string) string { return types[1] }
	}
	return func(name string) string {
		if i := slices.Index(names, name); i >= 0 {
			return types[i]
		}
		return ""
	}
}
