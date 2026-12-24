package tools

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/libsql"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/oracle"
	_ "manydb/internal/db/sqlite"
)

// Row 1 and row 2 differ in each column by something a careless comparison does not see: the case of a letter, a blank at the end,
// the last digit. Row 3 holds NULLs. T stands for the table.
var seenTables = []struct {
	name, env, url string
	cols           []string // definition, value in row 1, value in row 2
}{
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", []string{
		"n numeric|20.00|12345678901234567890.000000001", "nn numeric(30,10)|12345678901234567890.0000000001|12345678901234567890.0000000002", "i int|1|2", "b bigint|9223372036854775807|9223372036854775806", "s smallint|1|2",
		"f8 float8|0.1|0.30000000000000004", "f4 real|0.1|16777216", "fx float8|'NaN'|'-Infinity'", "o boolean|true|false", "t text|'Bob'|'bob'", "tb text|'a'|'a '", "te text|''|E'it''s \"q\" \\\\ / é\\n\\t'", "v varchar(20)|'a'|'A'", "c char(5)|'ab'|'AB'",
		"u uuid|'6f9619ff-8b86-d011-b42d-00c04fc964ff'|'6f9619ff-8b86-d011-b42d-00c04fc964fe'", "d date|'2024-01-02'|'0044-03-15 BC'", "ts timestamp|'2024-01-02 03:04:05.123456'|'2024-01-02 03:04:05.123457'", "tx timestamp|'infinity'|'2024-01-02'",
		"tz timestamptz|'2024-07-02 03:04:05.123456+05:30'|'2024-07-02 03:04:05.123455+05:30'", "ti time|'03:04:05.123456'|'03:04:05'", "tt time with time zone|'03:04:05+02'|'03:04:05+03'", "iv interval|'1 mon'|'30 days'",
		"j json|'{\"a\": 1}'|'{\"a\":1}'", "jb jsonb|'{\"a\": [1, 2.50]}'|'{\"a\": [1, 2.5, null]}'", "by bytea|'\\x00ff'|'\\x00fe'", "ia int[]|'{1,NULL,3}'|'{1,2,3}'", "ta text[]|ARRAY['a','b,c']|ARRAY['a','b','c']", "fa float8[]|'{0.1,NaN}'|'{0.1,1e300}'",
		"ip inet|'10.0.0.1/8'|'10.0.0.1'", "bt bit(4)|B'1010'|B'1011'", "p point|'(1,2)'|'(1,2.5)'", "x xml|'<a/>'|'<a></a>'", "r int4range|'[1,5)'|'[1,6)'", "m money|1.50|1.51", "ts2 tsvector|'a b'|'a c'", "en T_e|'x'|'X'", "cc T_c|ROW(1,'a')|ROW(1,'A')", "cy \"char\"|'a'|'b'"}},
	{"cockroach", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable", []string{
		"n decimal|20.00|21", "nn decimal(30,10)|12345678901234567890.0000000001|12345678901234567890.0000000002", "i int4|1|2", "b int8|9223372036854775807|9223372036854775806", "f8 float8|0.1|0.30000000000000004", "f4 real|0.1|16777216", "fx float8|'NaN'|'-Infinity'",
		"o bool|true|false", "t string|'Bob'|'bob'", "tb string|'a'|'a '", "v varchar(20)|'a'|'A'", "u uuid|'6f9619ff-8b86-d011-b42d-00c04fc964ff'|'6f9619ff-8b86-d011-b42d-00c04fc964fe'", "d date|'2024-01-02'|'2024-01-03'",
		"ts timestamp|'2024-01-02 03:04:05.123456'|'2024-01-02 03:04:05.123457'", "tz timestamptz|'2024-07-02 03:04:05.123456+05:30'|'2024-07-02 03:04:05.123455+05:30'", "ti time|'03:04:05.123456'|'03:04:05'", "iv interval|'1 mon'|'30 days'",
		"jb jsonb|'{\"a\": [1, 2.50]}'|'{\"a\": [1, 2.5, null]}'", "by bytes|'\\x00ff'|'\\x00fe'", "ia int8[]|ARRAY[1,NULL,3]|ARRAY[1,2,3]", "ta string[]|ARRAY['a','b,c']|ARRAY['a','b','c']", "ip inet|'10.0.0.1/8'|'10.0.0.1'", "bt bit(4)|B'1010'|B'1011'", "en T_e|'x'|'X'"}},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", append(slices.Clone(seenMySQL), "j json|'{\"a\": [1, 2.5]}'|'{\"a\": [1, 2.5, null]}'", "jt json|'\"a\"'|'\"A\"'")},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb", append(slices.Clone(seenMySQL), "j json|'{\"a\": 1}'|'{\"a\":1}'", "u uuid|'6f9619ff-8b86-d011-b42d-00c04fc964ff'|'6f9619ff-8b86-d011-b42d-00c04fc964fe'")},
	{"sqlite", "", "", seenSQLite},
	{"libsql", "MANYDB_TEST_URL_LIBSQL", "libsql://127.0.0.1:58080", seenSQLite},
	{"duckdb", "", "", []string{
		"n decimal(30,10)|12345678901234567890.0000000001|12345678901234567890.0000000002", "i integer|1|2", "b bigint|9223372036854775807|9223372036854775806", "h hugeint|170141183460469231731687303715884105727|170141183460469231731687303715884105726", "ub ubigint|18446744073709551615|18446744073709551614",
		"f8 double|0.1|0.30000000000000004", "f4 float|0.1|16777216", "fx double|'nan'|'-infinity'", "o boolean|true|false", "t varchar|'Bob'|'bob'", "tb varchar|'a'|'a '", "tn varchar COLLATE NOCASE|'a'|'A'", "te varchar|''|E'it''s \"q\" \\\\ / é\\n\\t'",
		"u uuid|'6f9619ff-8b86-d011-b42d-00c04fc964ff'|'6f9619ff-8b86-d011-b42d-00c04fc964fe'", "d date|'2024-01-02'|'2024-01-03'", "ts timestamp|'2024-01-02 03:04:05.123456'|'2024-01-02 03:04:05.123457'", "tz timestamptz|'2024-07-02 03:04:05.123456+05:30'|'2024-07-02 03:04:05.123455+05:30'",
		"ti time|'03:04:05.123456'|'03:04:05'", "iv interval|'1 month'|'31 days'", "j json|'{\"a\": 1}'|'{\"a\":1}'", "bl blob|'\\x00\\xFF'::blob|'\\x00\\xFE'::blob", "ia integer[]|[1,NULL,3]|[1,2,3]", "fa float[]|[0.1,1.5]|[0.1,1.25]", "sr struct(a integer, b varchar)|{'a':1,'b':'x'}|{'a':1,'b':'X'}",
		"m map(varchar, integer)|MAP{'a':1}|MAP{'a':2}", "un union(n integer, s varchar)|3|'q'::varchar", "fs struct(a float, b float[])|{'a':0.1,'b':[0.7]}|{'a':0.1,'b':[0.7,1]}", "bt bit|'1010'::bit|'1011'::bit", "en enum('x','X')|'x'|'X'"}},
	{"mssql", "MANYDB_TEST_URL_MSSQL", "", []string{
		"n decimal(30,10)|12345678901234567890.0000000001|12345678901234567890.0000000002", "i int|1|2", "b bigint|9223372036854775807|9223372036854775806", "f8 float|0.1|0.30000000000000004", "f4 real|0.1|16777216", "o bit|1|0", "mo money|1.5000|1.5001",
		"v varchar(20)|'Bob'|'bob'", "nv nvarchar(20)|N'é'|N'É'", "tb nvarchar(20)|N'a'|N'a '", "vm varchar(max)|'a'|'A'", "n4 nvarchar(4000)|REPLICATE(N'é', 4000)|REPLICATE(N'é', 3999)", "n5 nvarchar(max)|REPLICATE(CAST(N'é' AS nvarchar(max)), 9000)|REPLICATE(CAST(N'é' AS nvarchar(max)), 4001)", "v8 varchar(8000)|REPLICATE('a', 8000)|REPLICATE('a', 4000)", "c char(5)|'ab'|'AB'", "u uniqueidentifier|'6f9619ff-8b86-d011-b42d-00c04fc964ff'|'6f9619ff-8b86-d011-b42d-00c04fc964fe'",
		"d date|'2024-01-02'|'2024-01-03'", "dt datetime|'2024-01-02T03:04:05.123'|'2024-01-02T03:04:05.127'", "d2 datetime2|'2024-01-02T03:04:05.1234567'|'2024-01-02T03:04:05.1234568'", "tz datetimeoffset|'2024-01-02T03:04:05.1234567+05:30'|'2024-01-02T03:04:05.1234568+05:30'",
		"ti time|'03:04:05.1234567'|'03:04:05'", "bi varbinary(20)|0x00ff|0x00fe"}},
	{"oracle", "MANYDB_TEST_URL_ORACLE", "", []string{
		"n number(30,10)|12345678901234567890.0000000001|12345678901234567890.0000000002", "f8 binary_double|0.1|0.30000000000000004", "f4 binary_float|0.1|16777216", "v varchar2(20)|'Bob'|'bob'", "nv nvarchar2(20)|N'a'|N'a '", "c char(5)|'ab'|'AB'",
		"d date|DATE '2024-01-02'|DATE '2024-01-03'", "ts timestamp(9)|TIMESTAMP '2024-01-02 03:04:05.123456789'|TIMESTAMP '2024-01-02 03:04:05.123456788'", "tz timestamp with time zone|TIMESTAMP '2024-01-02 03:04:05.123456 +05:30'|TIMESTAMP '2024-01-02 03:04:05.123457 +05:30'", "r raw(20)|HEXTORAW('00ff')|HEXTORAW('00fe')", "cl clob|'a'|'A'", "v4 varchar2(4000)|RPAD('a', 4000, 'a')|RPAD('a', 3999, 'a')", "c4 clob|CONCAT(TO_CLOB(RPAD('b', 4000, 'b')), 'b')|TO_CLOB(RPAD('b', 4000, 'b'))"}},
}

