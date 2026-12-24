package db

import (
	"reflect"
	"strings"
	"testing"
)

func texts(dialect, sql string) []string {
	var out []string
	for _, s := range Split(dialect, sql) {
		out = append(out, s.Text)
	}
	return out
}

func TestSplitRoutineBodies(t *testing.T) {
	for _, c := range []struct {
		dialect, sql string
		want         []string
	}{
		{"sqlite", "CREATE TRIGGER t AFTER INSERT ON a BEGIN UPDATE a SET x = 1; DELETE FROM b; END; SELECT 1;",
			[]string{"CREATE TRIGGER t AFTER INSERT ON a BEGIN UPDATE a SET x = 1; DELETE FROM b; END", "SELECT 1"}},
		{"sqlite", "CREATE TEMP TRIGGER IF NOT EXISTS t BEFORE UPDATE ON a BEGIN SELECT CASE WHEN NEW.x THEN 1 ELSE 2 END; END; SELECT 2",
			[]string{"CREATE TEMP TRIGGER IF NOT EXISTS t BEFORE UPDATE ON a BEGIN SELECT CASE WHEN NEW.x THEN 1 ELSE 2 END; END", "SELECT 2"}},
		{"sqlite", "CREATE TABLE trigger_log (a); SELECT 1", []string{"CREATE TABLE trigger_log (a)", "SELECT 1"}},
		{"sqlite", "CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 'END;'; END", []string{"CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 'END;'; END"}},
		{"sqlite", "SELECT 1; CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 1;", []string{"SELECT 1", "CREATE TRIGGER t AFTER INSERT ON a BEGIN SELECT 1;"}}, // unfinished: kept whole
		{"postgres", "CREATE TRIGGER t AFTER INSERT ON a EXECUTE FUNCTION f(); SELECT 1", []string{"CREATE TRIGGER t AFTER INSERT ON a EXECUTE FUNCTION f()", "SELECT 1"}},
		{"oracle", "SELECT 1 FROM dual;\nBEGIN\n  a; b;\nEND;\n/\nSELECT 2 FROM dual", []string{"SELECT 1 FROM dual", "BEGIN\n  a; b;\nEND;", "SELECT 2 FROM dual"}},
		{"oracle", "CREATE OR REPLACE PROCEDURE p AS\nBEGIN\n  NULL;\nEND;\n  /  \nCREATE TABLE t (a NUMBER);\nDECLARE x NUMBER; BEGIN x := 1; END;\n/",
			[]string{"CREATE OR REPLACE PROCEDURE p AS\nBEGIN\n  NULL;\nEND;", "CREATE TABLE t (a NUMBER)", "DECLARE x NUMBER; BEGIN x := 1; END;"}},
		{"oracle", "CREATE TYPE BODY t AS MEMBER FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; END;\n/\nCREATE TYPE u AS OBJECT (a NUMBER);",
			[]string{"CREATE TYPE BODY t AS MEMBER FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; END;", "CREATE TYPE u AS OBJECT (a NUMBER)"}},
		{"oracle", "SELECT 6 / 2 FROM dual; SELECT 1\n/ 2 FROM dual", []string{"SELECT 6 / 2 FROM dual", "SELECT 1\n/ 2 FROM dual"}}, // a division is not a terminator line
		{"oracle", "SELECT q'[it's; here]', q'!a;b!', Q'{c;}', nq'<d;>' FROM dual; SELECT 2 FROM dual", []string{"SELECT q'[it's; here]', q'!a;b!', Q'{c;}', nq'<d;>' FROM dual", "SELECT 2 FROM dual"}},
		{"oracle", "SELECT seq'x;y' FROM dual", []string{"SELECT seq'x;y' FROM dual"}}, // "seq" ends in q but is an identifier: an ordinary string follows
		{"mssql", "SELECT 1;\nGO\nCREATE PROCEDURE p AS BEGIN SELECT 1; SELECT 2; END\ngo\nEXEC p", []string{"SELECT 1", "CREATE PROCEDURE p AS BEGIN SELECT 1; SELECT 2; END", "EXEC p"}},
		{"mssql", "ALTER FUNCTION f() RETURNS int AS BEGIN RETURN 1; END", []string{"ALTER FUNCTION f() RETURNS int AS BEGIN RETURN 1; END"}},
		{"mssql", "SELECT [a;b], [c]]d;] FROM t; SELECT 'GO'\nFROM go_table", []string{"SELECT [a;b], [c]]d;] FROM t", "SELECT 'GO'\nFROM go_table"}},
		{"mssql", "SELECT 1 /* outer /* inner ; */ still ; */; SELECT 2", []string{"SELECT 1 /* outer /* inner ; */ still ; */", "SELECT 2"}},
		{"mssql", "CREATE TABLE procedure_log (a int); SELECT 1", []string{"CREATE TABLE procedure_log (a int)", "SELECT 1"}},
		{"bigquery", "SELECT '''a;'b''', \"\"\"c;\"d\"\"\" # x;\nFROM t; SELECT r'\\';' , `we;ird`", []string{"SELECT '''a;'b''', \"\"\"c;\"d\"\"\" # x;\nFROM t", "SELECT r'\\';' , `we;ird`"}},
		{"snowflake", "SELECT $$ a;b $$ // c;\n; SELECT 'a\\';b'", []string{"SELECT $$ a;b $$ // c;", "SELECT 'a\\';b'"}},
		{"duckdb", "SELECT $t$ a;b $t$, E'x\\';y'; FROM t", []string{"SELECT $t$ a;b $t$, E'x\\';y'", "FROM t"}},
	} {
		if got := texts(c.dialect, c.sql); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: Split(%q)\n got %q\nwant %q", c.dialect, c.sql, got, c.want)
		}
	}
}

