package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

type keyPageEngine struct {
	name, url string
	noWalk    bool     // the engine's key is not unique: always OFFSET
	types     []string // of a key column, with values that sort in an order of their own
}

var textKeys = []string{"a", "A", "b", "B", "aa", "Ab", "10", "9", "_x", "it's", "z", "Z", `back\slash`, "Ä", "ö", "ß", "日本", "%", "a b", "a-b", ""}

func numKeys(from, step int) (out []string) {
	for i := range 21 {
		out = append(out, fmt.Sprint(from+i*step))
	}
	return out
}

// keysOf are 21 different values for a key column of a type.
func keysOf(typ string) []string {
	var out []string
	for i := range 21 {
		switch t := strings.ToLower(typ); {
		case strings.HasPrefix(t, "uuid"):
			out = append(out, fmt.Sprintf("%08x-0000-4000-8000-%012x", uint32(i*2654435761), i))
		case strings.HasPrefix(t, "timestamptz"):
			out = append(out, fmt.Sprintf("2024-10-27 0%d:%02d:00.%06d+0%d", i%5, i, i*7, i%4))
		case strings.HasPrefix(t, "timestamp"), strings.HasPrefix(t, "datetime"):
			out = append(out, fmt.Sprintf("2024-10-27 0%d:%02d:00.%06d", i%5, i, i*7))
		case strings.HasPrefix(t, "date"):
			out = append(out, fmt.Sprintf("%d-0%d-15", 1890+i*13, 1+i%9))
		case strings.HasPrefix(t, "numeric"):
			out = append(out, fmt.Sprintf("%d12345678901234567890.%d", i-10, i*7919))
		case strings.Contains(t, "unsigned"), t == "ubigint":
			out = append(out, fmt.Sprintf("184467440737095%05d", i*51))
		case strings.Contains(t, "int"):
			return numKeys(-100, 11)
		case strings.Contains(t, "bytea"):
			out = append(out, fmt.Sprintf(`\x%02x00%02x`, i*37%256, i))
		case strings.Contains(t, "binary"):
			out = append(out, string([]byte{byte(65 + i*37%26), '%', byte(65 + i)}))
		default:
			return textKeys
		}
	}
	return out
}

func keyPageEngines(t *testing.T) []keyPageEngine {
	return []keyPageEngine{
		{name: "sqlite", url: "sqlite://" + filepath.Join(t.TempDir(), "p.db"), types: []string{"INTEGER", "TEXT", "VARCHAR(20)", "TEXT COLLATE NOCASE"}},
		{name: "duckdb", url: "duckdb://" + filepath.Join(t.TempDir(), "p.duckdb"), types: []string{"BIGINT", "UBIGINT", "VARCHAR", "UUID", "DATE", "TIMESTAMP"}},
		{name: "postgresql", url: "postgresql://manydb:manydb@127.0.0.1:55432/manydb", types: []string{"smallint", "bigint", "numeric", "text", "varchar(20)", "char(12)", "uuid", "date", "timestamp", "timestamptz", "bytea", `text COLLATE "C"`}},
		{name: "cockroachdb", url: "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable", types: []string{"INT2", "INT8", "NUMERIC", "TEXT", "VARCHAR(20)", "UUID", "DATE", "TIMESTAMP", "TIMESTAMPTZ", "BYTEA"}},
		{name: "mysql", url: "mysql://manydb:manydb@127.0.0.1:53306/manydb", types: []string{"INT", "BIGINT UNSIGNED", "VARCHAR(20)", "VARCHAR(20) CHARACTER SET latin1 COLLATE latin1_general_cs", "CHAR(20) COLLATE utf8mb4_bin", "VARBINARY(16)", "DATE", "DATETIME(6)"}},
		{name: "mariadb", url: "mariadb://manydb:manydb@127.0.0.1:53307/manydb", types: []string{"INT", "BIGINT UNSIGNED", "VARCHAR(20)", "CHAR(20) COLLATE utf8mb4_bin", "VARBINARY(16)", "DATE", "DATETIME(6)"}},
		{name: "clickhouse", url: "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", noWalk: true},
		{name: "mongodb", url: "mongodb://manydb:manydb@127.0.0.1:57017/manydb_it_page_key?authSource=admin"},
	}
}