var seenMySQL = []string{
	"n decimal(10,2)|20.00|20.01", "nn decimal(40,10)|123456789012345678901234567890.0000000001|123456789012345678901234567890.0000000002", "i int|1|2", "b bigint unsigned|18446744073709551615|18446744073709551614", "ti tinyint(1)|1|0",
	"f8 double|0.1|0.30000000000000004", "f4 float|0.1|1.1", "v varchar(20)|'Bob'|'bob'", "ve varchar(20)|'é'|'e'", "tb varchar(20)|'a'|'a '", "l1 varchar(20) CHARACTER SET latin1|'é'|'É'", "c char(5)|'ab'|'AB'", "tx text|''|'it''s \"q\" \\\\ / \\n\\t'",
	"en enum('x','y')|'x'|'y'", "st set('p','q')|'p,q'|'p'", "d date|'2024-01-02'|'0001-01-01'", "dt datetime(6)|'2024-01-02 03:04:05.123456'|'2024-01-02 03:04:05.123457'", "ts timestamp(6) NULL|'2024-07-02 03:04:05.123456'|'2024-07-02 03:04:05.123455'",
	"tm time(6)|'-13:04:05.123456'|'-13:04:05.123455'", "y year|2024|2023", "bt bit(10)|b'1010101010'|b'1'", "bi varbinary(20)|x'00ff'|x'00fe'", "bf binary(3)|x'00ff'|x'00ff01'", "bl blob|x'61'|x'41'"}

