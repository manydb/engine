package export

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/db"
)

// Oracle takes 4,000 bytes of text in one literal, and 2,000 bytes of binary data.
func TestOracleLongValues(t *testing.T) {
	out := func(vals ...any) string {
		t.Helper()
		res := &db.Result{Columns: []db.ResultColumn{{Name: "ID", Type: "NUMBER"}, {Name: "C", Type: "CLOB"}, {Name: "B", Type: "BLOB"}, {Name: "X", Type: "XMLTYPE"}, {Name: "J", Type: "JSON"}}}
		res.Rows = [][]any{append([]any{int64(1)}, vals...)}
		var b bytes.Buffer
		if err := Write(&b, res, Options{Format: "sql", Table: "T", Dialect: "oracle"}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	const ins = `INSERT INTO "T" ("ID", "C", "B", "X", "J") VALUES (1, `
	if got := out(strings.Repeat("é", 2000), make([]byte, 2000), "<a/>", "{}"); !strings.HasPrefix(got, ins) || !strings.HasSuffix(got, "'), '<a/>', '{}');\n") {
		t.Errorf("a row that fits changed: %.300s", got)
	}
	long := strings.Repeat("it's é漢\n", 900)
	bin := bytes.Repeat([]byte{0, 1, 255}, 1001)
	got := out(long, bin, "<a>"+long+"</a>", `"`+strings.Repeat("j", 4000)+`"`)
	if !strings.HasSuffix(got, "  "+ins+"v2, v3, XMLTYPE(v4), JSON(v5));\nEND;\n/\n") || !strings.HasPrefix(got, "DECLARE\n  v2 CLOB;\n  v3 BLOB;\n  v4 CLOB;\n  v5 CLOB;\nBEGIN\n") {
		t.Errorf("%.200s ... %s", got, got[len(got)-200:])
	}
	text, hex := "", ""
	for _, m := range regexp.MustCompile(`APPEND\(v2, '((?:[^']|'')*)'\);`).FindAllStringSubmatch(got, -1) {
		if len(m[1]) > oraclePiece {
			t.Errorf("a literal of %d bytes", len(m[1]))
		}
		text += strings.ReplaceAll(m[1], "''", "'")
	}
	for _, m := range regexp.MustCompile(`WRITEAPPEND\(v3, \d+, HEXTORAW\('(\w*)'\)\);`).FindAllStringSubmatch(got, -1) {
		hex += m[1]
	}
	if text != long || hex != strings.Repeat("0001ff", 1001) {
		t.Errorf("the pieces are not the value: %d of %d letters, %d of %d digits", len(text), len(long), len(hex), 2*len(bin))
	}
	if st := db.Split("oracle", got+got); len(st) != 2 { // what the import sends
		t.Errorf("%d statements", len(st))
	}
}

// A BFILE is written as the driver spells it, and an ANYDATA, which SQL has no literal for, is refused instead of left out.
func TestOracleTypesWithoutLiterals(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "F", Type: "BFILE"}, {Name: "A", Type: "ANYDATA"}}, Rows: [][]any{{"BFILENAME('D', 'f')", nil}}}
	o := Options{Format: "sql", Table: "T", Dialect: "oracle"}
	var b bytes.Buffer
	if err := Write(&b, res, o); err != nil || b.String() != `INSERT INTO "T" ("F", "A") VALUES (BFILENAME('D', 'f'), NULL);`+"\n" {
		t.Errorf("%s %v", b.String(), err)
	}
	res.Rows[0][1] = "ANYDATA SYS.NUMBER"
	if err := Write(&b, res, o); err == nil || !strings.Contains(err.Error(), "column 2") {
		t.Errorf("%v", err)
	}
	e := &sqlEnc{w: &b, d: mustDialect(t, "oracle"), o: o} // a value of a user's type is shown in a form that no INSERT takes
	if _, err := e.columns([]db.Column{{Name: "ID", Type: "NUMBER"}, {Name: "P", Type: "PT", Shown: "x"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.head([]string{"ID", "P"}, []string{"number", "pt"}); err != nil {
		t.Fatal(err)
	}
	if err := e.row([]any{int64(1), nil}); err != nil {
		t.Errorf("NULL: %v", err)
	}
	if err := e.row([]any{int64(1), "{}"}); err == nil || !strings.Contains(err.Error(), "column P is of type PT") {
		t.Errorf("%v", err)
	}
}

func mustDialect(t *testing.T, name string) db.Dialect {
	t.Helper()
	d, ok := db.DialectFor(name)
	if !ok {
		t.Fatal(name)
	}
	return d
}