// rows is a page size: DuckDB starts a program for each page, so it gets fewer of them.
func (e keyPageEngine) rows(n int) int {
	if e.name == "duckdb" {
		return n * 5 / 2
	}
	return n
}

func (e keyPageEngine) open(t *testing.T) db.Session {
	t.Helper()
	if e.name != "sqlite" && e.name != "duckdb" && os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	c, err := config.ParseURL(e.url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		if e.name == "duckdb" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func runAll(t *testing.T, s db.Session, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := s.Exec(context.Background(), q, 0); err != nil {
			t.Fatalf("%.200s: %v", q, err)
		}
	}
}

// table makes a table of its own and drops it afterwards; rows are lists of literals.
func (e keyPageEngine) table(t *testing.T, s db.Session, name, cols, key string, rows []string) db.ObjRef {
	t.Helper()
	drop := "DROP TABLE IF EXISTS " + name
	engine := ""
	if e.noWalk {
		engine = " ENGINE = MergeTree"
	}
	runAll(t, s, drop, "CREATE TABLE "+name+" ("+cols+", PRIMARY KEY ("+key+"))"+engine)
	t.Cleanup(func() { s.Exec(context.Background(), drop, 0) })
	for part := range slices.Chunk(rows, 1000) {
		runAll(t, s, "INSERT INTO "+name+" VALUES "+strings.Join(part, ", "))
	}
	return e.ref(s, name)
}

func (e keyPageEngine) ref(s db.Session, name string) db.ObjRef {
	return db.ObjRef{Schema: s.CurrentSchema(), Name: name, Kind: db.KindTable}
}

func rowText(res *db.Result) []string {
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		var cells []string
		for _, v := range r {
			cells = append(cells, db.FormatValue(v))
		}
		out[i] = strings.Join(cells, "|")
	}
	return out
}

func readPage(t *testing.T, s db.Session, q db.RowQuery) *db.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := db.ReadPage(ctx, s, q)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// samePages reads all pages by OFFSET, then forwards and backwards by the key of the neighbour: the rows must be the same.
func samePages(t *testing.T, s db.Session, q db.RowQuery, total int) {
	t.Helper()
	q.AsStored = true
	var pages [][]string
	for q.Offset = 0; ; q.Offset += q.Limit {
		res := readPage(t, s, q)
		if len(res.Rows) == 0 {
			break
		}
		pages = append(pages, rowText(res))
	}
	if n := (total + q.Limit - 1) / q.Limit; len(pages) != n {
		t.Fatalf("%d pages, want %d", len(pages), n)
	}
	q.Offset = 0
	res := readPage(t, s, q)
	sent := func(k *db.PageKey) *db.PageKey { // as the browser sends it back
		t.Helper()
		if k == nil {
			t.Fatalf("no key to go on from: order %v, columns %v", res.Order, res.Columns)
		}
		return db.ParsePageKey(k.Text())
	}
	for i := 1; i < len(pages); i++ {
		q.At, q.Offset = sent(res.Beside(false)), i*q.Limit
		if res = readPage(t, s, q); res.Walked == nil {
			t.Fatalf("page %d was read by OFFSET", i+1)
		}
		if got := rowText(res); !slices.Equal(got, pages[i]) {
			t.Fatalf("page %d by key:\n%v\nby OFFSET:\n%v", i+1, got, pages[i])
		}
		if more := i < len(pages)-1; res.Walked.More != more || res.Walked.Offset != q.Offset {
			t.Fatalf("page %d of %d: %+v", i+1, len(pages), res.Walked)
		}
	}
	for i := len(pages) - 2; i >= 0; i-- {
		q.At, q.Offset = sent(res.Beside(true)), i*q.Limit
		if res = readPage(t, s, q); res.Walked == nil {
			t.Fatalf("page %d was read by OFFSET on the way back", i+1)
		}
		if got := rowText(res); !slices.Equal(got, pages[i]) {
			t.Fatalf("page %d by key on the way back:\n%v\nby OFFSET:\n%v", i+1, got, pages[i])
		}
		if !res.Walked.More || res.Walked.Offset != q.Offset {
			t.Fatalf("back on page %d: %+v", i+1, res.Walked)
		}
	}
}