var seenSQLite = []string{
	"n numeric|20.5|20.25", "i integer|1|2", "b integer|9223372036854775807|9223372036854775806", "f real|0.1|0.30000000000000004", "o boolean|1|0", "ow boolean|'true'|1", "t text|'Bob'|'bob'", "tn text COLLATE NOCASE|'a'|'A'", "tr text COLLATE RTRIM|'a'|'a '",
	"d date|'2024-01-02'|'2024-01-03 00:00:00'", "ts datetime|'2024-01-02 03:04:05.123'|'2024-01-02T03:04:05.123Z'", "bl blob|x'00ff'|x'00fe'", "bt blob|'a'|x'61'", "a|1|2.5", "at|'1'|'01'", "de decimal(10,2)|19.99|'19.990x'"}

func seenOpen(t *testing.T, name, env, url string) func() db.Session {
	switch {
	case url != "" || os.Getenv(env) != "" && env != "":
		return func() db.Session { return openURL(t, env, url) }
	case env != "":
		t.Skip("set " + env)
	}
	driver := map[string]string{"sqlite": config.SQLite, "duckdb": config.DuckDB}[name]
	if _, err := osexec.LookPath("duckdb"); driver == config.DuckDB && (err != nil || os.Getenv("MANYDB_INTEGRATION") != "1") {
		t.Skip("needs the duckdb command-line tool, and MANYDB_INTEGRATION=1 because it starts that tool hundreds of times")
	}
	file := filepath.Join(t.TempDir(), "t.db")
	return func() db.Session {
		d, err := db.Lookup(driver)
		if err != nil {
			t.Fatal(err)
		}
		s, err := d.Open(context.Background(), config.Connection{Driver: driver, Database: file}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
}

// An edit or a delete of a loaded row goes through while the row is as it was loaded, and is refused, with everything else of the
// commit, once another client has changed what it is about (#505).
func TestSaveComparesLoadedValues(t *testing.T) {
	ctx := context.Background()
	for _, e := range seenTables {
		t.Run(e.name, func(t *testing.T) {
			open := seenOpen(t, e.name, e.env, e.url)
			s, other := open(), open()
			dialect := s.Caps().Dialect
			table := fmt.Sprintf("qa8_seen_%d", rand.IntN(1e9))
			on := strings.NewReplacer("T_e", table+"_e", "T_c", table+"_c")
			run := func(s db.Session, q string) {
				t.Helper()
				if _, err := s.Exec(ctx, q, 0); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			var defs, one, two, names []string
			for _, c := range e.cols {
				p := strings.Split(on.Replace(c), "|")
				defs, one, two, names = append(defs, p[0]), append(one, p[1]), append(two, p[2]), append(names, strings.Fields(p[0])[0])
			}
			id := "id int NOT NULL PRIMARY KEY"
			t.Cleanup(func() {
				for _, q := range []string{"DROP TABLE " + table, "DROP TABLE " + table + "_b", "DROP TYPE " + table + "_e", "DROP TYPE " + table + "_c"} {
					if _, err := s.Exec(ctx, q, 0); err != nil && strings.HasPrefix(q, "DROP TABLE") {
						t.Errorf("%s: %v", q, err)
					}
				}
			})
			if dialect == "postgres" {
				run(s, "CREATE TYPE "+table+"_e AS ENUM ('x', 'X')")
				if e.name == "postgres" {
					run(s, "CREATE TYPE "+table+"_c AS (a int, b text)")
				}
			}
			for _, n := range []string{table, table + "_b"} {
				run(s, "CREATE TABLE "+n+" ("+id+", "+strings.Join(defs, ", ")+")")
				run(s, "INSERT INTO "+n+" VALUES (1, "+strings.Join(one, ", ")+")")
				run(s, "INSERT INTO "+n+" VALUES (2, "+strings.Join(two, ", ")+")")
				run(s, "INSERT INTO "+n+" (id) VALUES (3)")
			}
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
			if dialect == "oracle" { // made without quotes
				ref.Name = strings.ToUpper(table)
			}
			cols, err := s.Columns(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			idCol := cols[0].Name // ID on Oracle
			load := func() *db.Result {
				t.Helper()
				res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: idCol}}, AsStored: true})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			show := func(r *db.Result) string { return fmt.Sprintf("%v", r.Rows) }
			change := func(kind db.ChangeKind, res *db.Result, row int, set ...db.KeyVal) db.Change {
				c := db.Change{Kind: kind, ObjRef: ref, Key: []db.KeyVal{{Col: idCol, Val: res.Rows[row][0]}}, Set: set}
				for i, col := range res.Columns {
					c.Was = append(c.Was, db.KeyVal{Col: col.Name, Val: res.Rows[row][i]})
				}
				return c
			}
			save := func(mode string, cs ...db.Change) ([]db.Statement, error) {
				stmts, err := s.Plan(db.CheckChanged(dialect, mode, cs, cols))
				if err != nil {
					return nil, fmt.Errorf("plan: %w", err)
				}
				return stmts, s.Apply(ctx, stmts)
			}
			put := func(col string, row, from int) { // as another client does it
				t.Helper()
				run(other, fmt.Sprintf("UPDATE %s SET %s = (SELECT %s FROM %s_b WHERE id = %d) WHERE id = %d", table, col, col, table, from, row))
			}
			loaded := load()
			for i, col := range loaded.Columns[1:] {
				if !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, col.Name) }) {
					t.Fatalf("column %s?", col.Name)
				}
				for row := range 3 {
					if e.name == "duckdb" && row == 1 { // each statement starts the tool
						continue
					}
					v := loaded.Rows[row][i+1]
					edit := change(db.Update, loaded, row, db.KeyVal{Col: col.Name, Val: v})
					stmts, err := save(db.CheckEdited, edit)
					if err != nil {
						t.Errorf("%s row %d, nobody changed it: %v\n%#v", col.Name, row+1, err, v)
						continue
					}
					if !strings.Contains(stmts[0].Text, "\n  AND ") || strings.Contains(stmts[0].Shown(), "not checked") {
						t.Errorf("%s row %d is not compared: %s", col.Name, row+1, stmts[0].Shown())
					}
					for from := range 3 {
						few := e.name == "duckdb"
						if from == row || few && from != 1 && (row != 2 || from != 0 || i > 2) {
							continue
						}
						put(col.Name, row+1, from+1)
						var now *db.Result
						if !few {
							now = load()
						}
						_, err := save(db.CheckEdited, edit)
						if st := db.Stale(err); st == nil || !slices.Equal(st.Columns, []string{col.Name}) || st.Change != 1 || !errors.Is(err, db.ErrRowGone) || db.MayBePartial(s, stmts, err) {
							t.Errorf("%s row %d changed to that of row %d: %v\n%s", col.Name, row+1, from+1, err, stmts[0].Shown())
						}
						if !few {
							if after := load(); show(after) != show(now) {
								t.Errorf("%s: a refused save changed the table\n%s\n%s", col.Name, show(now), show(after))
							}
						}
						put(col.Name, row+1, row+1)
					}
				}
			}
			// the rows of a query in the editor, whose values a driver may read in another way
			byQuery, err := s.Exec(ctx, "SELECT * FROM "+table+" ORDER BY id", 0)
			if err != nil || len(byQuery.Rows) != 3 {
				t.Fatalf("%v %v", byQuery, err)
			}
			for i, col := range byQuery.Columns[1:] {
				for row := range 2 {
					if e.name == "duckdb" && row > 0 {
						break
					}
					if stmts, err := save(db.CheckEdited, change(db.Update, byQuery, row, db.KeyVal{Col: col.Name, Val: loaded.Rows[row][i+1]})); err != nil {
						t.Errorf("%s row %d of a query, nobody changed it: %v\n%#v", col.Name, row+1, err, byQuery.Rows[row][i+1])
					} else if strings.Contains(stmts[0].Shown(), "not checked") {
						t.Errorf("%s of a query is not compared: %s", col.Name, stmts[0].Shown())
					}
					if dialect == "sqlite" { // true is saved as 1
						put(col.Name, row+1, row+1)
					}
				}
			}
			if got := load(); show(got) != show(loaded) {
				t.Fatalf("not as it was\n%s\n%s", show(loaded), show(got))
			}

			// another column than the edited one
			a, b := loaded.Columns[1].Name, loaded.Columns[2].Name
			put(a, 1, 2)
			want := load()
			edit := change(db.Update, loaded, 0, db.KeyVal{Col: b, Val: loaded.Rows[1][2]})
			if _, err := save(db.CheckRow, edit); db.Stale(err) == nil || !slices.Equal(db.Stale(err).Columns, []string{a}) {
				t.Errorf("row: %v", err)
			}
			if _, err := save(db.CheckEdited, change(db.Delete, loaded, 0)); db.Stale(err) == nil {
				t.Errorf("a delete of a row that was changed: %v", err)
			}
			if got := load(); show(got) != show(want) {
				t.Errorf("changed all the same: %s", show(got))
			}
			if _, err := save(db.CheckEdited, edit); err != nil {
				t.Errorf("another column was changed: %v", err)
			}
			if got := load(); db.FormatValue(got.Rows[0][1]) != db.FormatValue(loaded.Rows[1][1]) || db.FormatValue(got.Rows[0][2]) != db.FormatValue(loaded.Rows[1][2]) {
				t.Errorf("both changes should be there: %v", got.Rows[0][:3])
			}

			// two rows, one of them stale: nothing is saved
			fresh := load()
			put(a, 3, 1)
			want = load()
			_, err = save(db.CheckEdited, change(db.Update, fresh, 1, db.KeyVal{Col: b, Val: nil}), change(db.Update, fresh, 2, db.KeyVal{Col: a, Val: fresh.Rows[1][1]}))
			if st := db.Stale(err); st == nil || st.Change != 2 {
				t.Errorf("two edits: %v", err)
			}
			if got := load(); show(got) != show(want) {
				t.Errorf("a part was saved: %s", show(got))
			}

			// the row is gone, or as it was: every column of a row that nobody touched is compared
			fresh = load()
			if _, err := save(db.CheckRow, change(db.Delete, fresh, 1), change(db.Delete, fresh, 2)); err != nil {
				t.Errorf("delete: %v", err)
			}
			if _, err = save(db.CheckEdited, change(db.Update, fresh, 1, db.KeyVal{Col: b, Val: nil})); !errors.Is(err, db.ErrRowGone) || db.Stale(err) != nil {
				t.Errorf("an edit of a deleted row: %v", err)
			}
		})
	}
}

