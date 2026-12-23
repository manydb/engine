package db

import (
	"fmt"
	"regexp"
	"strings"
)

// EditableDDL turns a CREATE statement into one that can be run over the existing object.
// MySQL routine bodies contain ';', so the text sets DELIMITER $$ (the splitter understands it).
// shortcut: MySQL has no RENAME for routines and a routine cannot be created from a prepared statement, so the
// final name is restored by FinishRoutineSwap, which re-issues the CREATE under the original name when the tab runs.
func EditableDDL(dialect string, ref ObjRef, ddl string) string {
	d, _ := DialectFor(dialect)
	name := ref.Name
	if d.Quote != nil {
		name = d.QualifiedName(ref)
	}
	ddl = strings.TrimSpace(ddl)
	var drop string
	switch ref.Kind {
	case KindView:
		if dialect == "sqlite" { // it has no OR REPLACE
			drop = "DROP VIEW IF EXISTS " + name + ";\n"
		} else if dialect != "postgres" {
			ddl = replacing(dialect, ddl)
		}
	case KindMatView:
		drop = "-- Run all drops the view and makes it again, with its indexes; what was granted on it has to be granted again.\n" +
			"DROP MATERIALIZED VIEW IF EXISTS " + name + ";\n"
	case KindFunction, KindProcedure:
		if dialect == "mssql" || dialect == "oracle" {
			ddl = replacing(dialect, ddl)
		}
		if dialect == "mysql" {
			// Create the new body under a temporary name first; the original is only dropped and
			// renamed once the CREATE has succeeded, so a failed edit never destroys the routine.
			kind := strings.ToUpper(string(ref.Kind))
			tmp := routineTmp(ref.Name)
			// SHOW CREATE names no database: without one the new body would go to the database that is open, while the DROP
			// takes the routine out of its own.
			body := strings.Replace(ddl, d.Quote(ref.Name), d.QualifiedName(ObjRef{Schema: ref.Schema, Name: tmp}), 1)
			body = regexp.MustCompile(`(?i)^CREATE\s+DEFINER=[^ ]+\s+`).ReplaceAllString(body, "CREATE ")
			return fmt.Sprintf("-- Definition of %s. The routine body may contain ';', so the terminator is switched to $$.\n"+
				"-- Running all creates the new body as %s first (a body the server rejects stops here and changes nothing), drops the old\n"+
				"-- routine, creates the same body again as %s and drops %s, so the routine ends up under its own name.\n"+
				"-- The account that runs this becomes its definer, and rights granted on the routine alone have to be granted again.\n"+
				"DELIMITER $$\n%s$$\nDROP %s IF EXISTS %s$$\nDELIMITER ;\n",
				ref.Name, tmp, ref.Name, tmp, body, kind, name)
		}
	}
	head := fmt.Sprintf("-- Definition of %s. Edit it, then run all to apply (it asks first in safe mode).\n", ref.Name)
	return head + drop + ddl + "\n"
}

var (
	routineTmpRe  = regexp.MustCompile("(?is)\\bCREATE\\s+(?:DEFINER\\s*=\\s*\\S+\\s+)?(FUNCTION|PROCEDURE)\\s+((?:`(?:[^`]|``)+`\\.)?)`((?:[^`]|``)+)__manydb_new`")
	routineDropRe = regexp.MustCompile("(?is)^(?:\\s*--[^\\n]*\\n)*\\s*DROP\\s+(?:FUNCTION|PROCEDURE)\\s+IF\\s+EXISTS\\s+((?:`(?:[^`]|``)+`\\.)?)`((?:[^`]|``)+)`\\s*;?\\s*$")
)

// routineTmp is the name a new body gets first, within the 64 characters MySQL allows.
func routineTmp(name string) string {
	if r := []rune(name); len(r) > 64-len("__manydb_new") {
		name = string(r[:64-len("__manydb_new")])
	}
	return name + "__manydb_new"
}

// FinishRoutineSwap completes the edit flow EditableDDL writes for a MySQL routine. MySQL cannot rename a
// routine, so after "CREATE `f__manydb_new`" and "DROP ... `f`" it appends the same CREATE under `f`
// and drops the temporary one: the run ends with the routine under its original name, or, when the
// first CREATE is rejected, with the old routine untouched (the run stops at the first error).
func FinishRoutineSwap(dialect string, stmts []Stmt) []Stmt {
	if dialect != "mysql" {
		return stmts
	}
	var out []Stmt
	for i := 0; i < len(stmts); i++ {
		out = append(out, stmts[i])
		m := routineTmpRe.FindStringSubmatchIndex(stmts[i].Text)
		if m == nil || i+1 >= len(stmts) {
			continue
		}
		kind, in, tmp := stmts[i].Text[m[2]:m[3]], stmts[i].Text[m[4]:m[5]], stmts[i].Text[m[6]:m[7]]+"__manydb_new"
		d := routineDropRe.FindStringSubmatch(stmts[i+1].Text)
		if d == nil || d[1] != in || MySQL.Quote(routineTmp(strings.ReplaceAll(d[2], "``", "`"))) != "`"+tmp+"`" {
			continue
		}
		orig := d[2]
		if i+2 < len(stmts) && (strings.Contains(stmts[i+2].Text, "FUNCTION "+in+"`"+orig+"`") || strings.Contains(stmts[i+2].Text, "PROCEDURE "+in+"`"+orig+"`")) {
			continue // the text already creates it again
		}
		out = append(out, stmts[i+1])
		i++
		create := strings.Replace(stmts[i-1].Text[m[0]:], "`"+tmp+"`", "`"+orig+"`", 1)
		out = append(out,
			Stmt{Text: create, Start: stmts[i].Start, End: stmts[i].End},
			Stmt{Text: "DROP " + kind + " IF EXISTS " + in + "`" + tmp + "`", Start: stmts[i].Start, End: stmts[i].End})
	}
	return out
}