func TestPagesByKeyAreThePagesByOffset(t *testing.T) {
	const n = 5000
	filter := db.FilterSet{Or: true, Filters: []db.Filter{{Column: "g", Op: "<", Value: "3", Enabled: true}, {Column: "g", Op: "=", Value: "5", Enabled: true}}}
	kept := 0
	for i := range n {
		if g := i % 7; g < 3 || g == 5 {
			kept++
		}
	}
	for _, e := range keyPageEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			s := e.open(t)
			var one, two db.ObjRef
			if e.name == "mongodb" {
				one = e.ref(s, "qa_page_key_one")
				runAll(t, s, "db.qa_page_key_one.drop()")
				t.Cleanup(func() { s.Exec(context.Background(), "db.qa_page_key_one.drop()", 0) })
				for part := range 5 {
					var docs []string
					for i := part * 1000; i < part*1000+1000; i++ {
						id := []string{fmt.Sprint(i), fmt.Sprintf(`"k%d"`, i), fmt.Sprintf(`ObjectId("%024x")`, i), fmt.Sprintf(`{a: %d, b: "x"}`, i), fmt.Sprintf(`ISODate("2024-01-01T00:00:%02d.%03dZ")`, i/1000, i%1000), fmt.Sprintf("%d.5", i)}[i%6]
						docs = append(docs, fmt.Sprintf(`{_id: %s, g: %d}`, id, i%7))
					}
					runAll(t, s, "db.qa_page_key_one.insertMany(["+strings.Join(docs, ", ")+"])")
				}
				id := []db.Sort{{Column: "_id"}}
				samePages(t, s, db.RowQuery{ObjRef: one, Sort: id, Limit: e.rows(700)}, n)
				samePages(t, s, db.RowQuery{ObjRef: one, Sort: []db.Sort{{Column: "_id", Desc: true}}, Limit: e.rows(700)}, n)
				samePages(t, s, db.RowQuery{ObjRef: one, Sort: id, Filters: filter, Limit: e.rows(700)}, kept)
				if res := readPage(t, s, db.RowQuery{ObjRef: one, Limit: 700}); res.Order != nil {
					t.Error("without a sort the documents come in no order, so there is none to go on in")
				}
				return
			}
			var a, b []string
			for i := range n {
				a = append(a, fmt.Sprintf("(%d, %d, 'v%d')", i*3-4000, i%7, i))
				b = append(b, fmt.Sprintf("(%d, %d, %d)", i%40, i/40-60, i%7))
			}
			one = e.table(t, s, "qa_page_key_one", "id INT NOT NULL, g INT NOT NULL, v VARCHAR(20)", "id", a)
			if e.noWalk {
				res := readPage(t, s, db.RowQuery{ObjRef: one, Sort: []db.Sort{{Column: "id"}}, Limit: 700})
				if res.Order != nil {
					t.Fatal("rows can share this key: a walk would skip some")
				}
				k := &db.PageKey{Order: []db.Sort{{Column: "id"}}, Key: []any{int64(0)}}
				if got := readPage(t, s, db.RowQuery{ObjRef: one, Sort: []db.Sort{{Column: "id"}}, Limit: 700, Offset: 700, At: k}); got.Walked != nil || len(got.Rows) != 700 || got.Rows[0][0] != int64(700*3-4000) {
					t.Fatalf("not the page at the offset: %v", got.Rows[0])
				}
				return
			}
			samePages(t, s, db.RowQuery{ObjRef: one, Limit: e.rows(700)}, n)
			samePages(t, s, db.RowQuery{ObjRef: one, Sort: []db.Sort{{Column: "id", Desc: true}}, Limit: e.rows(700)}, n)
			samePages(t, s, db.RowQuery{ObjRef: one, Filters: filter, Limit: e.rows(700)}, kept)
			samePages(t, s, db.RowQuery{ObjRef: one, Limit: e.rows(1000)}, n) // the last page is full
			// the key has its columns in another order than the table
			two = e.table(t, s, "qa_page_key_two", "a INT NOT NULL, b INT NOT NULL, g INT NOT NULL", "b, a", b)
			samePages(t, s, db.RowQuery{ObjRef: two, Limit: e.rows(700)}, n)
			samePages(t, s, db.RowQuery{ObjRef: two, Sort: []db.Sort{{Column: "a", Desc: true}}, Filters: filter, Limit: e.rows(700)}, kept)
			samePages(t, s, db.RowQuery{ObjRef: two, Sort: []db.Sort{{Column: "a", Desc: true}, {Column: "b"}}, Limit: e.rows(700)}, n)
			for _, q := range []db.RowQuery{{Sort: []db.Sort{{Column: "g"}}}, {Columns: []string{"g", "v"}}} {
				q.ObjRef, q.Limit = one, 700
				if k := readPage(t, s, q).Beside(false); k != nil {
					t.Errorf("sort %v, columns %v: %v cannot find the next page", q.Sort, q.Columns, k)
				}
			}
		})
	}
}