// A PRAGMA is a read only by name and form, and the INTO of UNPIVOT names a column (#695).
func TestReadOnlyPragmaAndUnpivot(t *testing.T) {
	for dialect, stmts := range map[string][2][]string{
		"sqlite": {
			{"PRAGMA table_info(t)", "pragma main.table_xinfo('t');", `PRAGMA "main".index_list([my table])`, "PRAGMA table_list", "PRAGMA table_list(t)", "PRAGMA integrity_check(10)", "PRAGMA integrity_check",
				"PRAGMA foreign_key_check", "PRAGMA foreign_keys", "PRAGMA user_version -- = 4", "PRAGMA main.journal_mode"},
			{"PRAGMA", "PRAGMA user_version = 4", "PRAGMA user_version(4)", "PRAGMA foreign_keys(0)", "PRAGMA foreign_keys = 0", "PRAGMA main.journal_mode(wal)", "PRAGMA journal_mode = WAL", "PRAGMA table_info = t",
				"PRAGMA wal_checkpoint", "PRAGMA wal_checkpoint(TRUNCATE)", "PRAGMA optimize", "PRAGMA incremental_vacuum", "PRAGMA incremental_vacuum(5)", "PRAGMA shrink_memory", "PRAGMA case_sensitive_like(1)", "PRAGMA unheard_of", "PRAGMA table_info(t); DELETE FROM t",
				"PRAGMA table_info(t) DELETE", `PRAGMA "user_version"`, "PRAGMA storage_info(t)", "PRAGMA a.b.foreign_keys"},
		},
		"duckdb": {
			{"PRAGMA table_info('t')", "PRAGMA show_tables;", "PRAGMA database_size", "PRAGMA version", "PRAGMA storage_info('t')",
				"UNPIVOT t ON a, d INTO NAME n VALUE v", "FROM (UNPIVOT t ON a, d into name n VALUE v)", "WITH p AS (UNPIVOT t ON a INTO NAME n VALUE v) SELECT * FROM p", "SELECT * FROM (PIVOT_LONGER t ON a INTO NAME n VALUE v)"},
			{"PRAGMA enable_profiling", "PRAGMA memory_limit = '1GB'", "PRAGMA import_database('x')", "PRAGMA force_checkpoint", "PRAGMA user_version", "PRAGMA table_info(t) INTO x",
				"INSERT INTO name UNPIVOT t ON a INTO NAME n VALUE v", "UNPIVOT t ON a INTO NAME n VALUE v; INSERT INTO name VALUES (1)", "WITH p AS (UNPIVOT t ON a INTO NAME n VALUE v) INSERT INTO name SELECT * FROM p",
				"CREATE TABLE x AS UNPIVOT t ON a INTO NAME n VALUE v", "UNPIVOT t ON a INTO x", "SELECT * INTO name FROM t"},
		},
		"postgres": {nil, {"PRAGMA table_info(t)", "UNPIVOT t ON a INTO NAME n VALUE v"}}, "mysql": {nil, {"PRAGMA foreign_keys"}},
	} {
		for i, want := range []bool{true, false} {
			for _, stmt := range stmts[i] {
				if got := IsReadOnly(dialect, stmt); got != want {
					t.Errorf("IsReadOnly(%s, %q) = %v, want %v", dialect, stmt, got, want)
				}
			}
		}
	}
}

