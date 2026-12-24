package oracle

import (
	"strings"
	"testing"
)

// The user's query is run as a subquery whose columns are converted where go-ora does not read them right.
func TestWrapped(t *testing.T) {
	var cols []column
	for _, line := range []string{`119""""J`, `113"y"""B`, `113""""P`, `112""""C`, `183""""I`, `2""""ID`, `127""""V`, `109""SYS"XMLTYPE"X`, `109"y"A"NUMS"L`, `109""A"it's"A||"b"`, `111""A"PT"R`, `58""SYS"ANYDATA"D`} {
		cols = append(cols, parseColumn(line))
	}
	if cols[9].name != `A||"b"` || cols[9].as != "it's" || cols[5].as != "" || cols[5].name != "ID" || cols[1].as != jsonBlob || cols[2].as != "LongRaw" {
		t.Errorf("%+v", cols)
	}
	if got, want := wrapped("SELECT j FROM t -- all", cols, true), `WITH manydb_q ("C1", "C2", "C3", "C4", "C5", "C6", "C7", "C8", "C9", "C10", "C11", "C12") AS (`+"\nSELECT j FROM t -- all\n) SELECT /*+ NO_MERGE(manydb_q) */ "+strings.Join([]string{
		`JSON_SERIALIZE("C1" RETURNING CLOB)`, `"C2"`, `"C3"`, `"C4"`, `TO_CHAR("C5")`, `"C6"`, `JSON_SERIALIZE(FROM_VECTOR("C7" RETURNING CLOB) RETURNING CLOB)`, `XMLSERIALIZE(CONTENT "C8" AS CLOB)`,
		`CASE WHEN "C9" IS NOT NULL THEN JSON_QUERY(JSON_OBJECT('v' VALUE "C9" NULL ON NULL RETURNING CLOB), '$.v' RETURNING CLOB) END`, `CASE WHEN "C10" IS NOT NULL THEN 'A.it''s (not shown)' END`, `CASE WHEN "C11" IS NOT NULL THEN 'REF A.PT (not shown)' END`,
		`CASE WHEN "C12" IS NOT NULL THEN 'ANYDATA ' || SYS.ANYDATA.GETTYPENAME("C12") END`}, ", ")+" FROM manydb_q"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	if got, want := wrapped("SELECT j, id FROM t", []column{cols[0], cols[5]}, false), "SELECT /*+ NO_MERGE(manydb_q) */ JSON_SERIALIZE(\"J\" RETURNING CLOB), \"ID\" FROM (\nSELECT j, id FROM t\n) manydb_q"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}

// go-ora takes a RETURN before an INTO for a clause that fills variables, and a bound text is the only thing it sends.
func TestDescribeQueryIsAPlainQuery(t *testing.T) {
	if strings.Contains(strings.ToUpper(describeQuery), "INTO") || strings.Count(describeQuery, ":1") != 1 {
		t.Error(describeQuery)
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
