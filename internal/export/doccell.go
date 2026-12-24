package export

import (
	"encoding/gob"
	"encoding/json"
	"slices"
	"strings"

	"manydb/internal/db"
)

func init() { gob.Register(docCell{}) }

// docCell is a value of a MongoDB document or a DynamoDB item on its way into a Parquet file: the cell alone does not say
// whether a text was an ObjectId, a decimal or a document.
type docCell struct {
	V any
	J string // as the document has it, "" for a text, which V has
	K pqKind
}

// docCells is res with its values as docCells, where it has the documents.
func docCells(res *db.Result, dialect string) *db.Result {
	if dialect != "mongo" && dialect != "partiql" || len(res.Docs) != len(res.Rows) {
		return res
	}
	out := *res
	out.Rows = slices.Clone(res.Rows)
	for k, r := range res.Rows {
		doc := docFields(res.Docs[k])
		r = slices.Clone(r)
		for i, v := range r {
			raw := ""
			if i < len(res.Columns) {
				raw = string(doc[res.Columns[i].Name])
			}
			if v == nil || db.IsNull(v) || v == db.Masked || raw == "" {
				continue
			}
			c := docCell{V: v, J: raw, K: docKind(dialect, v, raw)}
			if c.K == pqText {
				c.J = ""
			}
			r[i] = c
		}
		out.Rows[k] = r
	}
	return &out
}

func docKind(dialect string, v any, raw string) pqKind {
	k := kindOf(v)
	mongo := dialect == "mongo"
	switch {
	case mongo && k == pqInt && raw[0] != '{':
		return pqInt32
	case mongo && k == pqStamp:
		return pqInstant
	case mongo && k == pqBytes && !strings.Contains(raw, `"subType":"00"`): // the bytes alone do not say it
		return pqJSON
	case k != pqText || raw[0] == '"':
		return k
	case mongo && strings.HasPrefix(raw, `{"$oid":`):
		return pqObjectID
	case mongo && strings.HasPrefix(raw, `{"$numberDecimal":`), !mongo && strings.IndexByte("-0123456789", raw[0]) >= 0:
		return pqDecimal
	case mongo && (strings.HasPrefix(raw, `{"$binary":`) || strings.HasPrefix(raw, `{"$uuid":`)): // its bytes are shown as a text
		return pqUUID
	}
	return pqJSON
}

// mergeDoc is merge for the values of documents: what has nothing in common is written as JSON, which says what each one is.
func mergeDoc(dialect string, a, b pqKind) pqKind {
	whole := func(k pqKind) bool { return k == pqInt || k == pqInt32 }
	switch {
	case a == pqUnknown || a == b:
		return b
	case whole(a) && whole(b):
		return pqInt
	case whole(a) && b == pqDouble || a == pqDouble && whole(b):
		return pqDouble
	case dialect == "partiql" && (whole(a) && b == pqDecimal || a == pqDecimal && whole(b)): // one type there
		return pqDecimal
	}
	return pqJSON
}

// json is the value as JSON text.
func (d docCell) json() string {
	if s, ok := d.V.(string); ok && d.J == "" {
		return jsonText(s)
	}
	return d.J
}

func jsonText(s string) string {
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(db.HoldText(s)) // a string cannot fail
	return db.HeldJSON(strings.TrimSuffix(b.String(), "\n"))
}

// docFields are the fields of a document as its JSON text has them.
func docFields(doc string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	if json.Unmarshal([]byte(doc), &out) != nil {
		return nil
	}
	return out
}
