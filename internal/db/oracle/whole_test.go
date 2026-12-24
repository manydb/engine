package oracle

import (
	"strings"
	"testing"
)

// go-ora hands out the first 32 KB of a JSON value: the user's query is run as a subquery that reads it as a CLOB.
func TestWholeQuery(t *testing.T) {
	if got := wholeQuery("SELECT 1 FROM dual", []string{"NUMBER", "LongVarChar", "LongRaw"}, nil, -1); got != "" {
		t.Errorf("nothing to read again: %q", got)
	}
	types := []string{jsonBlob, jsonBlob, jsonClob, daysType, "NUMBER"}
	const with = "WITH manydb_q (c1, c2, c3, c4, c5) AS (\nSELECT j, b, c, i, id FROM t -- all\n) SELECT "
	for one, want := range map[int]string{-1: with + "JSON_SERIALIZE(c1 RETURNING CLOB), TO_BLOB(c2), TO_CLOB(c3), TO_CHAR(c4), c5 FROM manydb_q", 1: with + "TO_BLOB(c2) FROM manydb_q WHERE 1 = 0"} {
		if got := wholeQuery("SELECT j, b, c, i, id FROM t -- all;\n;", types, map[int]bool{1: true}, one); got != want {
			t.Errorf("%d: %q", one, got)
		}
	}
}

func TestCutValue(t *testing.T) {
	doc := `{"a":"` + strings.Repeat("x", cutAfter) + `"}`
	if !cutValue([]byte(doc[:cutAfter])) || !cutValue(doc[:cutAfter]) || !cutValue(`{"a":"`+strings.Repeat("é", cutAfter-6)) {
		t.Error("a cut value passes")
	}
	if cutValue([]byte(doc)) || cutValue(doc) || cutValue(doc[:cutAfter+1]) || cutValue([]byte("short")) || cutValue(nil) {
		t.Error("a whole value is refused")
	}
}
