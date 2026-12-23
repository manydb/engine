package db

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// typeStrings and typeNames match a string or a quoted name of a type at the start of the text, for the dialects whose
// strings know a backslash; the rest has typeString and typeName. A match ends where the server ends it.
var (
	typeStrings = map[string]*regexp.Regexp{
		"clickhouse": regexp.MustCompile(`^'(?:[^'\\\x00-\x1f]|''|\\[^\x00-\x1f])*'`),
		"snowflake":  regexp.MustCompile(`^'(?:[^'\\\x00-\x1f]|''|\\[^\x00-\x1f])*'`),
		"bigquery":   regexp.MustCompile(`^'(?:[^'\\\x00-\x1f]|\\[^\x00-\x1f])*'`),     // '' is not a quote there, and three open another kind of string
		"mysql":      regexp.MustCompile(`^'(?:[^'\\\x00-\x1f]|''|\\[^'\x00-\x1f])*'`), // no \': NO_BACKSLASH_ESCAPES would end the string at it
	}
	typeTicks = map[string]*regexp.Regexp{
		"clickhouse": regexp.MustCompile("^`(?:[^`\\\\\\x00-\\x1f]|``|\\\\[^\\x00-\\x1f])+`"),
		"bigquery":   regexp.MustCompile("^`(?:[^`\\\\\\x00-\\x1f]|\\\\[^\\x00-\\x1f])+`"),
	}
	typeString = regexp.MustCompile(`^'(?:[^'\\\x00-\x1f]|'')*'`)
	typeName   = regexp.MustCompile(`^"[^"\\\[\]'\x00-\x1f]+"`)
	typeArray  = regexp.MustCompile(`^\[\d*\]`)
	typeToken  = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*|\d+|[(),.<>=*-]| +)`)
	// wideEscape: a character beyond ASCII and a backslash, which some MySQL character sets take for one character
	wideEscape = regexp.MustCompile(`[^\x00-\x7f]\\`)
)

// typeWords cannot stand in a type outside quotes: they begin another clause of the column, or another statement.
var typeWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`CREATE DROP ALTER INSERT UPDATE DELETE SELECT MERGE TRUNCATE GRANT REVOKE DENY EXEC EXECUTE CALL BEGIN
		COMMIT ROLLBACK DECLARE COPY ATTACH DETACH PRAGMA VACUUM REPLACE INTO FROM WHERE RENAME ADD MODIFY CONSTRAINT DEFAULT REFERENCES CHECK
		PRIMARY FOREIGN UNIQUE KEY GENERATED ALWAYS AS IDENTITY AUTO_INCREMENT AUTOINCREMENT NOT NULL COMMENT OPTIONS ON USING TTL CODEC
		MATERIALIZED ALIAS EPHEMERAL ENGINE STORED VIRTUAL INVISIBLE VISIBLE MASKED ENCRYPT ENCRYPTED FOR DO SHUTDOWN KILL BACKUP RESTORE USE`) {
		typeWords[w] = true
	}
}

// CheckType refuses a text that is not one column type of dialect. The planners write a type into CREATE TABLE and
// ALTER TABLE as it is, and it comes from a client or, on SQLite, from whoever made the file. Its brackets have to
// balance, its strings and quoted names have to end where the server's own tokenizer ends them, and no word of another
// clause may stand outside of them, so that the server cannot find the end of the statement in it. What a nested or
// long type needs is let through: timestamp(3) with time zone, Enum8('it\'s' = 1), Map(String, Array(UInt8)),
// STRUCT<a INT64>, int[], app."My Mood", STRING COLLATE 'und:ci'.
func CheckType(dialect, t string) error {
	lexer := dialect // may be Capabilities.Lexer
	dialect, _ = cutLexer(dialect)
	if strings.TrimSpace(t) == "" || len(t) > 4000 {
		return errors.New("a type of 1 to 4000 characters is required")
	}
	var toks []string // as scan answers them: a string is ', a quoted name is "
	var plain strings.Builder
	var open []byte
	prev := func() string {
		if len(toks) == 0 {
			return ""
		}
		return toks[len(toks)-1]
	}
	for i := 0; i < len(t); {
		c := t[i]
		switch {
		case c == '\'':
			re := typeStrings[dialect]
			if re == nil {
				re = typeString
			}
			m := re.FindString(t[i:])
			inside := len(open) > 0 && open[len(open)-1] == ')' && slices.Contains([]string{"(", ",", "="}, prev())
			if m == "" || strings.HasPrefix(t[i+len(m):], "'") || dialect == "mysql" && wideEscape.MatchString(m) || !inside && prev() != "COLLATE" {
				return fmt.Errorf("a string is not expected at character %d", i+1)
			}
			toks = append(toks, "'")
			plain.WriteString(m)
			i += len(m)
		case c == '"':
			m := typeName.FindString(t[i:])
			if p := prev(); m == "" || strings.HasPrefix(t[i+len(m):], `"`) || !slices.Contains([]string{"", ".", "(", ",", "<", "COLLATE"}, p) {
				return fmt.Errorf("a quoted name is not expected at character %d", i+1)
			}
			toks = append(toks, `"`)
			plain.WriteString(m)
			i += len(m)
		case c == '`' && typeTicks[dialect] != nil:
			m := typeTicks[dialect].FindString(t[i:])
			if m == "" || strings.HasPrefix(t[i+len(m):], "`") || !slices.Contains([]string{"(", ",", "<"}, prev()) {
				return fmt.Errorf("a quoted name is not expected at character %d", i+1)
			}
			toks = append(toks, "`")
			plain.WriteString(m)
			i += len(m)
		case c == '[':
			m := typeArray.FindString(t[i:])
			if m == "" {
				return fmt.Errorf("[ is not expected at character %d", i+1)
			}
			plain.WriteByte(' ') // two dialects quote names with brackets
			i += len(m)
		default:
			m := typeToken.FindString(t[i:])
			if m == "" {
				return fmt.Errorf("%q is not expected in a type", t[i:i+1])
			}
			switch m {
			case "(", "<":
				open = append(open, map[string]byte{"(": ')', "<": '>'}[m])
				if m == "<" && !slices.Contains([]string{"ARRAY", "STRUCT", "MAP", "RANGE", "LIST", "SET", "TUPLE", "FROZEN", "VECTOR"}, prev()) {
					return errors.New("< is not expected in a type")
				}
			case ")", ">":
				if len(open) == 0 || open[len(open)-1] != m[0] {
					return fmt.Errorf("the brackets do not match at character %d", i+1)
				}
				open = open[:len(open)-1]
			case ",", "=":
				if len(open) == 0 && !(m == "=" && dialect == "mysql" && prev() == "REF_SYSTEM_ID") { // point REF_SYSTEM_ID=4326 on MariaDB
					return fmt.Errorf("%s is not expected at character %d", m, i+1)
				}
			case "*": // NUMBER(*,2)
				if prev() != "(" || i+1 >= len(t) || t[i+1] != ',' && t[i+1] != ')' {
					return fmt.Errorf("* is not expected at character %d", i+1)
				}
			case "-": // Enum8('x' = -1), NUMBER(9,-2)
				if p := prev(); p != "=" && p != "," && p != "(" || i+1 >= len(t) || t[i+1] < '0' || t[i+1] > '9' {
					return fmt.Errorf("- is not expected at character %d", i+1)
				}
			}
			if strings.TrimSpace(m) != "" {
				toks = append(toks, strings.ToUpper(m))
			}
			plain.WriteString(m)
			i += len(m)
		}
	}
	if len(open) > 0 {
		return errors.New("a bracket is not closed")
	}
	if len(toks) == 0 || toks[0] != `"` && (toks[0][0] < 'A' || toks[0][0] > 'Z') && toks[0][0] != '_' {
		return errors.New("a type begins with its name")
	}
	var in []string // the word before each open bracket
	for i, w := range toks {
		next, before := "", ""
		if i+1 < len(toks) {
			next = toks[i+1]
		}
		if i > 0 {
			before = toks[i-1]
		}
		switch w {
		case "(", "<":
			in = append(in, before)
		case ")", ">":
			in = in[:len(in)-1]
		}
		// the name of a field may be any word: STRUCT<key STRING>, Tuple(comment String)
		field := len(in) > 0 && slices.Contains([]string{"STRUCT", "TUPLE", "NESTED", "UNION", "OBJECT", "ROW"}, in[len(in)-1]) &&
			(before == "(" || before == "<" || before == ",") && next != "" && next[0] >= 'A' && next[0] <= 'Z'
		if field {
			continue
		}
		if typeWords[w] || w == "SET" && next != "(" && next != "<" && before != "CHARACTER" || w == "WITH" && next != "TIME" && next != "LOCAL" || w == "UNION" && next != "(" {
			return fmt.Errorf("%s does not belong to a type", w)
		}
	}
	if !slices.Equal(upper(scan(lexer, plain.String())), toks) {
		return errors.New("it is not clear where its strings and names end")
	}
	return nil
}