// TriggerSQL is a statement pair that replaces trigger t on table ref.
func TriggerSQL(dialect string, ref ObjRef, t Trigger) string {
	d, ok := DialectFor(dialect)
	if !ok {
		return ""
	}
	tbl := d.QualifiedName(ref)
	if body := strings.TrimRight(strings.TrimSpace(t.Statement), ";/ \n"); createRe.MatchString(body) { // the engine keeps the whole CREATE statement
		if dialect == "sqlite" {
			return fmt.Sprintf("DROP TRIGGER IF EXISTS %s;\n%s;\n", d.Quote(t.Name), body)
		}
		return replacing(dialect, body+";") + map[string]string{"mssql": "\nGO\n", "oracle": "\n/\n"}[dialect]
	}
	old := t.Name // a trigger that got another name replaces the one it was
	if t.OrigName != "" {
		old = t.OrigName
	}
	name := d.Quote(t.Name)
	if dialect == "mysql" || dialect == "mariadb" { // it lives in the table's database, and says so when that is not the open one
		name = d.QualifiedName(ObjRef{Schema: ref.Schema, Name: t.Name})
	}
	head := fmt.Sprintf("CREATE TRIGGER %s %s %s ON %s", name, t.Timing, t.Event, tbl)
	if dialect == "postgres" {
		if t.Constraint {
			head = strings.Replace(head, "CREATE TRIGGER", "CREATE CONSTRAINT TRIGGER", 1)
		}
		s := fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s;\n%s\n  %s;\n", d.Quote(old), tbl, head, strings.TrimSuffix(t.Statement, ";"))
		if t.State != "" {
			s += fmt.Sprintf("ALTER TABLE %s %s TRIGGER %s;\n", tbl, t.State, name)
		}
		return s
	}
	if dialect == "cql" { // a Cassandra trigger is a Java class on the server's classpath, not SQL
		return fmt.Sprintf("-- %s runs the Java class %s on every write to the table.\nDROP TRIGGER IF EXISTS %s ON %s;\nCREATE TRIGGER %s ON %s USING '%s';\n",
			t.Name, t.Statement, d.Quote(t.Name), tbl, d.Quote(t.Name), tbl, strings.ReplaceAll(t.Statement, "'", "''"))
	}
	body := strings.TrimSuffix(strings.TrimSpace(t.Statement), ";")
	drop := fmt.Sprintf("DROP TRIGGER IF EXISTS %s;\n", d.QualifiedName(ObjRef{Schema: ref.Schema, Name: old}))
	if dialect == "mysql" || dialect == "mariadb" { // no transaction can take the DROP back
		drop = "-- Run all replaces the trigger: it is dropped, then created again. If the server rejects the new body, the trigger\n" +
			"-- is gone until a corrected version runs. The account that runs this becomes its definer.\n" + drop
		if strings.Contains(body, ";") { // BEGIN …; …; END: switch the terminator, as routines do
			return fmt.Sprintf("%sDELIMITER $$\n%s FOR EACH ROW\n  %s$$\nDELIMITER ;\n", drop, head, body)
		}
	}
	return fmt.Sprintf("%s%s FOR EACH ROW\n  %s;\n", drop, head, body)
}

func NewTriggerSQL(dialect string, ref ObjRef) string {
	d, ok := DialectFor(dialect)
	if !ok {
		return ""
	}
	if dialect == "cql" {
		return fmt.Sprintf("-- A trigger is a Java class (ITrigger) that must already be in the server's triggers directory.\nCREATE TRIGGER my_trigger ON %s USING 'com.example.MyTrigger';\n", d.QualifiedName(ref))
	}
	if dialect == "postgres" {
		return fmt.Sprintf("-- Create the trigger function first (RETURNS trigger), then run this.\nCREATE TRIGGER my_trigger\n  AFTER INSERT ON %s\n  FOR EACH ROW EXECUTE FUNCTION my_function();\n", d.QualifiedName(ref))
	}
	return fmt.Sprintf("CREATE TRIGGER %s AFTER INSERT ON %s FOR EACH ROW\n  SET @last_insert = NOW();\n", strings.TrimSuffix(d.QualifiedName(ObjRef{Schema: ref.Schema, Name: "x"}), d.Quote("x"))+"my_trigger", d.QualifiedName(ref))
}

// replacing makes a CREATE statement one that takes the place of the object: the statement's CREATE, not one in a leading comment.
func replacing(dialect, ddl string) string {
	or := "OR REPLACE "
	if dialect == "mssql" {
		or = "OR ALTER "
	}
	loc := createRe.FindStringIndex(ddl)
	if loc == nil || strings.HasPrefix(strings.ToUpper(strings.Join(strings.Fields(ddl[loc[1]:]), " ")), or) {
		return ddl
	}
	return ddl[:loc[1]] + or + ddl[loc[1]:]
}

// createRe is the first CREATE that starts a line (comments start with -- or /*, so theirs do not match).
var createRe = regexp.MustCompile(`(?i)\A(?:\s*(?:--[^\n]*\n|/\*.*?\*/))*\s*CREATE\s+`)
