package postgres

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestCrdbVersion(t *testing.T) {
	for in, want := range map[string]string{
		"CockroachDB CCL v25.4.1 (aarch64-unknown-linux-gnu, built 2025/11/01, go1.23.12)": "CockroachDB v25.4.1",
		"CockroachDB OSS v23.1.0 (x86_64)":                                                 "CockroachDB v23.1.0",
		"Something else (x)":                                                               "Something else",
	} {
		if got := crdbVersion(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestCrdbNeedsRebuild(t *testing.T) {
	old := &db.TableDef{Columns: []db.Column{{Name: "a", Type: "bigint"}, {Name: "b", Type: "text"}, {Name: "c", Type: "text"}}}
	col := func(name, orig, typ string) db.Column { return db.Column{Name: name, OrigName: orig, Type: typ} }
	for _, c := range []struct {
		cols []db.Column
		want bool
	}{
		{[]db.Column{col("a", "a", "bigint"), col("b", "b", "text"), col("c", "c", "text")}, false},
		{[]db.Column{col("a", "a", "bigint"), col("bb", "b", "TEXT"), col("d", "", "int")}, false}, // rename, drop, add at the end
		{[]db.Column{col("a", "a", "bigint"), col("c", "c", "text"), col("b", "b", "text")}, true}, // moved
		{[]db.Column{col("a", "a", "bigint"), col("b", "b", "varchar(4)")}, true},                  // type change
		{[]db.Column{col("a", "a", "bigint"), col("d", "", "int"), col("b", "b", "text")}, false},  // added in the middle
	} {
		if got := crdbNeedsRebuild(old, &db.TableDef{Columns: c.cols}); got != c.want {
			t.Errorf("%+v: %v", c.cols, got)
		}
	}
	if crdbNeedsRebuild(old, &db.TableDef{Exact: true, Columns: []db.Column{col("c", "c", "text"), col("a", "a", "bigint")}}) {
		t.Error("a schema diff does not compare the order")
	}
}

// A new column that stands before another one in the draft goes to the end, and the preview says so.
func TestCrdbNewColumnPlace(t *testing.T) {
	a, b := db.Column{Name: "a", OrigName: "a", Type: "INT8"}, db.Column{Name: "b", OrigName: "b", Type: "INT8", Nullable: true}
	for _, notNull := range []bool{true, false} { // with a drop and NOT NULL the change is made in steps
		d := db.Column{Name: "d", Type: "INT8", Nullable: !notNull, Default: "1", HasDef: true}
		for _, middle := range []bool{true, false} {
			old, nw := &db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{a, b, {Name: "c", OrigName: "c", Type: "INT8"}}}, &db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{a, b, d}}
			if middle {
				nw.Columns = []db.Column{a, d, b}
			}
			plan, err := (&session{crdb: true}).crdbPlanAlter(old, nw, nil, constraint{})
			if err != nil {
				t.Fatal(err)
			}
			said := false
			for _, st := range plan {
				if strings.Contains(st.Text, "CREATE TABLE") {
					t.Errorf("rebuilt: %s", st.Text)
				}
				if strings.Contains(st.Text, "ADD COLUMN") {
					said = strings.Contains(st.Shown(), "at the end of the table")
					if (st.Undo != "") != strings.HasSuffix(st.Display, crdbBefore) {
						t.Errorf("the mark of a step is lost: %+v", st)
					}
				}
			}
			if said != middle {
				t.Errorf("middle %v: %+v", middle, plan)
			}
		}
	}
}

func TestCrdbSplitLock(t *testing.T) {
	st := func(s string) db.Statement { return db.Statement{Text: s} }
	in := []db.Statement{st(`ALTER TABLE "public"."t" SET (schema_locked = false)`), st(`ALTER TABLE c SET (schema_locked = false)`),
		st("CREATE TABLE x (a int)"), st("DROP TABLE y"),
		st(`ALTER TABLE "public"."t2" SET (schema_locked = true)`), st(`ALTER TABLE c SET (schema_locked = true)`),
		{Text: "CREATE TRIGGER z", Display: "CREATE TRIGGER z" + crdbAfterCommit}}
	un, lk, _, body, post := crdbSplitLock(in)
	if !slices.Equal(un, []string{`"public"."t"`, "c"}) || len(lk) != 2 || lk[0] != in[4].Text || len(body) != 2 || len(post) != 1 {
		t.Errorf("%v %v %v %v", un, lk, body, post)
	}
	step := db.Statement{Text: "x", Display: "x" + crdbBefore, Undo: "y"}
	if un, lk, steps, body, post := crdbSplitLock([]db.Statement{crdbLock("s", "t", false), step, step, st("z"), crdbLock("s", "t", true)}); len(un) != 1 || len(lk) != 1 || len(steps) != 2 || len(body) != 1 || len(post) != 0 {
		t.Errorf("steps before the transaction: %q %q %v %v %v", un, lk, steps, body, post)
	}
	if un, lk, _, body, _ := crdbSplitLock(in[2:4]); un != nil || lk != nil || len(body) != 2 {
		t.Error("a batch without locks is left alone")
	}
	if un, lk, _, _, _ := crdbSplitLock([]db.Statement{st("CREATE TABLE n (LIKE o)"), in[4]}); un != nil || len(lk) != 1 {
		t.Error("a trailing lock alone is a new table")
	}
}

func TestCrdbParts(t *testing.T) {
	st := func(s string) db.Statement { return db.Statement{Text: s} }
	after, step := db.Statement{Text: "p", Display: "p" + crdbAfterCommit}, db.Statement{Text: "p", Display: "p" + crdbBefore, Undo: "u"}
	off, on := func(n string) db.Statement { return crdbLock("s", n, false) }, func(n string) db.Statement { return crdbLock("s", n, true) }
	for _, c := range []struct {
		in   []db.Statement
		want []int
	}{
		{[]db.Statement{st("a"), st("b")}, []int{2}},
		{[]db.Statement{st("CREATE TABLE n (LIKE o)"), on("n")}, []int{2}},
		{[]db.Statement{off("a"), off("b"), step, st("x"), on("a"), on("b"), after}, []int{7}},
		{[]db.Statement{off("a"), st("x"), on("a"), off("b"), st("x"), on("b")}, []int{3, 3}},
		{[]db.Statement{st("c"), st("d"), off("a"), off("b"), step, on("a"), on("b"), after, off("b"), st("x"), on("b"), st("e")}, []int{2, 6, 3, 1}},
	} {
		var got []int
		for _, p := range crdbParts(c.in) {
			got = append(got, len(p))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%v: %v, want %v", c.in, got, c.want)
		}
	}
}

func TestCrdbColumnLines(t *testing.T) {
	got := crdbColumnLines("CREATE TABLE public.t (\n\tid INT8 NOT NULL GENERATED BY DEFAULT AS IDENTITY (START 100 INCREMENT 10),\n\t\"a\"\"b c\" GEOGRAPHY(POINT,4326)[] NULL,\n\te \"O s\".\"NULL t\" NOT VISIBLE NOT NULL DEFAULT 'x':::s.t,\n\tCONSTRAINT t_pkey PRIMARY KEY (id ASC),\n\tINDEX i (id ASC)\n);")
	want := map[string]string{"id": "INT8", `a"b c`: "GEOGRAPHY(POINT,4326)[]", "e": `"O s"."NULL t"`}
	if len(got) != len(want) {
		t.Errorf("%q", got)
	}
	for name, typ := range want {
		if m := crdbTypeRe.FindStringSubmatch(got[name]); m == nil || m[1] != typ {
			t.Errorf("%s: %q", name, m)
		}
	}
	if m := crdbIdentityRe.FindStringSubmatch(got["id"]); m == nil || m[1] != " (START 100 INCREMENT 10)" {
		t.Errorf("options %q", m)
	}
}

func TestCrdbTookBack(t *testing.T) {
	add := []db.Statement{stmt(`ALTER TABLE "s"."t t" ADD COLUMN "a" int DEFAULT 1`), stmt(`ALTER TABLE "s"."t t" ALTER COLUMN "b" SET NOT NULL`), stmt(`CREATE UNIQUE INDEX "i" ON "s"."t t" ("a")`), stmt(`ALTER TABLE "s"."t t" ADD CONSTRAINT "f" FOREIGN KEY ("a") REFERENCES "s"."p" ("id")`)}
	s := &session{crdb: true}
	for _, c := range []struct {
		more    []db.Statement
		partial bool
	}{{nil, false}, {[]db.Statement{stmt(`ALTER TABLE "s"."t t" DROP COLUMN "c"`)}, true}, {[]db.Statement{stmt(`ALTER TABLE "s"."t t" RENAME TO "x"`)}, true}} {
		stmts := append(add[:len(add):len(add)], c.more...)
		if got := db.MayBePartial(s, stmts, crdbTookBack(stmts, errors.New("x"))); got != c.partial {
			t.Errorf("%v: %v", c.more, got)
		}
	}
}

func TestCrdbTouchedAndTriggerRename(t *testing.T) {
	body := []db.Statement{{Text: "ALTER TABLE child RENAME CONSTRAINT f TO g"}, {Text: "ALTER TABLE child ADD CONSTRAINT f FOREIGN KEY (p) REFERENCES t(id)"},
		{Text: "ALTER TABLE child DROP CONSTRAINT g"}, {Text: `ALTER TABLE "public"."t" DROP CONSTRAINT x`}}
	if got := crdbTouched(body, `"public"."t"`); !slices.Equal(got, []string{"child"}) {
		t.Errorf("touched %v", got)
	}
	tr := "CREATE TRIGGER a AFTER INSERT ON public.old FOR EACH ROW EXECUTE FUNCTION f()"
	if got := crdbTrigOnRe.ReplaceAllString(tr, ` ON "public"."new" $1 `); got != `CREATE TRIGGER a AFTER INSERT ON "public"."new" FOR EACH ROW EXECUTE FUNCTION f()` {
		t.Errorf("trigger %s", got)
	}
}

func TestCrdbAdmin(t *testing.T) {
	if st := crdbCreateDatabase("d", map[string]string{"encoding": "UTF8"}); st.Text != `CREATE DATABASE "d" ENCODING 'UTF8'` {
		t.Errorf("create database %s", st.Text)
	}
	s := &session{crdb: true}
	st, err := s.PlanAdmin(db.OpTruncate, db.ObjRef{Schema: "public", Name: "t", Kind: db.KindTable}, map[string]string{"cascade": "true"})
	if err != nil || len(st) != 1 || st[0].Text != `TRUNCATE TABLE "public"."t" CASCADE` {
		t.Errorf("truncate %v %v", st, err)
	}
	tables := []db.ObjRef{{Schema: "public", Name: "t", Kind: db.KindTable}, {Schema: "s", Name: "u"}, {Schema: "public", Name: "t"}}
	for cascade, want := range map[string]string{"": `TRUNCATE TABLE "public"."t", "s"."u"`, "true": `TRUNCATE TABLE "public"."t", "s"."u" CASCADE`} {
		if st, err := s.PlanAdminMany(db.OpTruncate, tables, map[string]string{"cascade": cascade}); err != nil || len(st) != 1 || st[0].Text != want {
			t.Errorf("truncate of several %v %v, want %s", st, err, want)
		}
	}
	if st, err := s.PlanAdminMany(db.OpTruncate, []db.ObjRef{tables[0], {Schema: "public", Name: "v", Kind: db.KindView}}, nil); err == nil {
		t.Errorf("truncate of a view: %v", st)
	}
	if st, err := s.PlanAdminMany(db.OpDropObject, tables[:2], nil); err != nil || len(st) != 2 {
		t.Errorf("drop of several %v %v", st, err)
	}
	if st, err := (&session{}).PlanAdminMany(db.OpTruncate, tables[:2], nil); err != nil || len(st) != 2 {
		t.Errorf("PostgreSQL: truncate of several %v %v", st, err)
	}
	for am, want := range map[string]string{"prefix": "btree", "inverted": "gin", "hash": "hash"} {
		if crdbAlgo(am) != want {
			t.Errorf("%s", am)
		}
	}
	if ix := crdbIndex(db.Index{Algorithm: "prefix"}); ix.Algorithm != "" {
		t.Errorf("btree is the default: %+v", ix)
	}
}

func TestCrdbOwn(t *testing.T) {
	for _, c := range []struct {
		name, def string
		want      bool
	}{{"rowid", "unique_rowid()", true}, {"rowid_1", "unique_rowid()", true}, {"rowid", "", false}, {"rowid", "7", false}, {"rowids", "unique_rowid()", false}, {"secret", "unique_rowid()", false},
		{"crdb_internal_a_shard_16", "", true}, {"crdb_internal_expiration", "now()", true}, {"crdb_region", "default_to_database_primary_region(gateway_region())", true}, {"crdb_region", "", false}} {
		if crdbOwn(c.name, c.def) != c.want {
			t.Errorf("%+v", c)
		}
	}
}

func TestCrdbNotVisible(t *testing.T) {
	table := func(cols ...db.Column) *db.TableDef {
		return &db.TableDef{Schema: "s", Name: "t", Columns: append([]db.Column{{Name: "id", OrigName: "id", Type: "INT8", PK: true}}, cols...)}
	}
	a := db.Column{Name: "a", OrigName: "a", Type: "INT8", Nullable: true, Extra: "NOT VISIBLE"}
	shown, gen := a, a
	shown.Extra, gen.Extra = "", "GENERATED ALWAYS AS (id) STORED not visible"
	for _, c := range []struct {
		crdb     bool
		old, new *db.TableDef
		want     string
	}{
		{true, table(a), table(shown), `ALTER TABLE "s"."t" ALTER COLUMN "a" SET VISIBLE`},
		{true, table(shown), table(a), `ALTER TABLE "s"."t" ALTER COLUMN "a" SET NOT VISIBLE`},
		{true, nil, table(gen), `"a" INT8 NOT VISIBLE GENERATED ALWAYS AS (id) STORED,`},
		{false, nil, table(a), "\"a\" INT8,\n"}, // PostgreSQL has none
	} {
		st, err := (&session{crdb: c.crdb}).PlanTable(c.old, c.new)
		var all string
		for _, x := range st {
			all += x.Text + "\n"
		}
		if err != nil || !strings.Contains(all, c.want) {
			t.Errorf("want %s\ngot %s %v", c.want, all, err)
		}
	}
}

func TestCrdbNotCarried(t *testing.T) {
	plain := "CREATE TABLE public.t (\n\tid INT8 NOT NULL,\n\trowid INT8 NOT VISIBLE NOT NULL DEFAULT unique_rowid(),\n\tcrdb_internal_id_shard_16 INT8 NOT VISIBLE NOT NULL AS (1) VIRTUAL,\n" +
		"\tCONSTRAINT f FOREIGN KEY (id) REFERENCES public.o(id) ON UPDATE CASCADE,\n\tINDEX x (id ASC) NOT VISIBLE\n) WITH (schema_locked = true);"
	if got := crdbNotCarried(plain); got != nil {
		t.Errorf("nothing is lost: %q", got)
	}
	odd := "CREATE TABLE public.t (\n\th INT8 NOT VISIBLE NULL,\n\tup TIMESTAMPTZ NULL ON UPDATE now(),\n\tco STRING COLLATE en NULL,\n\tFAMILY a (h),\n\tFAMILY b (up)\n) WITH (ttl = 'on', schema_locked = true);\nALTER TABLE public.t ENABLE ROW LEVEL SECURITY;\nALTER TABLE manydb.public.t CONFIGURE ZONE USING\n\tgc.ttlseconds = 600;\nALTER INDEX manydb.public.t@x CONFIGURE ZONE USING\n\tgc.ttlseconds = 700"
	want := []string{"ON UPDATE of the column up", "COLLATE of the column co", "the column families", "the setting ttl", "row-level security", "the zone configuration"}
	if got := crdbNotCarried(odd); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestCrdbViewQuery(t *testing.T) {
	for _, c := range [][3]string{
		{"CREATE VIEW shop.v (\n\t\"as\",\n\tb\n) AS SELECT a FROM mine.shop.t;", "mine", "SELECT a FROM shop.t"},
		{`CREATE MATERIALIZED VIEW s.v (n) AS SELECT s.t.n, 'mine.s.t' FROM mine.s.t, other.s.t AS o WHERE t.mine > 0`, "mine", `SELECT s.t.n, 'mine.s.t' FROM s.t, other.s.t AS o WHERE t.mine > 0`},
		{`CREATE VIEW mine.v (n) AS SELECT mine.t.n FROM "My db".mine.t`, "My db", `SELECT mine.t.n FROM mine.t`},
	} {
		if got := crdbViewQuery(c[0], c[1]); got != c[2] {
			t.Errorf("%s\n got %s\nwant %s", c[0], got, c[2])
		}
	}
}

// #1112: the server's serial draws from no sequence, and it adds no column that does.
func TestCrdbSequenceColumns(t *testing.T) {
	if got, want := crdbNextval(`nextval(e'public."it\'s \\ Q"'::regclass) * 2`), `nextval('public."it''s \ Q"'::regclass) * 2`; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	col := func(name, orig, extra, seq string) db.Column {
		return db.Column{Name: name, OrigName: orig, Type: "INT8", Default: "nextval('public." + seq + "'::regclass)", HasDef: true, Extra: extra}
	}
	old := &db.TableDef{Schema: "public", Name: "t", Columns: []db.Column{col("id", "id", "serial", "t_id_seq")}}
	for name, c := range map[string]struct {
		c       db.Column
		rebuild bool
	}{"shared": {col("n", "", "", "free"), true}, "serial": {col("n", "", "serial", "t_n_seq"), true}, "copy of a serial": {col("n", "", "serial", "t_id_seq"), false}, "plain": {db.Column{Name: "n", Type: "INT8"}, false}} {
		if got := crdbNeedsRebuild(old, &db.TableDef{Schema: "public", Name: "t", Columns: []db.Column{old.Columns[0], c.c}}); got != c.rebuild {
			t.Errorf("%s: rebuild %v", name, got)
		}
	}
	plan, err := (&session{crdb: true}).PlanTable(nil, &db.TableDef{Schema: "public", Name: "n", Columns: []db.Column{col("a", "", "serial", "n_a_seq"), col("b", "", "", "free")}})
	if err != nil || len(plan) != 3 || plan[0].Text != `CREATE SEQUENCE "public"."n_a_seq"` || !strings.Contains(plan[1].Text, `"b" INT8 DEFAULT nextval('public.free'::regclass)`) || plan[2].Text != `ALTER SEQUENCE "public"."n_a_seq" OWNED BY "public"."n"."a"` {
		t.Errorf("%v %v", plan, err)
	}
}
