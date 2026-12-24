package db

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// joinRe finds the words that can make several statements of a T-SQL script one batch. Most scripts have none.
var joinRe = regexp.MustCompile(`(?i)\b(?:BEGIN|DECLARE|ELSE|RETURN|GOTO|IF|WHILE)\b`)

// joinBatches puts together the statements of a T-SQL script that only mean something in one batch: a BEGIN … END, TRY and
// CATCH, an ELSE and its IF, the variables of a DECLARE up to the last statement that uses them, and all that a RETURN,
// THROW or GOTO can skip. Cut apart, the statements of a block run whatever its IF says. gos holds, for each GO line, how
// many statements stand before it: nothing is joined across one. sure is how many of the answered statements stay as they
// are whatever text follows.
func joinBatches(text string, in []Stmt, gos []int) (out []Stmt, sure int) {
	from, open := 0, -1
	for _, to := range append(gos[:len(gos):len(gos)], len(in)) {
		part := in[from:to]
		from = to
		if len(part) == 0 {
			continue
		}
		if !joinRe.MatchString(text[part[0].Start:part[len(part)-1].End]) {
			out = append(out, part...)
			continue
		}
		reach, declares := batchReach(part)
		for i := 0; i < len(part); {
			st := part[i]
			for ; ; i++ {
				if declares[i] && to == len(in) && open < 0 { // a statement still to come may use the variable
					open = len(out)
				}
				if i == reach[st.Start] {
					break
				}
				if st.Label == "" {
					st.Label = part[i+1].Label
				}
			}
			st.End = part[i].End
			st.Text = text[st.Start:st.End]
			out = append(out, st)
			i++
		}
	}
	if sure = max(len(out)-1, 0); open >= 0 {
		sure = min(sure, open)
	}
	return out, sure
}

// batchReach tells for the statements between two GO lines which is the last one that belongs to each (by the start of the
// first), and which declare a variable or a cursor.
func batchReach(part []Stmt) (reach map[int]int, declares []bool) {
	toks := make([][]string, len(part))
	used := map[string]int{} // the last statement that has the word
	jump := false
	declares = make([]bool, len(part))
	for i, p := range part {
		toks[i] = upper(scan("mssql", p.Text))
		if bodyOf("mssql", toks[i]) == batchBody { // a routine's names are its own
			toks[i] = nil
			continue
		}
		for _, w := range toks[i] {
			declares[i] = declares[i] || w == "DECLARE"
			jump = jump || w == "GOTO"
			used[w] = i
		}
	}
	reach = map[int]int{}
	end := len(part) - 1
	for i := 0; i <= end; {
		last, depth, flow := i, 0, false
		if jump { // its label may stand anywhere
			last = end
		}
		for j := i; j <= last; j++ {
			var leaves bool
			depth, flow, leaves = blockDepth(toks[j], depth, flow)
			if leaves {
				last = end
			}
			if declares[j] {
				last = max(last, lastUse(toks[j], used, end))
			}
			if j < end && (depth > 0 || len(toks[j+1]) > 0 && toks[j+1][0] == "ELSE" || startsCatch(toks[j+1])) {
				last = max(last, j+1)
			}
		}
		reach[part[i].Start] = last
		i = last + 1
	}
	return reach, declares
}

func startsCatch(w []string) bool { return len(w) > 1 && w[0] == "BEGIN" && w[1] == "CATCH" }

// blockDepth adds the BEGIN … END blocks of a T-SQL statement to depth. flow is whether the statements so far have an IF, a
// WHILE or a block, leaves whether this one can end the batch.
func blockDepth(w []string, depth int, flow bool) (_ int, _, leaves bool) {
	at := func(i int) string {
		if i < len(w) {
			return w[i]
		}
		return ""
	}
	for i, x := range w {
		switch x {
		case "BEGIN":
			switch at(i + 1) {
			case "TRAN", "TRANSACTION", "DISTRIBUTED", "DIALOG", "CONVERSATION":
			default:
				depth, flow = depth+1, true
			}
		case "IF":
			flow = flow || at(i+1) != "EXISTS" || at(i+2) == "(" // not DROP TABLE IF EXISTS
		case "WHILE":
			flow = true
		case "CASE":
			if depth > 0 {
				depth++
			}
		case "END":
			if h := at(i + 2); depth > 0 && !(at(i+1) == "CONVERSATION" && (h == "'" || strings.HasPrefix(h, "@"))) {
				depth--
			}
		case "RETURN":
			leaves = true
		case "THROW": // not reserved: a column may have the name
			leaves = leaves || flow
		}
	}
	return depth, flow, leaves
}

