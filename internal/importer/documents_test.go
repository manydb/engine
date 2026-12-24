package importer

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
)

func TestDocumentsKeepTheirKeysAndValues(t *testing.T) {
	in := `[{"_id":{"$oid":"507f1f77bcf86cd799439011"},"zip":"0150","n":5,"z":{"b":1,"a":"x"}}, {"_id":2,"only":null,"skip":1}]`
	f := &fake{dialect: "mongo"}
	if err := Run(context.Background(), f, strings.NewReader(in), Options{Source: "json", Table: tbl, Mapping: map[string]string{"zip": "code", "skip": ""}}, nil); err != nil {
		t.Fatal(err)
	}
	if want := [][]db.KeyVal{{{Col: "_id", Val: db.JSONValue(`{"$oid":"507f1f77bcf86cd799439011"}`)}, {Col: "code", Val: db.JSONValue(`"0150"`)}, {Col: "n", Val: db.JSONValue("5")}, {Col: "z", Val: db.JSONValue(`{"b":1,"a":"x"}`)}},
		{{Col: "_id", Val: db.JSONValue("2")}, {Col: "only", Val: db.Null}}}; len(f.plans) != 1 || !reflect.DeepEqual([][]db.KeyVal{f.plans[0][0].Set, f.plans[0][1].Set}, want) {
		t.Errorf("planned %+v", f.plans)
	}
	cols, rows, err := Preview(strings.NewReader(in), Options{Source: "json", Documents: true}, 9)
	if err != nil || strings.Join(cols, ",") != "_id,zip,n,z,only,skip" || rows[0][1] != "0150" || rows[0][4] != "NULL" || rows[1][1] != "NULL" || rows[0][3] != `{"b":1,"a":"x"}` {
		t.Errorf("preview %v %v %v", cols, rows, err)
	}
	f = &fake{dialect: "mongo"} // one object per line, and an empty file
	if err := Run(context.Background(), f, strings.NewReader("{\"a\":1}\n{\"b\":2}\n"), Options{Source: "json", Table: tbl}, nil); err != nil || len(f.plans[0]) != 2 {
		t.Errorf("lines: %v %v", f.plans, err)
	}
	for _, empty := range []string{"", "[]", "[\n]\n"} {
		if err := Run(context.Background(), &fake{dialect: "mongo"}, strings.NewReader(empty), Options{Source: "json", Table: tbl}, nil); err != errEmpty {
			t.Errorf("empty file %q: %v", empty, err)
		}
		if _, _, err := Preview(strings.NewReader(empty), Options{Source: "json", Documents: true}, 9); err != errEmpty {
			t.Errorf("preview of an empty file %q: %v", empty, err)
		}
	}
	for _, d := range []string{"mongo", "postgres"} {
		for _, cut := range []string{`[{"a":1},`, `[{"a":1}`} {
			if err := Run(context.Background(), &fake{dialect: d}, strings.NewReader(cut), Options{Source: "json", Table: tbl}, nil); err == nil {
				t.Errorf("%s: a cut file was imported without an error", d)
			}
		}
	}
}

