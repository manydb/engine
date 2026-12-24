package importer

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

// TestJSONColumnRoundTrip: every kind of JSON value in a JSON column comes back from a file as it was, not only as an equal text.
func TestJSONColumnRoundTrip(t *testing.T) {
	docs := []string{`"abc"`, `"123"`, `"true"`, `"null"`, `""`, `"it's \\ \"q\" é <b>&\n"`, `"{\"a\":1}"`, `"[1,2]"`, `"\\x00ff"`, `"-5"`, `"=1+1"`,
		`7`, `-0.25`, `12345678901234567`, `true`, `false`, `{"b":"<1>&","a":"2","n":[1,"1",null,true]}`, `[]`, `{}`, `["x"]`}
	each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
		types := map[string][]string{"sqlite": {"JSON"}, "postgres": {"json", "jsonb"}, "mysql": {"JSON"}, "mariadb": {"JSON"}, "duckdb": {"JSON"}}[c.name]
		if types == nil {
			t.Skip("no JSON column, or one for objects only")
		}
		d, _ := db.DialectFor(s.Caps().Dialect)
		for _, typ := range types {
			ddl := on("CREATE TABLE T (id int PRIMARY KEY, v " + typ + ", txt varchar(99))")
			query(t, s, on("DROP TABLE T "))
			query(t, s, ddl)
			for i, v := range docs {
				query(t, s, on("INSERT INTO T ")+fmt.Sprintf(" VALUES (%d, %s, %s)", i, d.Literal(v), d.Literal(v)))
			}
			query(t, s, on("INSERT INTO T ")+" VALUES (99, NULL, NULL)")
			check := map[string]string{"sqlite": "SELECT id, typeof(v), v, txt FROM T ORDER BY id", "mysql": "SELECT id, JSON_TYPE(v), CAST(v AS CHAR), txt FROM T ORDER BY id",
				"postgres": "SELECT id, " + typ + "_typeof(v), v::text, txt FROM T ORDER BY id"}[c.name]
			if check == "" {
				check = "SELECT id, JSON_TYPE(v), v, txt FROM T ORDER BY id"
			}
			before := content(t, s, ref, on(check))
			for _, f := range []string{"csv", "json"} {
				var b bytes.Buffer
				comma := config.CSV{Delimiter: ";", Decimal: ",", NullAs: `\N`}
				if err := export.Table(context.Background(), s, ref, db.FilterSet{}, export.Options{Format: export.Format(f), CSV: comma, Dialect: s.Caps().Dialect}, &b, nil); err != nil {
					t.Fatal(err)
				}
				query(t, s, on("DROP TABLE T "))
				query(t, s, ddl)
				if err := Run(context.Background(), s, bytes.NewReader(b.Bytes()), Options{Source: Source(f), CSV: comma, Header: true, Table: ref, Driver: driver}, nil); err != nil {
					t.Errorf("%s from %s: %v\n%s", typ, f, err, b.String())
					break
				}
				was, is := strings.Split(before, "\n"), strings.Split(content(t, s, ref, on(check)), "\n")
				for i := range was {
					if was[i] != is[i] {
						t.Errorf("%s from %s:\n%s\nwas\n%s", typ, f, is[i], was[i])
					}
				}
			}
		}
	})
}

// TestJSONFileValues: each value of a JSON file as a JSON column, MariaDB's JSON (text to its server) and a text column get it.
func TestJSONFileValues(t *testing.T) {
	const in = `[{"a": "12", "b": "abc", "c": "{\"k\":1}", "d": true, "e": 1.50, "f": {"z": "<1>", "a": [1, null]}, "g": null, "h": "", "i": "NIL"}]`
	for _, c := range []struct {
		typ  string
		text bool
		want []any
	}{
		{"jsonb", false, []any{`"12"`, `"abc"`, `"{\"k\":1}"`, "true", "1.50", `{"z":"<1>","a":[1,null]}`, db.Null, `""`, db.Null}},
		{"json", true, []any{"12", `"abc"`, `{"k":1}`, "true", "1.50", `{"z":"<1>","a":[1,null]}`, db.Null, `""`, db.Null}},
		{"varchar(99)", false, []any{"12", "abc", `{"k":1}`, "true", "1.50", `{"z":"<1>","a":[1,null]}`, db.Null, "", db.Null}},
		{"json[]", false, []any{"12", "abc", `{"k":1}`, true, "1.50", `{"z":"<1>","a":[1,null]}`, db.Null, "", db.Null}},
	} {
		f := &typed{fake: fake{dialect: "postgres"}}
		for _, n := range strings.Split("abcdefghi", "") {
			f.cols = append(f.cols, db.Column{Name: n, Type: c.typ, JSONText: c.text})
		}
		if err := Run(context.Background(), f, strings.NewReader(in), Options{Source: "json", Table: tbl, NullAs: "NIL"}, nil); err != nil {
			t.Fatal(err)
		}
		for i, kv := range f.plans[0][0].Set {
			if kv.Val != c.want[i] {
				t.Errorf("%s, column %s: %#v, want %#v", c.typ, kv.Col, kv.Val, c.want[i])
			}
		}
	}
}