// The server has to compare the values of a key in the order it sorts them in, whatever their type and collation.
func TestPagesByKeyOfEveryType(t *testing.T) {
	for _, e := range keyPageEngines(t) {
		t.Run(e.name, func(t *testing.T) {
			s := e.open(t)
			for _, typ := range e.types {
				t.Run(typ, func(t *testing.T) {
					keys, seen := []string{}, map[string]bool{}
					for _, k := range keysOf(typ) {
						if strings.Contains(typ, "latin1") && k == "日本" {
							continue
						}
						same := k // what the column takes for the same key
						if sql := e.name == "mysql" || e.name == "mariadb"; sql && typ == "VARCHAR(20)" || strings.Contains(typ, "NOCASE") {
							same = strings.NewReplacer("ä", "a", "ö", "o", "ß", "ss").Replace(strings.ToLower(k))
						}
						if !seen[same] {
							seen[same] = true
							if e.name == "mysql" || e.name == "mariadb" {
								k = strings.ReplaceAll(k, `\`, `\\`)
							}
							keys = append(keys, "('"+strings.ReplaceAll(k, "'", "''")+"')")
						}
					}
					ref := e.table(t, s, "qa_page_key_type", "k "+typ+" NOT NULL", "k", keys)
					samePages(t, s, db.RowQuery{ObjRef: ref, Limit: e.rows(2)}, len(keys))
					samePages(t, s, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "k", Desc: true}}, Limit: e.rows(3)}, len(keys))
				})
			}
		})
	}
}

// Rows that come and go between two pages: nothing is shown twice, and nothing that was there all the time is left out.
func TestPagesByKeyWhileRowsChange(t *testing.T) {
	const n = 5000
	for _, e := range keyPageEngines(t) {
		if e.noWalk {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			s := e.open(t)
			const name = "qa_page_key_moves"
			var ref db.ObjRef
			q := db.RowQuery{Limit: 700, AsStored: true}
			add := func(id int) string { return fmt.Sprintf("INSERT INTO %s VALUES (%d, 'new')", name, id) }
			del := func(from, to int) string {
				return fmt.Sprintf("DELETE FROM %s WHERE id >= %d AND id < %d", name, from, to)
			}
			if e.name == "mongodb" {
				ref, q.Sort = e.ref(s, name), []db.Sort{{Column: "_id"}}
				var docs []string
				for i := range n {
					docs = append(docs, fmt.Sprintf(`{_id: %d, v: "old"}`, i*10))
				}
				runAll(t, s, "db."+name+".drop()", "db."+name+".insertMany(["+strings.Join(docs, ", ")+"])")
				t.Cleanup(func() { s.Exec(context.Background(), "db."+name+".drop()", 0) })
				add = func(id int) string { return fmt.Sprintf(`db.%s.insertOne({_id: %d, v: "new"})`, name, id) }
				del = func(from, to int) string {
					return fmt.Sprintf("db.%s.deleteMany({_id: {$gte: %d, $lt: %d}})", name, from, to)
				}
			} else {
				var rows []string
				for i := range n {
					rows = append(rows, fmt.Sprintf("(%d, 'old')", i*10))
				}
				ref = e.table(t, s, name, "id INT NOT NULL, v VARCHAR(10)", "id", rows)
			}
			q.ObjRef = ref
			seen, gone := map[string]bool{}, map[string]bool{}
			res := readPage(t, s, q)
			for page := 1; ; page++ {
				for _, r := range rowText(res) {
					if seen[r] {
						t.Fatalf("page %d: row %s was on an earlier page", page, r)
					}
					seen[r] = true
				}
				last := page * 7000
				if page > 1 && !res.Walked.More {
					break
				}
				runAll(t, s, add(last-6995), add(last-15), add(last+25), del(last-6990, last-6500), del(last+3000, last+3100))
				for id := last + 3000; id < last+3100; id += 10 {
					gone[fmt.Sprintf("%d|old", id)] = true
				}
				q.At, q.Offset = res.Beside(false), page*700
				res = readPage(t, s, q)
			}
			for i := range n {
				if r := fmt.Sprintf("%d|old", i*10); !seen[r] && !gone[r] {
					t.Fatalf("row %s was there all the time and on no page", r)
				}
			}
			// the same page again after rows were added before it
			q.At, q.Offset = res.Beside(true), q.Offset-700
			was := readPage(t, s, q)
			runAll(t, s, add(-5), add(-6), del(5000, 5200))
			if again := readPage(t, s, q); !slices.Equal(rowText(again), rowText(was)) {
				t.Fatal("the page is another one after a change before it")
			}
			// back to the start: more rows are there than were counted, and none is left out
			for was.Walked.Offset > 0 {
				first := rowText(was)[0]
				q.At, q.Offset = was.Beside(true), max(0, was.Walked.Offset-700)
				if was = readPage(t, s, q); slices.Contains(rowText(was), first) && was.Walked.Offset > 0 {
					t.Fatalf("row %s is on two pages", first)
				}
			}
			if first := rowText(was)[0]; !strings.HasPrefix(first, "-6|") {
				t.Fatalf("the first page begins with %s", first)
			}
		})
	}
}

// Keys that a walk would lose rows with keep OFFSET: MySQL compares an ENUM as text and sorts it by its number, a key of
// SQLite may hold NULL.
func TestPagesOfOtherKeysKeepOffset(t *testing.T) {
	for _, e := range keyPageEngines(t) {
		cols := map[string]string{"sqlite": "k TEXT", "mysql": "k ENUM('b', 'a', 'c')", "mariadb": "k ENUM('b', 'a', 'c')", "postgresql": "k float8", "duckdb": "k DOUBLE"}[e.name]
		if cols == "" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			s := e.open(t)
			if e.name == "sqlite" { // these two are NOT NULL without saying so
				for _, def := range []string{"k INTEGER PRIMARY KEY", "k TEXT PRIMARY KEY"} {
					runAll(t, s, "DROP TABLE IF EXISTS qa_page_key_other", "CREATE TABLE qa_page_key_other ("+def+") "+map[bool]string{true: "WITHOUT ROWID"}[strings.Contains(def, "TEXT")], "INSERT INTO qa_page_key_other VALUES (1), (2), (3)")
					if readPage(t, s, db.RowQuery{ObjRef: e.ref(s, "qa_page_key_other"), Limit: 2}).Beside(false) == nil {
						t.Errorf("%s: no key for the next page", def)
					}
				}
			}
			rows := []string{"('a')", "('b')", "('c')"}
			if cols == "k float8" || cols == "k DOUBLE" {
				rows = []string{"(1.5)", "(2.5)", "(3.5)"}
			}
			if e.name == "postgresql" { // the rows of a table that inherits can have the keys of its parent's
				runAll(t, s, "DROP TABLE IF EXISTS qa_page_key_child")
				ref := e.table(t, s, "qa_page_key_parent", "k int", "k", []string{"(1)", "(2)", "(3)"})
				runAll(t, s, "CREATE TABLE qa_page_key_child (PRIMARY KEY (k)) INHERITS (qa_page_key_parent)", "INSERT INTO qa_page_key_child VALUES (1), (2), (3)")
				t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE qa_page_key_child", 0) })
				if k := readPage(t, s, db.RowQuery{ObjRef: ref, Limit: 3}).Beside(false); k != nil {
					t.Errorf("the next page of a table with children by %s", k.Text())
				}
			}
			ref := e.table(t, s, "qa_page_key_other", cols, "k", rows)
			if k := readPage(t, s, db.RowQuery{ObjRef: ref, Limit: 2}).Beside(false); k != nil {
				t.Errorf("%s: the next page by %s", cols, k.Text())
			}
		})
	}
}