func TestReadOnlyNewDialects(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"sqlite", "SELECT * FROM t", true}, {"sqlite", "PRAGMA journal_mode = WAL", false}, {"sqlite", "WITH x AS (SELECT 1) DELETE FROM t", false},
		{"sqlite", "SELECT [delete] FROM [drop table]", true}, {"sqlite", "EXPLAIN QUERY PLAN DELETE FROM t", true}, {"sqlite", "VACUUM", false},
		{"duckdb", "SELECT * FROM read_csv('x.csv')", true}, {"duckdb", "COPY t TO 'x.parquet'", false}, {"duckdb", "SELECT $$ ; DROP TABLE t $$", true}, {"duckdb", "INSTALL httpfs", false},
		{"mssql", "SELECT * INTO backup FROM t", false}, {"mssql", "SELECT [update], [drop] FROM [delete]", true}, {"mssql", "EXEC sp_who", false},
		{"mssql", "SELECT 1 /* /* */ DELETE FROM t */", true}, {"mssql", "SELECT ']' ; DROP TABLE t", false}, {"mssql", "WITH c AS (SELECT 1 a) UPDATE t SET a = 1", false},
		{"oracle", "SELECT q'[x'; DELETE FROM t --]' FROM dual", true}, {"oracle", "SELECT 1 FROM dual; DELETE FROM t", false}, {"oracle", "BEGIN p; END;", false},
		{"oracle", "SELECT * FROM t FOR UPDATE", true}, {"oracle", "CALL p()", false}, {"oracle", "SELECT q'x' FROM dual", true},
		{"snowflake", "SELECT $$ x; DROP TABLE t $$", true}, {"snowflake", "COPY INTO t FROM @s", false}, {"snowflake", "SHOW TABLES", true}, {"snowflake", "SELECT 'a\\'; DELETE FROM t --'", true},
		{"snowflake", "PUT file:///x @s", false}, {"snowflake", "SELECT 1 // DELETE\n", true},
		{"bigquery", "SELECT '''x'; DELETE FROM t WHERE true --'''", true}, {"bigquery", "EXPORT DATA OPTIONS(uri='gs://b/x') AS SELECT 1", false}, {"bigquery", "SELECT 1 # ; DELETE FROM t\n", true},
		{"bigquery", "SELECT `delete` FROM `drop`", true}, {"bigquery", "MERGE t USING s ON false WHEN NOT MATCHED THEN INSERT ROW", false}, {"bigquery", "SELECT \"\"\"a\"; TRUNCATE TABLE t --\"\"\"", true},
	} {
		if got := IsReadOnly(c.dialect, c.stmt); got != c.want {
			t.Errorf("IsReadOnly(%s, %q) = %v, want %v", c.dialect, c.stmt, got, c.want)
		}
	}
}

func TestQuoteHelpers(t *testing.T) {
	for _, c := range []struct {
		s    string
		i    int
		want int
	}{{"q'[a]'", 1, 6}, {"q'[a", 1, 4}, {"q' x'", 1, 0}, {"xq'[a]'", 2, 0}, {"nq'{a}'x", 2, 7}, {"q'", 1, 0}, {"q'''", 1, 0}, {"q'(a)b)'", 1, 8}, {"q'|a|'", 1, 6}} {
		if got := qQuoteEnd(c.s, c.i); got != c.want {
			t.Errorf("qQuoteEnd(%q, %d) = %d, want %d", c.s, c.i, got, c.want)
		}
	}
	if bracketEnd("[a]]b]c", 0, true) != 6 || bracketEnd("[a]]b]c", 0, false) != 3 || bracketEnd("[open", 0, true) != 5 || bracketEnd("[a]]", 0, true) != 4 {
		t.Error("bracketEnd")
	}
	if tripleEnd(`'''a\'''b'''c`, 0) != 12 || tripleEnd(`'''open`, 0) != 7 || tripleEnd(`""""""`, 0) != 6 {
		t.Errorf("tripleEnd %d %d %d", tripleEnd(`'''a\'''b'''c`, 0), tripleEnd(`'''open`, 0), tripleEnd(`""""""`, 0))
	}
}

