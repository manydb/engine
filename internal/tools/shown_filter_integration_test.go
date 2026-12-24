package tools

import (
	"context"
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
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/duckdb"
)

// Every value that a cell shows, used as a filter, finds the rows whose cells show it and no others (#693). T stands for the table.
var shownFilters = []struct {
	name, env, url string
	setup, drop    []string
	fold           bool        // Contains does not tell upper from lower case
	more           [][4]string // column, operator, value, and the rows or what the error says
}{
	{"clickhouse", "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", []string{
		`CREATE TABLE T (id UInt32, a Array(String), an Array(Nullable(Int32)), a64 Array(Int64), au Array(UInt64), aa Array(Array(String)), af Array(Float64), af32 Array(Float32), ad Array(Decimal(10,2)),
			ats Array(DateTime64(3)), adt Array(DateTime('Asia/Tokyo')), ada Array(Date), ab Array(Bool), au8 Array(UInt8), big Array(Int256), ubig Array(UInt256), fs Array(FixedString(3)), uu Array(UUID), en Array(Enum8('x,)' = 1, 'y' = 2)), lc Array(LowCardinality(Nullable(String))),
			ms Map(String, Int32), m64 Map(String, UInt64), mi Map(UInt64, String), mm Map(String, Map(String, Array(Int64))), md Map(Date, Decimal(9, 3)), mt Map(Date, DateTime),
			t Tuple(Int32, String), tn Tuple(b Int32, a String, c Nullable(Int64)), tq Tuple(` + "`c d`" + ` Nullable(Int64), a String), tt Array(Tuple(Int32, Nullable(String))), at Array(Tuple(z Int8, y String)), p Point, r Ring, pg Polygon,
			dec Decimal(38,10), dn Nullable(Decimal(9,2))) ENGINE = MergeTree ORDER BY id`,
		`INSERT INTO T VALUES (1, ['a'], [1,NULL], [9007199254740993], [18446744073709551615], [['a'],[]], [0.1,1,1e-7,1e21], [0.1,1.5], [1.5,2], ['2024-01-02 03:04:05.120','2024-01-02 03:00:00.000'], ['2024-01-02 03:04:05'], ['2024-01-02'], [true,false], [1,2], ['-170141183460469231731687303715884105728','7'], ['170141183460469231731687303715884105728','7'], ['ab','abc'], ['6f9619ff-8b86-d011-b42d-00c04fc964ff'], ['x,)','y'], ['q',NULL],
			{'k':1,'a':2}, {'k':5}, {10:'x',9:'5'}, {'o':{'i':[1,2]}}, {'2024-01-02':1.5}, {'2024-01-02':'2024-01-02 03:04:05'},
			(1,'a'), (1,'x',NULL), (NULL,'x'), [(1,'a'),(2,NULL)], [(1,'q')], (0,0), [(0,0),(1.5,2)], [[(0,0),(1,1)]], 1, 1.5)`,
		`INSERT INTO T VALUES (2, ['it''s "q" \\ / é\n\t<b>', 'b,c'], [], [1,2], [1], [], [nan,inf,-inf], [], [], [], [], [], [], [], [], [], [], [], [], [],
			{}, {'k/"':7}, {}, {}, {}, {}, (0,''), (0,'',5), (5,''), [], [], (1,2.5), [], [], 12.25, NULL)`,
		`INSERT INTO T (id) VALUES (3)`}, nil, false, [][4]string{
		{"a", "=", "['a']", "[1]"}, {"a", "=", ` [ "a" ] `, "[1]"}, {"a", ">", `["a"]`, "[2]"}, {"a", "BETWEEN", `["a"] AND ["b"]`, "[1]"}, {"t", ">=", `[1,"a"]`, "[1]"}, {"t", "=", "(1,'a')", "[1]"},
		{"ms", "=", `{"k": 1, "a": 2}`, "[1]"}, {"ms", "<", `{"k":1}`, "ms: values of type Map(String, Int32) have no order"}, {"ms", "Contains", "k", "[1]"}, {"dec", "Contains", ".25", "[2]"},
		{"", "Contains", "1.0000000000", "[1]"}, {"", "=", "12.2500000000", "[2]"}}},
	{"duckdb", "", "", []string{
		`CREATE TYPE mood AS ENUM ('a', 'b')`,
		`CREATE TABLE T (id INTEGER, l VARCHAR[], s STRUCT(a INTEGER, "b c" VARCHAR), m MAP(VARCHAR, INTEGER), mi MAP(INTEGER, DOUBLE), f FLOAT[], d DATE[], ts TIMESTAMP[], b BLOB[], h HUGEINT[], dc DECIMAL(10,2)[], u UNION(n INTEGER, s VARCHAR),
			ar INTEGER[2], ub UBIGINT[], e mood[], fl FLOAT, db DOUBLE, dl DOUBLE[], fa FLOAT[2], fs STRUCT("it's" FLOAT, "c ""d" DOUBLE[]), fm MAP(FLOAT, FLOAT), fu UNION(n FLOAT, s VARCHAR), fn STRUCT(x MAP(VARCHAR, FLOAT[]))[], nn STRUCT(x INTEGER[], y MAP(VARCHAR, VARCHAR[])), iv INTERVAL[], bi BIT[])`,
		`INSERT INTO T VALUES (1, ['a', 'it''s "q" \ / é', NULL, E'n\nl\t'], {'a': 1, 'b c': 'x'}, MAP{'k': 1, 'a': 2}, MAP{2: 0.1, 1: 1e30}, [0.1, 1.5, 1e-7, 1], ['2024-01-02'], ['2024-01-02 03:04:05.12'], ['\x00\xFFab'::BLOB], [170141183460469231731687303715884105727, 1], [1.5, 2.25], 3,
			[1, 2], [18446744073709551615], ['a'], 0.1, 0.1, [0.1, 'nan', 1e16], [16777216, 1e16], {'it''s': 0.7, 'c "d': [1e-7, NULL]}, MAP{0.1::FLOAT: 0.2::FLOAT}, 0.7::FLOAT, [{'x': MAP{'k': [0.1, NULL]}}, NULL], {'x': [1, NULL], 'y': MAP{'q': ['z']}}, [INTERVAL 1 DAY], ['101'::BIT])`,
		`INSERT INTO T VALUES (2, [], {'a': NULL, 'b c': NULL}, MAP{}, MAP{}, [], [], [], [], [], [], 'q'::VARCHAR, [NULL, 3], [], [], 3.4e38, 1e21, ['inf', '-inf', 1e21, -0.0], [NULL, 3.4e38], {'it''s': 'nan', 'c "d': NULL}, MAP{}, 'q'::VARCHAR, [], {'x': [], 'y': MAP{}}, [], [])`,
		`INSERT INTO T (id) VALUES (3)`}, nil, true, [][4]string{
		{"l", "=", "[]", "[2]"}, {"m", "=", ` {"k": 1, "a": 2} `, "[1]"}, {"f", "=", "[0.1, 1.5, 1e-7, 1]", "[1]"}, {"l", ">", `["Z"]`, "[1]"}, {"dc", "BETWEEN", "[1] AND [2]", "[1]"}, {"s", "=", `{'a': 1, 'b c': x}`, "[1]"},
		{"", "=", `{"k":1,"a":2}`, "[1]"}}},
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", []string{
		`CREATE TYPE T_c AS (a int, "B" text)`,
		`CREATE TABLE T (id int, c T_c, ca T_c[], x xml, p point, pa point[], b box, ci circle, pt path, po polygon, l line, ls lseg, jp jsonpath, xi xid, ja json[])`,
		`INSERT INTO T VALUES (1, (1,'a'), ARRAY[(1,'a')::T_c], '<a/>', '(0,0)', '{"(0,0)"}', '((2,2),(0,0))', '<(0,0),1>', '((0,0),(1,1))', '((0,0),(1,1))', '{1,2,3}', '[(0,0),(1,1)]', '$."a"', '5', ARRAY['{"a": 1}', '2']::json[])`,
		`INSERT INTO T VALUES (2, (NULL,'b, "q"'), '{}', '<b>x</b>', '(1.5,2)', '{}', '((4,1),(0,0))', '<(5,5),1>', '[(5,5),(1,1)]', '((5,5),(1,1))', '{4,2,3}', '[(9,0),(1,1)]', '$."b"', '6', '{}')`,
		`INSERT INTO T (id) VALUES (3)`}, []string{"DROP TYPE T_c"}, true, [][4]string{
		{"c", "<", "(2,a)", "c: values of type"}, {"x", "<", "<b/>", "x: values of type xml have no order"}, {"x", "BETWEEN", "a AND b", "have no order"}, {"b", "<", "(1,1),(0,0)", "[]"}, {"xi", "=", "5", "[1]"}, {"p", "IS NULL", "", "[3]"},
		{"", "=", "(1,a)", "[1]"}}},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", []string{
		"CREATE TABLE T (id int, b bit(10), o bit(1), w bit(64))", "INSERT INTO T VALUES (1, 682, 1, 18446744073709551615), (2, 2, 0, 65), (3, NULL, NULL, NULL)"}, nil, true, [][4]string{{"b", ">", "5", "[1]"}, {"o", "=", "true", "[1]"}, {"", "=", "682", "[1]"}}},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb", []string{
		"CREATE TABLE T (id int, b bit(10), o bit(1), w bit(64))", "INSERT INTO T VALUES (1, 682, 1, 18446744073709551615), (2, 2, 0, 65), (3, NULL, NULL, NULL)"}, nil, true, [][4]string{{"b", ">", "5", "[1]"}, {"o", "=", "true", "[1]"}, {"", "=", "682", "[1]"}}},
}

