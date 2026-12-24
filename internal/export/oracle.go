package export

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	oracleText  = 4000 // bytes that one text literal holds in SQL
	oracleBytes = 2000 // and one HEXTORAW, whose digits are such a text
	oraclePiece = 2000 // bytes of a literal in a block: SQL*Plus refuses a line of 2,500 (5,000 since 12.2)
)

// oracleBlock is the row as a PL/SQL block, "" when all its values fit into literals: a longer one is put together in a
// variable. The / that runs the block is what SQL*Plus and the import look for.
func (e *sqlEnc) oracleBlock(vals []any, lits []string) string {
	var decl, body strings.Builder
	for i, v := range vals {
		typ, name := e.types[i], fmt.Sprintf("v%d", i+1)
		switch x := v.(type) {
		case string:
			if len(x) <= oracleText {
				continue
			}
			lits[i] = name
			switch { // a literal is converted to these, a CLOB is not
			case typ == "xmltype":
				lits[i] = "XMLTYPE(" + name + ")"
			case typ == "json":
				lits[i] = "JSON(" + name + ")"
			case typ == "vector":
				lits[i] = "TO_VECTOR(" + name + ")"
			}
			fmt.Fprintf(&decl, "  %s CLOB;\n", name)
			fmt.Fprintf(&body, "  DBMS_LOB.CREATETEMPORARY(%s, TRUE);\n", name)
			for x != "" {
				n := oracleCut(x)
				fmt.Fprintf(&body, "  DBMS_LOB.APPEND(%s, %s);\n", name, e.d.Literal(x[:n]))
				x = x[n:]
			}
		case []byte:
			if len(x) <= oracleBytes || typ == "raw" { // a RAW is only longer where the server takes longer literals
				continue
			}
			lits[i] = name
			fmt.Fprintf(&decl, "  %s BLOB;\n", name)
			fmt.Fprintf(&body, "  DBMS_LOB.CREATETEMPORARY(%s, TRUE);\n", name)
			for len(x) > 0 {
				n := min(len(x), oraclePiece/2)
				fmt.Fprintf(&body, "  DBMS_LOB.WRITEAPPEND(%s, %d, %s);\n", name, n, e.d.Literal(x[:n]))
				x = x[n:]
			}
		}
	}
	if decl.Len() == 0 {
		return ""
	}
	return "DECLARE\n" + decl.String() + "BEGIN\n" + body.String() + "  " + e.ins + strings.Join(lits, ", ") + ");\nEND;\n/\n"
}

// oracleCut is how much of s goes into one literal: whole letters, and a quote counts twice.
func oracleCut(s string) int {
	size := 0
	for i := 0; i < len(s); {
		_, n := utf8.DecodeRuneInString(s[i:])
		if size += n; s[i] == '\'' {
			size++
		}
		if size > oraclePiece {
			return i
		}
		i += n
	}
	return len(s)
}