func dialect(t *testing.T, name string) Dialect {
	t.Helper()
	d, ok := DialectFor(name)
	if !ok {
		t.Fatalf("no dialect %s", name)
	}
	return d
}

func TestNewDialectSQL(t *testing.T) {
	q := RowQuery{ObjRef: ObjRef{Schema: "s", Name: "we]ird\"`"}, Limit: 10, Offset: 20, Key: []string{"id"}, Columns: []string{"a"}}
	for name, want := range map[string]string{
		"sqlite":    `SELECT "a" FROM "s"."we]ird""` + "`" + `" ORDER BY "id" LIMIT 10 OFFSET 20`,
		"mssql":     "SELECT [a] FROM [s].[we]]ird\"`] ORDER BY [id] OFFSET 20 ROWS FETCH NEXT 10 ROWS ONLY",
		"oracle":    `SELECT "a" FROM "s"."we]ird""` + "`" + `" ORDER BY "id" OFFSET 20 ROWS FETCH NEXT 10 ROWS ONLY`,
		"bigquery":  "SELECT `a` FROM `s`.`we]ird\"\\`` ORDER BY `id` LIMIT 10 OFFSET 20",
		"snowflake": `SELECT "a" FROM "s"."we]ird""` + "`" + `" ORDER BY "id" LIMIT 10 OFFSET 20`,
	} {
		got, _, err := BuildSelect(dialect(t, name), q, nil)
		if err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", name, got, want, err)
		}
	}
	// no key and no sort: SQL Server still needs an ORDER BY to page; no limit means no paging clause at all
	nk := RowQuery{ObjRef: ObjRef{Name: "t"}, Limit: 5}
	if got, _, _ := BuildSelect(dialect(t, "mssql"), nk, nil); got != "SELECT * FROM [t] ORDER BY (SELECT NULL) OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY" {
		t.Errorf("mssql unordered: %s", got)
	}
	if got, _, _ := BuildSelect(dialect(t, "oracle"), nk, nil); got != `SELECT * FROM "t" OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY` {
		t.Errorf("oracle unordered: %s", got)
	}
	for _, name := range []string{"mssql", "oracle", "sqlite", "bigquery"} {
		if got, _, _ := BuildSelect(dialect(t, name), RowQuery{ObjRef: ObjRef{Name: "t"}}, nil); strings.Contains(got, "OFFSET") || strings.Contains(got, "LIMIT") {
			t.Errorf("%s without a limit: %s", name, got)
		}
	}
	if got := dialect(t, "postgres").PageTail(0, 5, false); got != "" {
		t.Errorf("offset without limit: %q", got)
	}
	// parameters
	fs := FilterSet{Filters: []Filter{{Column: "a", Op: "=", Value: "1", Enabled: true}, {Column: "b", Op: "IN", Value: "x, y", Enabled: true}}}
	for name, want := range map[string]string{"mssql": "[a] = @p1 AND [b] IN (@p2, @p3)", "oracle": `"a" = :1 AND "b" IN (:2, :3)`, "duckdb": `"a" = $1 AND "b" IN ($2, $3)`, "bigquery": "`a` = ? AND `b` IN (?, ?)"} {
		if got, args, err := fs.Where(dialect(t, name), nil, 1); err != nil || got != want || len(args) != 3 {
			t.Errorf("%s where: %s %v %v", name, got, args, err)
		}
	}
}