func TestFilterByShownValue(t *testing.T) {
	ctx := context.Background()
	for _, e := range shownFilters {
		t.Run(e.name, func(t *testing.T) {
			var s db.Session
			if e.url != "" {
				s = openURL(t, e.env, e.url)
			} else {
				if _, err := osexec.LookPath("duckdb"); err != nil || os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("needs the duckdb command-line tool, and MANYDB_INTEGRATION=1 because it starts that tool hundreds of times")
				}
				d, err := db.Lookup(config.DuckDB)
				if err == nil {
					s, err = d.Open(ctx, config.Connection{Driver: config.DuckDB, Database: filepath.Join(t.TempDir(), "t.db")}, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			table := fmt.Sprintf("shown_%d", rand.IntN(1e9))
			on := strings.NewReplacer("TABLE T ", "TABLE "+table+" ", "INTO T ", "INTO "+table+" ", "T_c", table+"_c")
			defer func() {
				for _, q := range append([]string{"DROP TABLE T "}, e.drop...) {
					s.Exec(ctx, on.Replace(q), 0)
				}
			}()
			for _, q := range e.setup {
				if _, err := s.Exec(ctx, on.Replace(q), 0); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
			all, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
			if err != nil || len(all.Rows) != 3 {
				t.Fatalf("%v %v", all, err)
			}
			cell := func(r, c int) (string, bool) { return db.FormatValue(all.Rows[r][c]), all.Rows[r][c] != nil }
			for _, m := range e.more {
				res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: m[0], Op: m[1], Value: m[2], Enabled: true}}}, Sort: []db.Sort{{Column: "id"}}, Columns: []string{"id"}})
				got := fmt.Sprint(err)
				if err == nil {
					got = "["
					for _, r := range res.Rows {
						got = strings.TrimPrefix(got+" "+db.FormatValue(r[0]), "[ ")
					}
					got = "[" + strings.TrimPrefix(got, "[") + "]"
				}
				if !strings.Contains(got, m[3]) {
					t.Errorf("%s %s %s: %s, want %s", m[0], m[1], m[2], got, m[3])
				}
			}
			for c, col := range all.Columns {
				if col.Name == "id" {
					continue
				}
				for from := range all.Rows {
					v, ok := cell(from, c)
					if !ok || v == "" {
						continue
					}
					for op, val := range map[string]string{"=": v, "<>": v, "IN": db.ListItem(v) + ", " + db.ListItem(v), "NOT IN": db.ListItem(v), "Contains": v, "Not contains": v, "Has prefix": v[:1], "Has suffix": v[len(v)-1:]} {
						if e.name == "duckdb" && (op == "<>" || op == "IN" || op == "Contains" || op == "Has suffix") { // each query starts the tool: the others say the same
							continue
						}
						var want []string
						for r := range all.Rows {
							x, ok := cell(r, c)
							same, y := x == v, val
							if e.fold {
								x, y = strings.ToLower(x), strings.ToLower(y)
							}
							hit := map[string]bool{"=": same, "<>": !same, "IN": same, "NOT IN": !same, "Contains": strings.Contains(x, y), "Not contains": !strings.Contains(x, y),
								"Has prefix": strings.HasPrefix(x, y), "Has suffix": strings.HasSuffix(x, y)}[op]
							if ok && hit {
								want = append(want, db.FormatValue(all.Rows[r][0]))
							}
						}
						q := db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: col.Name, Op: op, Value: val, Enabled: true}}}}
						n, err := s.Count(ctx, q, false) // without the select list, which may give a column of ClickHouse as text
						if err == nil && n.N != int64(len(want)) {
							t.Errorf("%s (%s) %s %s: %d rows counted, want %d", col.Name, col.Type, op, val, n.N, len(want))
						}
						res, err := s.Rows(ctx, q)
						if err != nil {
							t.Errorf("%s (%s) %s %s: %v", col.Name, col.Type, op, val, err)
							continue
						}
						var got []string
						for _, r := range res.Rows {
							got = append(got, db.FormatValue(r[0]))
						}
						slices.Sort(got)
						slices.Sort(want)
						if !slices.Equal(got, want) {
							t.Errorf("%s (%s) %s %s: rows %v, want %v", col.Name, col.Type, op, val, got, want)
						}
					}
				}
			}
		})
	}
}