// lastUse is the last statement that uses a variable or cursor declared in w.
func lastUse(w []string, used map[string]int, end int) int {
	last := 0
	for i, x := range w {
		if strings.HasPrefix(x, "@") && !strings.HasPrefix(x, "@@") {
			last = max(last, used[x])
		}
		if x != "DECLARE" || i+1 == len(w) || strings.HasPrefix(w[i+1], "@") {
			continue
		}
		if w[i+1] == `"` { // a cursor with a quoted name
			return end
		}
		last = max(last, used[w[i+1]])
	}
	return last
}

// flowBlock is the state of a compound statement outside a routine (MariaDB): IF … THEN …; END IF, CASE, LOOP, WHILE,
// REPEAT, FOR and BEGIN NOT ATOMIC. stack holds the open blocks, "(CASE" for a CASE expression. On BigQuery and Snowflake
// it reads routines too, BEGIN alone opens a block there, and "DECLARE" on the stack is a Snowflake block before its BEGIN.
type flowBlock struct {
	dialect string // "bigquery", "snowflake" or "" for MariaDB
	stack   []string
	head    bool // in the head of a routine: the BEGIN or DECLARE to come is its body
	routine int  // how many blocks were open where the routine being read began, itself included; 0 = none
	leaves  bool // BigQuery: a RETURN or RAISE that ends the script, and so decides about all that follows
}

// scripted are the engines whose scripting language is read by flowBlock, routines included.
func scripted(dialect string) bool { return dialect == "bigquery" || dialect == "snowflake" }

// plainSpace makes each Unicode blank an ASCII one, for scan, which takes most of them for letters.
func plainSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\r' && unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, s)
}

// opensScript: a BigQuery or Snowflake statement whose first words say that it holds others.
func opensScript(dialect string, up []string) bool {
	if dialect == "bigquery" && len(up) > 2 && up[1] == ":" { // a label
		up = up[2:]
	}
	if len(up) == 0 {
		return false
	}
	switch up[0] {
	case "IF", "CASE", "LOOP", "WHILE", "REPEAT", "FOR", "DECLARE":
		return true
	case "BEGIN":
		return !beginsTx(dialect, up)
	case "RETURN", "RAISE":
		return dialect == "bigquery"
	case "WITH": // WITH p AS PROCEDURE () … AS BEGIN … END CALL p()
		return dialect == "snowflake" && len(up) > 3 && up[2] == "AS" && up[3] == "PROCEDURE"
	}
	return false
}

// beginsTx tells the BEGIN of a transaction from that of a block: up starts with it and ends where its ; is.
func beginsTx(dialect string, up []string) bool {
	if len(up) == 1 || up[1] == ";" {
		return true
	}
	switch up[1] {
	case "TRANSACTION":
	case "WORK", "NAME":
		if dialect != "snowflake" {
			return false
		}
	default:
		return false
	}
	return len(up) < 3 || up[2] != ":" // BEGIN name := 1
}

// makesRoutine: a CREATE or ALTER of something that can have a block for its body.
func makesRoutine(dialect string, up []string) bool {
	if len(up) == 0 || up[0] != "CREATE" && up[0] != "ALTER" {
		return false
	}
	for _, w := range up[1:min(len(up), 8)] {
		switch w {
		case "OR", "REPLACE", "ALTER", "TEMP", "TEMPORARY", "SECURE":
		case "PROCEDURE":
			return true
		case "FUNCTION", "TASK", "ALERT":
			return dialect == "snowflake"
		default:
			return false
		}
	}
	return false
}

// opensMariaBlock: a statement that starts with one of the words, after a label or not. MySQL has none of them outside a
// routine, and a plain BEGIN is a transaction on both.
func opensMariaBlock(up []string) bool {
	if len(up) > 2 && up[1] == ":" {
		up = up[2:]
	}
	if len(up) == 0 {
		return false
	}
	switch up[0] {
	case "IF", "CASE", "LOOP", "WHILE", "REPEAT", "FOR":
		return true
	case "BEGIN":
		return len(up) > 2 && up[1] == "NOT" && up[2] == "ATOMIC"
	}
	return false
}