func TestDocumentMappingEdges(t *testing.T) {
	run := func(dialect, in string, o Options) (*fake, int64, error) {
		f := &fake{dialect: dialect}
		var last Progress
		if o.Source = "json"; o.Table.Name == "" {
			o.Table = tbl
		}
		err := Run(context.Background(), f, strings.NewReader(in), o, func(p Progress) { last = p })
		return f, last.Rows, err
	}
	// every field skipped: refused, as on the other engines, not one empty document per object
	if f, _, err := run("mongo", `[{"a":1},{"a":2}]`, Options{Mapping: map[string]string{"a": ""}}); err != errNoColumns || len(f.applied) != 0 {
		t.Errorf("all skipped: %v, applied %v", err, f.applied)
	}
	// an object left without a field is left out; an empty document of the file is one
	if f, n, err := run("mongo", `[{"a":1},{"b":2},{}]`, Options{Mapping: map[string]string{"a": ""}}); err != nil || n != 2 || len(f.plans[0][1].Set) != 0 {
		t.Errorf("one skipped: %d rows, %v, %+v", n, err, f.plans)
	}
	if f, n, err := run("mongo", `[{"a":1}]`, Options{CreateTable: true}); err != nil || n != 1 || len(f.tables) != 0 {
		t.Errorf("create on MongoDB: %d rows, %v, tables %v", n, err, f.tables)
	}
	if f, _, err := run("mongo", `[{"a":1}]`, Options{CreateTable: true, Table: db.ObjRef{Name: "taken"}}); err == nil || !strings.Contains(err.Error(), "already exists") || len(f.applied) != 0 {
		t.Errorf("create of a collection that exists: %v", err)
	}
	if f, _, err := run("partiql", `[{"a":1}]`, Options{CreateTable: true}); err == nil || !strings.Contains(err.Error(), "create it first") || len(f.applied) != 0 {
		t.Errorf("create on DynamoDB: %v", err)
	}
	for _, src := range []Source{"json", "csv"} {
		f := &fake{dialect: "elasticsearch"}
		if err := Run(context.Background(), f, strings.NewReader(`{"a":1}`), Options{Source: src, Table: tbl, CreateTable: true}, nil); err == nil || !strings.Contains(err.Error(), "create it first") || len(f.applied) != 0 {
			t.Errorf("create on Elasticsearch from %s: %v", src, err)
		}
	}
	if f, n, err := run("elasticsearch", `[{"a":[1]},{"b":{"c":"0150"}}]`, Options{}); err != nil || n != 2 || !reflect.DeepEqual(f.plans[0][1].Set, []db.KeyVal{{Col: "b", Val: db.JSONValue(`{"c":"0150"}`)}}) {
		t.Errorf("documents of Elasticsearch: %d rows, %v, %+v", n, err, f.plans)
	}
	if !KeepsFields("elasticsearch", "json") || KeepsFields("elasticsearch", "csv") || !KeepsFields("mongo", "csv") || KeepsFields("postgres", "json") {
		t.Error("KeepsFields")
	}
}

func (f *fake) Objects(context.Context, string) ([]db.Object, error) {
	return []db.Object{{ObjRef: db.ObjRef{Name: "taken", Kind: db.KindTable}}}, nil
}

// DynamoDB takes at most 4 MB in one transaction, whatever the number of items.
func TestDynamoBatchesStayBelow4MB(t *testing.T) {
	const n = 100
	big := strings.Repeat("x", 90<<10)
	for source, in := range map[string]string{"json": strings.Repeat(`{"a":"`+big+`"}`+"\n", n), "csv": "a\n" + strings.Repeat(big+"\n", n)} {
		f := &fake{dialect: "partiql"}
		if err := Run(context.Background(), f, strings.NewReader(in), Options{Source: Source(source), Table: tbl, Header: true}, nil); err != nil {
			t.Fatal(source, err)
		}
		rows := 0
		for _, p := range f.plans {
			if rows += len(p); len(p)*len(big) > 4<<20 {
				t.Errorf("%s: %d items of 90 KB in one batch", source, len(p))
			}
		}
		if rows != n {
			t.Errorf("%s: %d of %d items", source, rows, n)
		}
	}
}

// Nothing between the commas is a field the document does not have, which is what the CSV export writes for one.
func TestEmptyCSVFieldIsLeftOutOfADocument(t *testing.T) {
	const in = "id,g,name\nu1,G,Ann\nu2,,Bob\nu3,NIL,\n"
	run := func(dialect string, o Options) []db.Change {
		t.Helper()
		f := &fake{dialect: dialect}
		o.Source, o.Header, o.Table = "csv", true, tbl
		if err := Run(context.Background(), f, strings.NewReader(in), o, nil); err != nil {
			t.Fatal(dialect, err)
		}
		return f.plans[0]
	}
	kv := func(col string, v any) db.KeyVal { return db.KeyVal{Col: col, Val: v} }
	for _, d := range []string{"partiql", "mongo", "elasticsearch"} {
		p := run(d, Options{NullAs: "NIL"})
		if !reflect.DeepEqual(p[1].Set, []db.KeyVal{kv("id", "u2"), kv("name", "Bob")}) || !reflect.DeepEqual(p[2].Set, []db.KeyVal{kv("id", "u3"), kv("g", db.Null)}) {
			t.Errorf("%s: %+v", d, p)
		}
		if p = run(d, Options{EmptyIsNull: true}); !reflect.DeepEqual(p[1].Set, []db.KeyVal{kv("id", "u2"), kv("g", db.Null), kv("name", "Bob")}) {
			t.Errorf("%s, empty is NULL: %+v", d, p[1].Set)
		}
	}
	if p := run("postgres", Options{}); !reflect.DeepEqual(p[1].Set, []db.KeyVal{kv("id", "u2"), kv("g", ""), kv("name", "Bob")}) {
		t.Errorf("postgres: %+v", p[1].Set)
	}
}

