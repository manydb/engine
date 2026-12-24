package oracle

import (
	"strings"
	"testing"

	goora "github.com/sijms/go-ora/v2"

	"manydb/internal/db"
)

// go-ora binds a longer text as a LONG, which Oracle takes only once in an INSERT.
func TestLongValuesAreSentAsLOBs(t *testing.T) {
	text := strings.Repeat("x", 32768)
	for _, typ := range []string{"CLOB", "NCLOB", "JSON", "XMLTYPE"} {
		b, ok := long(typ, text).(db.BoundAs)
		if c, _ := b.Arg.(goora.Clob); !ok || c.String != text || b.Val != text {
			t.Errorf("%s is not bound as a CLOB", typ)
		}
	}
	if b, _ := long("BLOB", []byte(text)).(db.BoundAs); string(b.Arg.(goora.Blob).Data) != text {
		t.Error("a BLOB")
	}
	if long("CLOB", text[1:]) != text[1:] || long("LONG", text) != text || long("CLOB", nil) != nil {
		t.Error("a value that needs no LOB changed")
	}
}