// CheckFragment refuses a piece of SQL (a default, an index expression) that could end the statement it is written into,
// hide the rest of it, or leave its own place in a list (DEFAULT 0, DROP COLUMN b), on the server that will read it.
// dialect may be Capabilities.Lexer.
func CheckFragment(dialect, s string) error {
	const end = "MANYDB_END"
	comment := false
	up := upper(scanC(dialect, s+" "+end, 0, &comment))
	dialect, _ = cutLexer(dialect)
	if comment {
		return errors.New("it may not contain a comment")
	}
	if len(up) == 0 || up[len(up)-1] != end {
		return errors.New("a string, a name or a comment in it does not end")
	}
	var open []string
	for _, w := range up {
		switch w {
		case ";":
			return errors.New("it may not contain ;")
		case ",":
			if len(open) == 0 {
				return errors.New("it may not contain a comma outside brackets")
			}
		case "(", "[":
			open = append(open, map[string]string{"(": ")", "[": "]"}[w])
		case ")", "]":
			if len(open) == 0 || open[len(open)-1] != w {
				return errors.New("its parentheses do not match")
			}
			open = open[:len(open)-1]
		}
	}
	if len(open) > 0 {
		return errors.New("its parentheses do not match")
	}
	for i := 1; i+1 < len(up); i++ { // the default that takes a number out of a sequence is an expression
		if up[i] == "VALUE" && up[i-1] == "NEXT" && up[i+1] == "FOR" {
			up[i] = "_"
		}
	}
	if dialect == "mssql" && tsqlWrite(up) { // T-SQL needs no ; between statements
		return errors.New("it may not contain another statement")
	}
	return nil
}