// read takes in the text up to the next ; and reports whether a block is still open after it. IF and
// REPEAT are functions too and CASE is an expression, so a word only opens a block where a statement can start.
func (b *flowBlock) read(up []string) bool {
	start, declare, script := true, false, b.dialect != ""
	for i := 0; i < len(up); i++ {
		w, here := up[i], start
		start = false
		top := ""
		if len(b.stack) > 0 {
			top = b.stack[len(b.stack)-1]
		}
		if here && w != ";" {
			declare = w == "DECLARE" && !script
		}
		if script {
			prev := ""
			if i > 0 {
				prev = up[i-1]
			}
			if prev == "." || prev == ":" && b.dialect == "snowflake" { // a name, a bound variable or a path into a VARIANT
				continue
			}
			switch {
			case here && makesRoutine(b.dialect, up[i:]), b.dialect == "snowflake" && w == "PROCEDURE" && (prev == "AS" || top == "DECLARE"):
				b.head = true
			case b.head && (w == "BEGIN" || w == "DECLARE" && b.dialect == "snowflake") && prev != "(" && prev != ",": // not an argument
				b.head, b.stack, start = false, append(b.stack, w), true
				if b.routine == 0 {
					b.routine = len(b.stack)
				}
				continue
			case here && w == "DECLARE" && b.dialect == "snowflake":
				b.stack = append(b.stack, w)
				start = true
			case here && w == "BEGIN" && beginsTx(b.dialect, up[i:]):
				continue
			case here && w == "BEGIN" && top == "DECLARE":
				b.stack[len(b.stack)-1], start = w, true
				continue
			case here && (w == "RETURN" || w == "RAISE"):
				b.leaves = b.leaves || b.dialect == "bigquery" && b.routine == 0
			case w == "THEN" && top == "BEGIN": // EXCEPTION WHEN … THEN
				start = true
				continue
			case w == "LOOP" && !here && (top == "WHILE" || top == "FOR"): // Snowflake takes it for DO
				start = true
				continue
			case w == "END" && !here && top != "(CASE" && !(top == "REPEAT" && i+1 < len(up) && up[i+1] == top): // a name: only UNTIL has no ; before it
				continue
			case w == ":" && b.dialect == "snowflake": // its labels stand behind END only
				continue
			}
		}
		switch w {
		case ";": // the one that ended the part before
			start, b.head = true, false
		case "IF", "WHILE", "FOR":
			if here {
				b.stack = append(b.stack, w)
			}
		case "LOOP", "REPEAT":
			if here {
				b.stack, start = append(b.stack, w), true
			}
		case "BEGIN":
			if here || declare { // DECLARE … HANDLER FOR … BEGIN
				b.stack, start = append(b.stack, w), true
				if i+2 < len(up) && up[i+1] == "NOT" && up[i+2] == "ATOMIC" {
					i += 2
				}
			}
		case "CASE":
			if !here {
				w = "(CASE"
			}
			b.stack = append(b.stack, w)
		case "THEN", "ELSE":
			start = top == "IF" || top == "CASE"
		case "DO":
			start = !here && (top == "WHILE" || top == "FOR")
		case ":": // a label
			start = len(up) > i+1 && top != "(CASE" && (opensMariaBlock(up[i+1:]) || (top != "" || script) && up[i+1] == "BEGIN")
		case "END":
			if top == "" {
				continue
			}
			b.stack = b.stack[:len(b.stack)-1]
			if len(b.stack) < b.routine {
				b.routine = 0
			}
			if top != "(CASE" && i+1 < len(up) && up[i+1] == top {
				i++
			}
		}
	}
	return len(b.stack) > 0 || b.leaves
}

// Compound reports a statement that is a block of others (IF, WHILE, BEGIN … END, a T-SQL batch with variables): its first
// word says nothing about what is in it.
func Compound(dialect, stmt string) bool {
	base, _ := cutLexer(dialect)
	switch base {
	case "mysql", "mariadb":
		return opensMariaBlock(upper(scanN(dialect, stmt, 5)))
	case "bigquery", "snowflake":
		return opensScript(base, upper(scanN(dialect, plainSpace(stmt), 5)))
	case "mssql":
		return joinRe.MatchString(stmt) && compoundTSQL(upper(scan(dialect, stmt)))
	}
	return false
}

func compoundTSQL(w []string) bool {
	if bodyOf("mssql", w) == batchBody {
		return false
	}
	_, flow, _ := blockDepth(w, 0, false)
	return flow || hasAny(w, "DECLARE", "RETURN", "GOTO")
}

