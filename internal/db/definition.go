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
		if dialect != "postgres" && !strings.Contains(strings.ToUpper(ddl), "OR REPLACE") {
			ddl = createRe.ReplaceAllStringFunc(ddl, func(s string) string { return s + "OR REPLACE " }) // the statement's CREATE, not one in a leading comment
		}
	case KindMatView:
		drop = "DROP MATERIALIZED VIEW IF EXISTS " + name + ";\n"
	case KindFunction, KindProcedure:
		if dialect == "mysql" {
			// Create the new body under a temporary name first; the original is only dropped and
			// renamed once the CREATE has succeeded, so a failed edit never destroys the routine.
			kind := strings.ToUpper(string(ref.Kind))
			tmp := ref.Name + "__manydb_new"
			body := strings.Replace(ddl, "`"+ref.Name+"`", "`"+tmp+"`", 1)
			body = regexp.MustCompile(`(?i)^CREATE\s+DEFINER=[^ ]+\s+`).ReplaceAllString(body, "CREATE ")
			return fmt.Sprintf("-- Definition of %s. The routine body may contain ';', so the terminator is switched to $$.\n"+
				"-- Running all creates the new body as %s first (a body the server rejects stops here and changes nothing), drops the old\n"+
				"-- routine, creates the same body again as %s and drops %s, so the routine ends up under its own name.\n"+
				"DELIMITER $$\n%s$$\nDROP %s IF EXISTS %s$$\nDELIMITER ;\n",
				ref.Name, tmp, ref.Name, tmp, body, kind, name)
		}
	}
	head := fmt.Sprintf("-- Definition of %s. Edit it, then run all to apply (it asks first in safe mode).\n", ref.Name)
	return head + drop + ddl + "\n"
}

var (
	routineTmpRe  = regexp.MustCompile("(?is)\\bCREATE\\s+(?:DEFINER\\s*=\\s*\\S+\\s+)?(FUNCTION|PROCEDURE)\\s+`([^`]+)__manydb_new`")
	routineDropRe = regexp.MustCompile("(?is)^(?:\\s*--[^\\n]*\\n)*\\s*DROP\\s+(?:FUNCTION|PROCEDURE)\\s+IF\\s+EXISTS\\s+(?:`[^`]+`\\.)?`([^`]+)`\\s*;?\\s*$")
)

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
		kind, orig := stmts[i].Text[m[2]:m[3]], stmts[i].Text[m[4]:m[5]]
		d := routineDropRe.FindStringSubmatch(stmts[i+1].Text)
		if d == nil || d[1] != orig {
			continue
		}
		if i+2 < len(stmts) && strings.Contains(stmts[i+2].Text, "FUNCTION `"+orig+"`") || i+2 < len(stmts) && strings.Contains(stmts[i+2].Text, "PROCEDURE `"+orig+"`") {
			continue // the text already creates it again
		}
		out = append(out, stmts[i+1])
		i++
		tmp := orig + "__manydb_new"
		create := strings.Replace(stmts[i-1].Text[m[0]:], "`"+tmp+"`", "`"+orig+"`", 1)
		out = append(out,
			Stmt{Text: create, Start: stmts[i].Start, End: stmts[i].End},
			Stmt{Text: "DROP " + kind + " IF EXISTS `" + tmp + "`", Start: stmts[i].Start, End: stmts[i].End})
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
	head := fmt.Sprintf("CREATE TRIGGER %s %s %s ON %s", d.Quote(t.Name), t.Timing, t.Event, tbl)
	if dialect == "postgres" {
		return fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s;\n%s\n  %s;\n", d.Quote(t.Name), tbl, head, strings.TrimSuffix(t.Statement, ";"))
	}
	if dialect == "cql" { // a Cassandra trigger is a Java class on the server's classpath, not SQL
		return fmt.Sprintf("-- %s runs the Java class %s on every write to the table.\nDROP TRIGGER IF EXISTS %s ON %s;\nCREATE TRIGGER %s ON %s USING '%s';\n",
			t.Name, t.Statement, d.Quote(t.Name), tbl, d.Quote(t.Name), tbl, strings.ReplaceAll(t.Statement, "'", "''"))
	}
	body := strings.TrimSuffix(strings.TrimSpace(t.Statement), ";")
	drop := fmt.Sprintf("DROP TRIGGER IF EXISTS %s;\n", d.Quote(t.Name))
	if dialect == "mysql" || dialect == "mariadb" { // no transaction can take the DROP back
		drop = "-- Run all replaces the trigger: it is dropped, then created again. If the server rejects the new body, the trigger\n" +
			"-- is gone until a corrected version runs.\n" + drop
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
	return fmt.Sprintf("CREATE TRIGGER my_trigger AFTER INSERT ON %s FOR EACH ROW\n  SET @last_insert = NOW();\n", d.QualifiedName(ref))
}

// createRe is the first CREATE that starts a line (comments start with -- or /*, so theirs do not match).
var createRe = regexp.MustCompile(`(?i)\A(?:\s*(?:--[^\n]*\n|/\*.*?\*/))*\s*CREATE\s+`)