func parquetFile(t *testing.T, cols []string, rows ...[]any) string {
	t.Helper()
	res := &db.Result{Rows: rows}
	for _, c := range cols {
		res.Columns = append(res.Columns, db.ResultColumn{Name: c})
	}
	var b strings.Builder
	if err := export.Write(&b, res, export.Options{Format: "parquet"}); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The Parquet export writes NULL for a field the document does not have. An empty text is one there, not a missing field.
func TestNullInAParquetFileIsLeftOutOfADocument(t *testing.T) {
	in := parquetFile(t, []string{"id", "g", "age"}, []any{"u1", "G", int64(5)}, []any{"u2", nil, nil}, []any{"u3", "", int64(0)}, []any{"u4", "NIL", nil})
	run := func(dialect string, o Options) []db.Change {
		t.Helper()
		f := &fake{dialect: dialect}
		o.Source, o.Table = "parquet", tbl
		if err := Run(context.Background(), f, strings.NewReader(in), o, nil); err != nil {
			t.Fatal(dialect, err)
		}
		return f.plans[0]
	}
	kv := func(col string, v any) db.KeyVal { return db.KeyVal{Col: col, Val: v} }
	for _, d := range []string{"partiql", "mongo", "elasticsearch"} {
		text, zero := func(s string) any { return db.JSONValue(`"` + s + `"`) }, any(int64(0)) // the file has types
		if d == "elasticsearch" {                                                              // where the mapping decides
			text, zero = func(s string) any { return s }, "0"
		}
		p := run(d, Options{NullAs: "NIL"})
		if !reflect.DeepEqual(p[1].Set, []db.KeyVal{kv("id", text("u2"))}) || !reflect.DeepEqual(p[2].Set, []db.KeyVal{kv("id", text("u3")), kv("g", text("")), kv("age", zero)}) || !reflect.DeepEqual(p[3].Set, []db.KeyVal{kv("id", text("u4")), kv("g", db.Null)}) {
			t.Errorf("%s: %+v", d, p)
		}
		if p = run(d, Options{EmptyIsNull: true}); !reflect.DeepEqual(p[1].Set, []db.KeyVal{kv("id", text("u2")), kv("g", db.Null), kv("age", db.Null)}) || !reflect.DeepEqual(p[2].Set[1], kv("g", db.Null)) {
			t.Errorf("%s, empty is NULL: %+v", d, p)
		}
	}
	if p := run("postgres", Options{}); !reflect.DeepEqual(p[1].Set, []db.KeyVal{kv("id", "u2"), kv("g", db.Null), kv("age", db.Null)}) {
		t.Errorf("postgres: %+v", p[1].Set)
	}
}

// picky refuses a row whose id is bad, as DynamoDB's planner does with one that has no key.
type picky struct{ *fake }

func (p picky) Plan(ch []db.Change) ([]db.Statement, error) {
	for _, c := range ch {
		if len(c.Set) == 0 || c.Set[0].Col != "id" {
			return nil, errors.New("needs an id")
		}
	}
	return p.fake.Plan(ch)
}

func TestRefusedDocumentIsNamed(t *testing.T) {
	for _, e := range []struct {
		source Source
		in     string
		want   string
	}{
		{"csv", "id,v\n1,\"two\nlines\"\n2,b\n3,c\n,d\n5,e\n", "line 6: needs an id (processed 2 rows; rows before the failure were committed)"},
		{"csv", "id,v\n1,a\n,d\n", "line 3: needs an id"},
		{"json", `[{"id":1},{"id":2},{"id":3},{"v":4}]`, "row 4: needs an id (processed 2 rows; rows before the failure were committed)"},
		{"parquet", parquetFile(t, []string{"id", "v"}, []any{"1", "a"}, []any{"2", "b"}, []any{"3", "c"}, []any{nil, "d"}), "row 4: needs an id (processed 2 rows; rows before the failure were committed)"},
	} {
		f := &fake{dialect: "partiql"}
		err := Run(context.Background(), picky{f}, strings.NewReader(e.in), Options{Source: e.source, Header: true, Table: tbl, Batch: 2}, nil)
		if err == nil || err.Error() != e.want {
			t.Errorf("%s: %v, want %s", e.source, err, e.want)
		}
	}
}