// BuriedDDL is a word in stmt that changes structure or rights, or runs a text or a procedure, where the first word does not
// tell: in a compound statement, and anywhere in T-SQL, which needs no ; between statements. "" = none. They are reserved
// words of T-SQL, so there a name that is one is quoted.
func BuriedDDL(dialect, stmt string) string {
	base, _ := cutLexer(dialect)
	if base != "mssql" && !Compound(dialect, stmt) {
		return ""
	}
	for _, w := range upper(scan(dialect, stmt)) {
		switch w {
		case "CREATE", "ALTER", "DROP", "TRUNCATE", "GRANT", "REVOKE", "EXEC", "EXECUTE":
			return w
		case "DENY", "RENAME", "CALL", "PREPARE":
			if (w == "DENY") == (base == "mssql") {
				return w
			}
		}
	}
	return ""
}

// BatchRows says whether a compound T-SQL statement can answer with rows: it has an EXEC or a SELECT that is not part of
// another statement, gives no variable a value and writes no table.
func BatchRows(stmt string) bool {
	if !Compound("mssql", stmt) {
		return false
	}
	w := upper(scan("mssql", stmt))
	depth, feeds := 0, false // feeds: the next SELECT or EXEC gives an INSERT, a cursor or a UNION its rows
	for i, x := range w {
		prev := ""
		if i > 0 {
			prev = w[i-1]
		}
		switch x {
		case "(":
			depth++
		case ")":
			depth--
		case "INSERT", "CURSOR":
			feeds = true
		case "VALUES", ";":
			feeds = false
		case "SELECT", "EXEC", "EXECUTE":
			if depth > 0 || prev == "UNION" || prev == "ALL" || prev == "EXCEPT" || prev == "INTERSECT" {
				continue
			}
			if !feeds && (x != "SELECT" || !fillsVariable(w[i+1:])) {
				return true
			}
			feeds = false
		}
	}
	return false
}

// fillsVariable reports the SELECT before w as one that only assigns: SELECT TOP 1 @a = x.
func fillsVariable(w []string) bool {
	for i := 0; i+1 < len(w) && i < 8; i++ {
		switch {
		case strings.HasPrefix(w[i], "@") && (w[i+1] == "=" || i+2 < len(w) && w[i+2] == "=" && strings.Contains("+-*/%&|^", w[i+1])):
			return true
		case w[i] == "," || w[i] == "FROM" || w[i] == ";":
			return false
		}
	}
	return false
}

var mergeRe = regexp.MustCompile(`(?i)\bMERGE\b`)

// EndMerge puts back the ; that Split takes off a T-SQL statement with a MERGE: SQL Server refuses one without it, and
// after any other statement it changes nothing. On a line of its own, as the statement may end in a comment.
func EndMerge(stmt string) string {
	if !mergeRe.MatchString(stmt) {
		return stmt
	}
	if w := upper(scan("mssql", stmt)); !hasAny(w, "MERGE") || w[len(w)-1] == ";" {
		return stmt
	}
	return stmt + "\n;"
}

var goCountRe = regexp.MustCompile(`(?im)^[ \t]*GO[ \t]+(\d+)[ \t]*\r?$`)

// GoCount finds a line GO 3 in a T-SQL statement, which sqlcmd and Management Studio read as "run this batch three times". Split
// leaves it in the text: the server does not know it, and running the batch once would not be what was asked for.
func GoCount(stmt string) (line string, ok bool) {
	for _, m := range goCountRe.FindAllStringSubmatchIndex(stmt, -1) {
		before, all := scan("mssql", stmt[:m[0]]), scan("mssql", stmt)
		n := len(before) // in a string or a comment, the words that follow are others
		if len(all) > n+1 && strings.EqualFold(all[n].s, "GO") && all[n+1].s == stmt[m[2]:m[3]] && slices.Equal(all[:n], before) {
			return strings.TrimSpace(stmt[m[0]:m[1]]), true
		}
	}
	return "", false
}

// CountsRows says whether the number of rows of a T-SQL statement means anything: the server counts one for every SET @i = ... too.
func CountsRows(stmt string) bool {
	return hasAny(upper(scan("mssql", stmt)), "INSERT", "UPDATE", "DELETE", "MERGE", "SELECT", "EXEC", "EXECUTE")
}