// The same for documents, whose stored values are read when the edit is planned: another client can be faster than that, or come between
// the plan and the commit.
func TestDocumentsCompareLoadedValues(t *testing.T) {
	ctx := context.Background()
	for _, e := range []struct {
		name, env, url, id, create, drop string
		insert, update, remove           string // of one document: the id, the field, the value
		pairs                            [][3]string
	}{
		{"mongo", "MANYDB_TEST_URL_MONGO", "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin", "_id", "", "db.T.drop()",
			`db.T.insertOne({_id: "%s", keep: "k", %s: %s})`, `db.T.updateOne({_id: "%s"}, {$set: {%s: %s}})`, `db.T.deleteOne({_id: "%s"})`, [][3]string{
				{"n", "20", "21"}, {"f", "0.1", "0.2"}, {"nan", "NaN", "1"}, {"dec", `NumberDecimal("20.00")`, `NumberDecimal("20.01")`}, {"l", `NumberLong("9007199254740993")`, `NumberLong("9007199254740992")`}, {"s", `"Bob"`, `"bob"`},
				{"d", `ISODate("2024-01-02T03:04:05.123Z")`, `ISODate("2024-01-02T03:04:05.124Z")`}, {"b", "true", "false"}, {"nu", "null", "1"}, {"nv", "1", "null"}, {"o", "{a: 1, b: [1, 2]}", "{a: 1, b: [1, 3]}"}, {"a", "[1, 2]", "[1, 2, 3]"}, {"re", "/a/", "/b/"}, {"oid", `ObjectId("65a000000000000000000001")`, `ObjectId("65a000000000000000000002")`}}},
		{"dynamodb", "MANYDB_TEST_URL_DYNAMODB", "dynamodb://manydb:manydb@127.0.0.1:58000/?region=us-east-1", "pk", `CREATE TABLE "T" {"keys":[{"name":"pk","type":"S"}]}`, `DROP TABLE "T"`,
			`INSERT INTO "T" VALUE {'pk': '%s', 'keep': 'k', '%s': %s}`, `UPDATE "T" SET "%[2]s" = %[3]s WHERE "pk" = '%[1]s'`, `DELETE FROM "T" WHERE "pk" = '%s'`, [][3]string{
				{"n", "20", "21"}, {"f", "0.1", "0.2"}, {"s", "'Bob'", "'bob'"}, {"b", "true", "false"}, {"nu", "NULL", "1"}, {"nv", "1", "NULL"}, {"o", "{'a': 1, 'b': [1, 2]}", "{'a': 1, 'b': [1, 3]}"}, {"a", "[1, 2]", "[1, 2, 3]"}, {"st", "<<'a', 'b'>>", "<<'a', 'c'>>"}}},
	} {
		t.Run(e.name, func(t *testing.T) {
			s, other := openURL(t, e.env, e.url), openURL(t, e.env, e.url)
			dialect := s.Caps().Dialect
			table := fmt.Sprintf("qa8_seen_%d", rand.IntN(1e9))
			on := strings.NewReplacer("db.T.", "db."+table+".", `"T"`, `"`+table+`"`)
			run := func(q string, args ...any) {
				t.Helper()
				if q = on.Replace(q); len(args) > 0 {
					q = fmt.Sprintf(q, args...)
				}
				if _, err := other.Exec(ctx, q, 0); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			if e.create != "" {
				run(e.create)
			}
			defer run(e.drop)
			for _, p := range e.pairs {
				run(e.insert, p[0], p[0], p[1])
			}
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
			for _, p := range e.pairs {
				f := p[0]
				load := func() (*db.Result, db.Change) {
					t.Helper()
					res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 100})
					if err != nil {
						t.Fatal(err)
					}
					at := func(n string) int {
						return slices.IndexFunc(res.Columns, func(c db.ResultColumn) bool { return c.Name == n })
					}
					for _, r := range res.Rows {
						if db.FormatValue(r[at(e.id)]) != f {
							continue
						}
						c := db.Change{ObjRef: ref, Kind: db.Update, Key: []db.KeyVal{{Col: e.id, Val: r[at(e.id)]}}}
						for i, col := range res.Columns {
							c.Was = append(c.Was, db.KeyVal{Col: col.Name, Val: r[i]})
						}
						return res, c
					}
					t.Fatalf("no document %s", f)
					return nil, db.Change{}
				}
				cols, err := s.Columns(ctx, ref)
				if err != nil {
					t.Fatal(err)
				}
				plan := func(c db.Change) ([]db.Statement, error) {
					return s.Plan(db.CheckChanged(dialect, db.CheckEdited, []db.Change{c}, cols))
				}
				_, c := load()
				var was any
				for _, kv := range c.Was {
					if kv.Col == f {
						was = kv.Val
					}
				}
				edit := c
				edit.Set = []db.KeyVal{{Col: f, Val: db.Null}}
				stmts, err := plan(edit)
				if err != nil {
					t.Errorf("%s: %v", f, err)
					continue
				}
				if strings.Contains(stmts[0].Shown(), "not checked") {
					t.Errorf("%s is not compared: %s", f, stmts[0].Shown())
				}
				stale := func(when string, err error) {
					t.Helper()
					if st := db.Stale(err); st == nil || !slices.Contains(st.Columns, f) || st.Change != 1 || db.MayBePartial(s, stmts, err) {
						t.Errorf("%s, %s: %v\n%s", f, when, err, stmts[0].Shown())
					}
					if _, now := load(); db.SameShown(now.Was[slices.IndexFunc(now.Was, func(kv db.KeyVal) bool { return kv.Col == f })].Val, was) {
						t.Errorf("%s, %s: the other value is gone", f, when)
					}
				}
				drop := c
				drop.Kind = db.Delete
				dropping, err := plan(drop)
				if err != nil {
					t.Errorf("%s: delete: %v", f, err)
					continue
				}
				run(e.update, f, f, p[2])
				stale("changed after the plan", s.Apply(ctx, stmts))
				stale("deleted after that", s.Apply(ctx, dropping))
				_, err = plan(edit)
				stale("changed before the plan", err)
				run(e.update, f, f, p[1])
				run(e.update, f, "keep", map[string]string{"mongo": `"other"`, "dynamodb": "'other'"}[e.name])
				if err := s.Apply(ctx, stmts); err != nil {
					t.Errorf("%s: another field was changed: %v\n%s", f, err, stmts[0].Shown())
				}
				_, now := load()
				for _, kv := range now.Was {
					if kv.Col == f && !db.IsNull(kv.Val) || kv.Col == "keep" && kv.Val != "other" {
						t.Errorf("%s: both changes should be there: %v", f, now.Was)
					}
				}
				now.Kind = db.Delete
				if dropping, err = plan(now); err == nil {
					err = s.Apply(ctx, dropping)
				}
				if err != nil {
					t.Errorf("%s: delete of a document that nobody touched: %v", f, err)
				}
				if err := s.Apply(ctx, stmts); !errors.Is(err, db.ErrRowGone) || db.Stale(err) != nil {
					t.Errorf("%s: an edit of a document that is gone: %v", f, err)
				}
			}
		})
	}
}
