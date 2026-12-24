package cockroach

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/importer"
)

// #797: a value for a column of a domain or a composite type is sent as the server can read it, and the domain still checks it.
func TestIntegrationDomainAndCompositeValues(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	n := tempName()
	sc := `"` + n + ` S"`
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, strings.ReplaceAll(q, "$S", sc), 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP SCHEMA IF EXISTS "+sc+" CASCADE", 0) })
	for _, q := range []string{
		"CREATE SCHEMA $S", "CREATE DOMAIN $S.email AS text CHECK (VALUE LIKE '%@%')", "CREATE DOMAIN $S.pos AS int CHECK (VALUE > 0)", "CREATE DOMAIN $S.short AS varchar(3)",
		"CREATE DOMAIN $S.day AS timestamptz", "CREATE DOMAIN $S.doc AS jsonb", "CREATE DOMAIN $S.raw AS bytea", "CREATE DOMAIN $S.flag AS bool", "CREATE DOMAIN $S.cost AS numeric(6,2) CHECK (VALUE >= 0)",
		"CREATE TYPE $S.color AS ENUM ('red', 'green')", "CREATE DOMAIN $S.warm AS $S.color CHECK (VALUE <> 'green')", `CREATE TYPE $S."P t" AS (x int, y text)`,
		`CREATE TABLE $S.t (mail $S.email PRIMARY KEY, name text, pos $S.pos, short $S.short, day $S.day, doc $S.doc, raw $S.raw, flag $S.flag, money $S.cost, warm $S.warm, pt $S."P t", mails $S.email[], pts $S."P t"[], ints int[], words tsvector)`,
		"CREATE TABLE $S.t2 (LIKE $S.t INCLUDING ALL)",
	} {
		run(q)
	}
	ref := db.ObjRef{Schema: n + " S", Name: "t", Kind: db.KindTable}
	apply := func(c db.Change) error {
		c.ObjRef = ref
		st, err := s.Plan([]db.Change{c})
		if err != nil {
			t.Fatal(err)
		}
		return s.Apply(ctx, st)
	}
	key := func(mail string) []db.KeyVal { return []db.KeyVal{{Col: "mail", Val: mail}} }
	row := []db.KeyVal{{Col: "mail", Val: "a@b"}, {Col: "name", Val: "ann"}, {Col: "pos", Val: "5"}, {Col: "short", Val: "abc"}, {Col: "day", Val: "2024-01-02 03:04:05+00"}, {Col: "doc", Val: `{"a": 1}`}, {Col: "raw", Val: `\x0102`},
		{Col: "flag", Val: "true"}, {Col: "money", Val: "12.50"}, {Col: "warm", Val: "red"}, {Col: "pt", Val: "(1,a)"}, {Col: "mails", Val: "{a@b,c@d}"}, {Col: "pts", Val: `{"(1,a)"}`}, {Col: "ints", Val: "{1,2}"}, {Col: "words", Val: "'a' 'b'"}}
	if err := apply(db.Change{Kind: db.Insert, Set: row}); err != nil {
		t.Fatal(err)
	}
	if err := apply(db.Change{Kind: db.Insert, Set: []db.KeyVal{{Col: "mail", Val: "z@z"}, {Col: "pos", Val: 7}, {Col: "pt", Val: db.Null}, {Col: "day", Val: db.Expr("now()")}, {Col: "doc", Val: db.Default}}}); err != nil {
		t.Fatal(err)
	}
	shown := map[string]string{}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range res.Columns {
		shown[c.Name] = db.FormatValue(res.Rows[0][i])
	}
	for _, kv := range row { // saved with its own text, the row found by its domain key, and found by what it shows
		if err := apply(db.Change{Kind: db.Update, Key: key("a@b"), Set: []db.KeyVal{{Col: kv.Col, Val: kv.Val}}}); err != nil {
			t.Errorf("%s: %v", kv.Col, err)
		}
		for op, want := range map[string]int64{"=": 1, "IN": 1, "<>": -1, "NOT IN": -1} {
			v := shown[kv.Col]
			if strings.HasSuffix(op, "IN") {
				v = db.ListItem(v)
			}
			q := db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: kv.Col, Op: op, Value: v, Enabled: true}}}}
			got, err := s.Count(ctx, q, false)
			if err != nil || want >= 0 && got.N != want {
				t.Errorf("%s %s %s: %d %v", kv.Col, op, v, got.N, err)
			}
		}
	}
	for _, c := range []struct {
		col, op, value string
		want           int64
	}{{"pos", "BETWEEN", "6 AND 8", 1}, {"pos", ">", "4", 2}, {"mail", "<", "b", 1}, {"mail", "IN", "a@b, z@z", 2}, {"ints", "IN", "'{3}', '{1,2}'", 1}, {"ints", "NOT IN", "'{3}', '{1,2}'", 0}, {"mail", "NOT IN", "a@b", 1}, {"mail", "Contains", "z", 1}, {db.AnyColumn, "=", "a@b", 1}} {
		got, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.value, Enabled: true}}}}, false)
		if err != nil || got.N != c.want {
			t.Errorf("%s %s %s: %d, want %d; %v", c.col, c.op, c.value, got.N, c.want, err)
		}
	}
	all := func(table string) string {
		return fmt.Sprint(run("SELECT mail::text, name, pos::text, short::text, day::text, doc::text, raw::text, flag::text, money::text, warm::text, pt::text, mails::text, pts::text, ints::text, words::text FROM $S." + table + " ORDER BY 1").Rows)
	}
	if err := apply(db.Change{Kind: db.Update, Key: key("z@z"), Set: []db.KeyVal{{Col: "short", Val: db.Empty}}}); err != nil {
		t.Error(err)
	}
	if err := apply(db.Change{Kind: db.Update, Key: []db.KeyVal{{Col: "mail", Val: "z@z"}, {Col: "short", Val: ""}, {Col: "pt", Val: db.Null}}, Set: []db.KeyVal{{Col: "short", Val: db.Null}}}); err != nil {
		t.Error(err)
	}
	before := all("t")
	for _, kv := range []db.KeyVal{{Col: "mail", Val: "nomail"}, {Col: "pos", Val: "0"}, {Col: "short", Val: "abcd"}, {Col: "money", Val: "-1"}, {Col: "warm", Val: "green"}, {Col: "mails", Val: "{nomail}"}} {
		if err := apply(db.Change{Kind: db.Update, Key: key("a@b"), Set: []db.KeyVal{kv}}); err == nil {
			t.Errorf("%s: %v was stored", kv.Col, kv.Val)
		}
		set := []db.KeyVal{{Col: "mail", Val: "n@n"}, kv}
		if kv.Col == "mail" {
			set = set[1:]
		}
		if err := apply(db.Change{Kind: db.Insert, Set: set}); err == nil {
			t.Errorf("%s: %v was inserted", kv.Col, kv.Val)
		}
	}
	if after := all("t"); after != before {
		t.Errorf("before %s\nafter %s", before, after)
	}
	var csv bytes.Buffer
	csv.WriteString("mail,name,pos,short,day,doc,raw,flag,money,warm,pt,mails,pts,ints,words\n")
	res, _ = s.Rows(ctx, db.RowQuery{ObjRef: ref})
	for _, r := range res.Rows {
		for i, v := range r {
			if i > 0 {
				csv.WriteString(",")
			}
			if v != nil {
				csv.WriteString(`"` + strings.ReplaceAll(db.FormatValue(v), `"`, `""`) + `"`)
			}
		}
		csv.WriteString("\n")
	}
	to := ref
	to.Name = "t2"
	if err := importer.Run(ctx, s, strings.NewReader(csv.String()), importer.Options{Source: "csv", Header: true, EmptyIsNull: true, OnConflict: "update", Driver: config.Cockroach, Table: to}, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.ReplaceAll(all("t2"), " <nil>", ""); got != strings.ReplaceAll(before, " <nil>", "") {
		t.Errorf("imported %s\nwant %s", got, before)
	}
	whole := []db.KeyVal{} // as for a table without a key
	for _, kv := range row {
		whole = append(whole, db.KeyVal{Col: kv.Col, Val: shown[kv.Col]})
	}
	if err := apply(db.Change{Kind: db.Update, Key: whole, Set: []db.KeyVal{{Col: "pt", Val: "(9,z)"}}}); err != nil {
		t.Error(err)
	}
	if err := apply(db.Change{Kind: db.Delete, Key: key("a@b")}); err != nil {
		t.Error(err)
	}
	if r := run("SELECT count(*) FROM $S.t"); r.Rows[0][0] != int64(1) {
		t.Errorf("rows %v", r.Rows)
	}
}
