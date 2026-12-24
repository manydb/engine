package sqlfmt

import "strings"

// Which words that look like keywords are names. Many engines take left, offset, end or values for a column, some of
// them tell upper from lower case there, and a name in capitals is then another column.

var (
	// after a keyword that waits for a value, these are keywords too; every other word there is a name
	startsValue = wordSet("SELECT CASE NOT NULL DISTINCT WITH FROM WHERE INSERT")
	follows     = map[string]map[string]bool{
		"NOT": wordSet("IN LIKE ILIKE BETWEEN EXISTS"), "CASE": wordSet("WHEN"), "ON": wordSet("CONFLICT UPDATE DELETE"), "DO": wordSet("NOTHING UPDATE"),
		"UPDATE": wordSet("SET"), "FOR": wordSet("UPDATE"), "INSERT": wordSet("INTO"), "DISTINCT": wordSet("ON"), "IF": wordSet("NOT EXISTS"),
		"SELECT": wordSet("ALL"), "UNION": wordSet("ALL"), "EXCEPT": wordSet("ALL"), "INTERSECT": wordSet("ALL"), "BY": wordSet("ALL"),
	}
	afterAs    = wordSet("SELECT WITH NOT INSERT UPDATE DELETE")
	namesNext  = wordSet("COLUMN TABLE INDEX VIEW TO DATABASE SCHEMA MEASUREMENT KEYSPACE")
	endsValue  = wordSet("NULL END ASC DESC GROUP ORDER PARTITION NOTHING")
	beforeStop = wordSet("NULL END ASC DESC DELETE DISTINCT NOTHING") // may stand in front of a comma, a closing bracket or FROM
)

// keyword is w in capitals when it is one of kw, "" when it is not. It makes no copy: it runs for every word.
func keyword(w string) string {
	var up [12]byte
	if len(w) > len(up) {
		return ""
	}
	for i := range len(w) {
		if up[i] = w[i]; w[i] >= 'a' && w[i] <= 'z' {
			up[i] -= 'a' - 'A'
		}
	}
	return kwText[string(up[:len(w)])]
}

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// markNames gives the words of one statement that are names, not keywords, the kind 'n'.
func markNames(t []tok) {
	var code []int
	for i, x := range t {
		if x.k != 'c' && x.k != 'b' {
			code = append(code, i)
		}
	}
	at := func(j int) tok {
		if j >= 0 && j < len(code) {
			return t[code[j]]
		}
		return tok{}
	}
	expect, cases := true, 0
	for j, i := range code {
		x, prev, next := t[i], at(j-1), at(j+1)
		up := ""
		if x.k == 'w' {
			up = keyword(x.s)
		}
		switch {
		case x.k == 'q':
			expect = false
			continue
		case x.k != 'w':
			switch x.s {
			case ")", "]", "}":
				expect = false
			case "*":
				expect = !expect // a product, or every column
			default:
				expect = true
			}
			continue
		case up == "":
			expect = false
			continue
		}
		before, nextUp := "", keyword(next.s)
		if prev.k == 'w' {
			before = strings.ToUpper(prev.s)
		}
		is := true
		switch {
		case prev.s == "." || next.s == ".":
			is = false
		case j == 0 || follows[before][up]:
		case before == "AS":
			is = afterAs[up] || up == "VALUES" && next.s == "("
		case namesNext[before]:
			is = false
		case expect:
			is = startsValue[up] || clauseLen(t, i) > 1 || joinMods[up] && clauseLen(t, i) > 0 || nextUp == "BY" && (up == "GROUP" || up == "ORDER" || up == "PARTITION") ||
				next.s == "(" && (up == "EXISTS" || up == "ALL" || up == "VALUES")
		case up == "END" && cases == 0, !beforeStop[up]:
			is = !(next.k == 'p' && (next.s == "," || next.s == ")") || nextUp == "FROM")
		}
		if !is {
			t[i].k, expect = 'n', false
			continue
		}
		switch up {
		case "CASE":
			cases++
		case "END":
			cases = max(cases-1, 0)
		}
		expect = !endsValue[up]
	}
}