func TestLikeEscapingPerDialect(t *testing.T) {
	contains := FilterSet{Filters: []Filter{{Column: "c", Op: "Contains", Value: `50%_[x]\`, Enabled: true}}}
	for _, c := range []struct {
		name, sql, arg string
	}{
		{"postgres", `CAST("c" AS TEXT) ILIKE $1`, `%50\%\_[x]\\%`},
		{"mysql", "`c` LIKE ?", `%50\%\_[x]\\%`},
		{"sqlite", `"c" LIKE ? ESCAPE '\'`, `%50\%\_[x]\\%`},
		{"duckdb", `CAST("c" AS VARCHAR) ILIKE $1 ESCAPE '\'`, `%50\%\_[x]\\%`},
		{"mssql", `CAST([c] AS NVARCHAR(MAX)) LIKE @p1 ESCAPE '\'`, `%50\%\_\[x]\\%`}, // [ opens a character class in T-SQL
		{"oracle", `TO_CHAR("c") LIKE :1 ESCAPE '\'`, `%50\%\_[x]\\%`},
		{"snowflake", `TO_VARCHAR("c") ILIKE ? ESCAPE '\\'`, `%50\%\_[x]\\%`}, // the literal itself reads \\ as one backslash
		{"bigquery", "CAST(`c` AS STRING) LIKE ?", `%50\%\_[x]\\%`},
	} {
		got, args, err := contains.Where(dialect(t, c.name), nil, 1)
		if err != nil || got != c.sql || len(args) != 1 || args[0] != c.arg {
			t.Errorf("%s: %s %q %v\nwant %s %q", c.name, got, args, err, c.sql, c.arg)
		}
	}
	// a user-typed LIKE pattern is theirs: no escaping and no ESCAPE clause
	like := FilterSet{Filters: []Filter{{Column: "c", Op: "LIKE", Value: "a%", Enabled: true}}}
	if got, args, _ := like.Where(dialect(t, "sqlite"), nil, 1); got != `"c" LIKE ?` || args[0] != "a%" {
		t.Errorf("plain LIKE: %s %v", got, args)
	}
	for name, want := range map[string]bool{"postgres": true, "duckdb": true, "snowflake": true, "mysql": false, "sqlite": false, "mssql": false, "oracle": false, "bigquery": false, "nope": false} {
		has := false
		for _, op := range Operators(name) {
			has = has || op == "ILIKE"
		}
		if has != want {
			t.Errorf("Operators(%s) ILIKE = %v", name, has)
		}
	}
}

func TestPlanSQLNow(t *testing.T) {
	for name, want := range map[string]string{"sqlite": "CURRENT_TIMESTAMP", "mssql": "SYSDATETIME()", "oracle": "SYSTIMESTAMP", "mysql": "NOW()"} {
		d, _ := DialectFor(name)
		st, err := PlanSQL(d, []Change{{Kind: Update, ObjRef: ObjRef{Name: "t"}, Key: []KeyVal{{Col: "id", Val: int64(1)}}, Set: []KeyVal{{Col: "at", Val: Expr("NOW()")}}}})
		if err != nil || !strings.Contains(st[0].Text, "= "+want+" ") {
			t.Errorf("%s: %+v %v", name, st, err)
		}
	}
}

func TestPlanSQLNewDialects(t *testing.T) {
	ref := ObjRef{Name: "t"}
	ins := []Change{{Kind: Insert, ObjRef: ref, Set: []KeyVal{{Col: "a", Val: "x"}, {Col: "b", Val: Default}, {Col: "c", Val: Null}, {Col: "d", Val: Empty}, {Col: "e", Val: true}}}}
	for name, want := range map[string][2]string{
		"sqlite": {`INSERT INTO "t" ("a", "c", "d", "e") VALUES (?, NULL, ?, ?)`, `INSERT INTO "t" ("a", "c", "d", "e") VALUES ('x', NULL, '', TRUE)`},
		"mssql":  {"INSERT INTO [t] ([a], [b], [c], [d], [e]) VALUES (@p1, DEFAULT, NULL, @p2, @p3)", "INSERT INTO [t] ([a], [b], [c], [d], [e]) VALUES ('x', DEFAULT, NULL, '', 1)"},
		"oracle": {`INSERT INTO "t" ("a", "b", "c", "d", "e") VALUES (:1, DEFAULT, NULL, :2, :3)`, `INSERT INTO "t" ("a", "b", "c", "d", "e") VALUES ('x', DEFAULT, NULL, '', 1)`},
	} {
		st, err := PlanSQL(dialect(t, name), ins)
		if err != nil || st[0].Text != want[0] || st[0].Display != want[1] {
			t.Errorf("%s:\n text %s\n disp %s (%v)", name, st[0].Text, st[0].Display, err)
		}
	}
	empty := []Change{{Kind: Insert, ObjRef: ref}}
	for _, name := range []string{"oracle", "snowflake", "bigquery"} {
		if _, err := PlanSQL(dialect(t, name), empty); err == nil || !strings.Contains(err.Error(), "fill at least one column") {
			t.Errorf("%s has no DEFAULT VALUES: %v", name, err)
		}
	}
	for _, name := range []string{"sqlite", "mssql", "duckdb"} {
		if st, err := PlanSQL(dialect(t, name), empty); err != nil || !strings.HasSuffix(st[0].Text, "DEFAULT VALUES") {
			t.Errorf("%s: %v %v", name, st, err)
		}
	}
	// an insert of only DEFAULTs on SQLite leaves every column out
	if st, err := PlanSQL(dialect(t, "sqlite"), []Change{{Kind: Insert, ObjRef: ref, Set: []KeyVal{{Col: "a", Val: Default}}}}); err != nil || st[0].Text != `INSERT INTO "t" DEFAULT VALUES` {
		t.Errorf("%v %v", st, err)
	}
	upd := []Change{{Kind: Update, ObjRef: ref, Key: []KeyVal{{Col: "id", Val: int64(1)}}, Set: []KeyVal{{Col: "a", Val: Default}}}}
	if _, err := PlanSQL(dialect(t, "sqlite"), upd); err == nil {
		t.Error("SQLite has no DEFAULT keyword in SET")
	}
	if st, err := PlanSQL(dialect(t, "mssql"), upd); err != nil || st[0].Text != "UPDATE [t] SET [a] = DEFAULT WHERE [id] = @p1" {
		t.Errorf("%v %v", st, err)
	}
	// backslashes in the display literal follow the engine's string rules
	bs := []Change{{Kind: Update, ObjRef: ref, Key: []KeyVal{{Col: "id", Val: int64(1)}}, Set: []KeyVal{{Col: "a", Val: `a\b'c`}}}}
	for name, want := range map[string]string{"snowflake": `'a\\b''c'`, "bigquery": `'a\\b\'c'`, "oracle": `'a\b''c'`, "mssql": `'a\b''c'`} {
		st, _ := PlanSQL(dialect(t, name), bs)
		if !strings.Contains(st[0].Display, want) {
			t.Errorf("%s display: %s", name, st[0].Display)
		}
	}
}

func TestPageStatementNewDialects(t *testing.T) {
	for name, want := range map[string]string{
		"sqlite":   "SELECT * FROM (SELECT a FROM t\n) AS \"manydb_page\" LIMIT 5 OFFSET 10",
		"mssql":    "SELECT * FROM (SELECT a FROM t\n) AS [manydb_page] ORDER BY (SELECT NULL) OFFSET 10 ROWS FETCH NEXT 5 ROWS ONLY",
		"oracle":   "SELECT * FROM (SELECT a FROM t\n) \"manydb_page\" OFFSET 10 ROWS FETCH NEXT 5 ROWS ONLY",
		"bigquery": "SELECT * FROM (SELECT a FROM t\n) AS `manydb_page` LIMIT 5 OFFSET 10",
	} {
		got, ok := PageStatement(name, "SELECT a FROM t;", 5, 10)
		if !ok || got != want {
			t.Errorf("%s: %q %v\nwant %q", name, got, ok, want)
		}
	}
	for _, c := range []struct{ dialect, stmt string }{
		{"mssql", "SELECT TOP 5 * FROM t ORDER BY a"}, {"oracle", "SELECT * FROM t FETCH FIRST 5 ROWS ONLY"}, {"sqlite", "DELETE FROM t"},
		{"mssql", "SELECT * INTO x FROM t"}, {"oracle", "SELECT * FROM t FOR UPDATE"}, {"bigquery", "SELECT 1; SELECT 2"}, {"sqlite", "PRAGMA table_info(t)"},
	} {
		if w, ok := PageStatement(c.dialect, c.stmt, 5, 0); ok {
			t.Errorf("%s: %q was wrapped as %q", c.dialect, c.stmt, w)
		}
	}
}

func TestExplainNewModes(t *testing.T) {
	for mode, want := range map[string]string{"sqlite": "EXPLAIN QUERY PLAN SELECT 1", "duckdb": "EXPLAIN (FORMAT json) SELECT 1", "snowflake": "EXPLAIN USING TEXT SELECT 1", "none": "", "mssql": ""} {
		if got := ExplainStatement(mode, "SELECT 1"); got != want {
			t.Errorf("ExplainStatement(%s) = %q", mode, got)
		}
	}
	lite := &Result{Rows: [][]any{{int64(2), int64(0), int64(0), "SCAN t"}, {int64(5), int64(2), int64(0), "SEARCH u USING INDEX i"}, {int64(9), int64(5), int64(0), "deep"}, {int64(11), int64(0), int64(0), "USE TEMP B-TREE"}}}
	tree, err := ExplainTree("sqlite", lite)
	if err != nil || len(tree) != 4 || tree[0].Depth != 0 || tree[1].Depth != 1 || tree[2].Depth != 2 || tree[3].Depth != 0 || tree[1].Label != "SEARCH u USING INDEX i" {
		t.Errorf("sqlite tree %+v %v", tree, err)
	}
	if _, err := ExplainTree("sqlite", &Result{Rows: [][]any{{"only one column"}}}); err == nil {
		t.Error("a result that is not a query plan was accepted")
	}
	duck := &Result{Columns: []ResultColumn{{Name: "name"}, {Name: "children"}, {Name: "extra_info"}},
		Rows: [][]any{{"PROJECTION", `[{"name":"SEQ_SCAN","children":[],"extra_info":{"Table":"t","Filters":"(a = 1)","Estimated Cardinality":"3"}}]`, `{"Projections":["a"]}`}}}
	tree, err = ExplainTree("duckdb", duck)
	if err != nil || len(tree) != 2 || tree[0].Label != "PROJECTION" || tree[1].Depth != 1 || tree[1].Label != "SEQ_SCAN t (a = 1)" || tree[1].Rows != "3" {
		t.Errorf("duckdb tree %+v %v", tree, err)
	}
	if _, err := ExplainTree("duckdb", &Result{Columns: []ResultColumn{{Name: "x"}}, Rows: [][]any{{"y"}}}); err == nil {
		t.Error("a result without a name column was accepted")
	}
	bad := &Result{Columns: duck.Columns, Rows: [][]any{{"ROOT", "{not json", nil}}}
	if tree, err := ExplainTree("duckdb", bad); err != nil || len(tree) != 1 {
		t.Errorf("unreadable children are skipped, the node stays: %+v %v", tree, err)
	}
}

func TestLiteralNoBool(t *testing.T) {
	if dialect(t, "mssql").Literal(true) != "1" || dialect(t, "oracle").Literal(false) != "0" || dialect(t, "sqlite").Literal(true) != "TRUE" {
		t.Error("boolean literals")
	}
}

func TestSplitOracleWithFunction(t *testing.T) {
	got := Split("oracle", "WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f FROM dual\n/\nWITH a AS (SELECT 1 x FROM dual) SELECT * FROM a; SELECT 2 FROM dual;")
	if len(got) != 3 || !strings.HasSuffix(got[0].Text, "SELECT f FROM dual") {
		t.Errorf("%+v", got)
	}
}

// #440: DuckDB's statements that only read, besides SELECT.
func TestDuckDBReads(t *testing.T) {
	for stmt, want := range map[string]bool{
		"PIVOT pv ON y USING sum(n)": true, "pivot_wider pv on y": true, "(PIVOT pv ON y)": true, "PIVOT (FROM pv WHERE c = 'delete') ON y": true,
		"UNPIVOT (SELECT 1 a, 2 b) ON a, b": true, "PIVOT_LONGER pv ON y": true, "FROM pv": true, "FROM pv SELECT c": true, "SUMMARIZE pv": true,
		"WITH q AS (FROM pv) PIVOT q ON y": true,
		"FROM pv; DELETE FROM pv":          false, "PIVOT pv ON y; DROP TABLE pv": false, "PIVOT (DELETE FROM pv RETURNING *) ON y": false,
		"FROM (INSERT INTO pv VALUES (1) RETURNING *)": false, "SUMMARIZE DELETE FROM pv RETURNING *": false,
		"CREATE TABLE x AS PIVOT pv ON y": false, "CREATE TABLE x AS FROM pv": false, "COPY (FROM pv) TO 'x.csv'": false,
	} {
		if got := IsReadOnly("duckdb", stmt); got != want {
			t.Errorf("IsReadOnly(duckdb, %q) = %v", stmt, got)
		}
	}
	for _, d := range []string{"postgres", "sqlite", "mysql", "mssql", "snowflake"} {
		if IsReadOnly(d, "PIVOT pv ON y") || IsReadOnly(d, "FROM pv") || IsReadOnly(d, "SUMMARIZE pv") {
			t.Errorf("%s has no such statement", d)
		}
	}
}
