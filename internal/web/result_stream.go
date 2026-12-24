package web

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"io"

	"manydb/internal/db"
)

// encodeJSON writes v as JSON. A result with rows goes out row by row: as one text a page of large values takes several times
// its size in memory (binary as hex digits, and then the whole answer again).
func encodeJSON(w io.Writer, v any) error {
	res, ok := v.(resultJSON)
	if !ok || res.rows == nil {
		return json.NewEncoder(w).Encode(v)
	}
	head, err := json.Marshal(struct {
		resultJSON
		Cells any `json:"cells,omitempty"` // hides the one of resultJSON
		Docs  any `json:"docs,omitempty"`
	}{resultJSON: res})
	if err != nil {
		return err
	}
	b := bufio.NewWriterSize(w, 64<<10) // it keeps the first error for Flush
	b.Write(head[:len(head)-1])
	b.WriteString(`,"cells":[`)
	for i, row := range res.rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('[')
		for j, v := range row {
			if j > 0 {
				b.WriteByte(',')
			}
			if err := writeCell(b, v); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	}
	b.WriteByte(']')
	if len(res.Docs) > 0 {
		b.WriteString(`,"docs":[`)
		for i, d := range res.Docs {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeText(b, d); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	}
	b.WriteString("}\n")
	return b.Flush()
}

// writeCell writes a cell as toJSON gives it: null, or its sentText.
func writeCell(b *bufio.Writer, v any) error {
	if db.IsNull(v) {
		_, err := b.WriteString("null")
		return err
	}
	if raw, ok := db.Unicode(v).([]byte); ok {
		b.WriteString(`"\\x`)
		hex.NewEncoder(b).Write(raw)
		_, err := b.WriteString(`"`)
		return err
	}
	return writeText(b, db.FormatValue(v))
}

func writeText(b *bufio.Writer, s string) error {
	t, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = b.Write(t)
	return err
}
