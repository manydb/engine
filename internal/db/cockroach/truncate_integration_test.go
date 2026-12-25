package cockroach

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// #1087: only the sequences that belong to a table are restarted, dropped or moved with it. One that other tables draw from too stays as it is.
func TestIntegrationSharedSequence(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	for _, c := range []struct {
		name, table string
		opts        map[string]string // of the truncate; nil: the table is rebuilt instead
		plan        string            // what it has besides the locks, $t is the prefix
		next        string            // the numbers of the next row in a, b, own and two
	}{
		{"shared", "a", map[string]string{"restart_identity": "true"}, `TRUNCATE TABLE "public"."$t_a" /* sequence public.$t_free is shared with tables $t_b, $t_two: not restarted */`, "56 58 4 135 16 60"},
		{"cascade", "a", map[string]string{"restart_identity": "true", "cascade": "true"}, `TRUNCATE TABLE "public"."$t_a" CASCADE /* sequence public.$t_free is shared with tables $t_b, $t_two: not restarted */`, "56 58 4 135 16 60"},
		{"owned", "own", map[string]string{"restart_identity": "true"}, `TRUNCATE TABLE "public"."$t_own"|ALTER SEQUENCE public.$t_own_id_seq RESTART|ALTER SEQUENCE public.$t_ser RESTART`, "56 58 1 120 16 60"},
		{"both", "two", map[string]string{"restart_identity": "true"}, `TRUNCATE TABLE "public"."$t_two" /* sequence public.$t_free is shared with tables $t_a, $t_b: not restarted */|ALTER SEQUENCE public.$t_mine RESTART`, "56 58 4 135 7 60"},
		{"rows only", "own", map[string]string{}, `TRUNCATE TABLE "public"."$t_own"`, "56 58 4 135 16 60"},
		{"rebuilt", "a", nil, "", "56 58 4 135 16 60"},
		{"rebuilt own", "two", nil, "", "56 58 4 135 16 60"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := tempName()
			run := func(q string) *db.Result {
				t.Helper()
				r, err := s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)
				if err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
				return r
			}
			t.Cleanup(func() {
				for _, q := range []string{"DROP TABLE IF EXISTS $t_a, $t_b, $t_own, $t_two CASCADE", "DROP SEQUENCE IF EXISTS $t_free, $t_ser, $t_mine"} {
					s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)
				}
			})
			run("CREATE SEQUENCE $t_free START 50 INCREMENT 2")
			run("CREATE SEQUENCE $t_ser START 120 INCREMENT 5")
			run("CREATE SEQUENCE $t_mine START 7 INCREMENT 3")
			run("CREATE TABLE $t_a (id int DEFAULT nextval('$t_free') PRIMARY KEY, n int4)")
			run("CREATE TABLE $t_b (id int DEFAULT nextval('$t_free') PRIMARY KEY, n int4)")
			run("CREATE TABLE $t_own (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, no int DEFAULT nextval('$t_ser') UNIQUE, n int4)")
			run("CREATE TABLE $t_two (id int DEFAULT nextval('$t_mine') PRIMARY KEY, no int DEFAULT nextval('$t_free') UNIQUE, n int4)")
			run("ALTER SEQUENCE $t_ser OWNED BY $t_own.no")
			run("ALTER SEQUENCE $t_mine OWNED BY $t_two.id")
			run("INSERT INTO $t_a (n) VALUES (1)")                  // 50
			run("INSERT INTO $t_b (n) VALUES (1)")                  // 52
			run("INSERT INTO $t_two (n) VALUES (1)")                // 7 54
			run("INSERT INTO $t_two (no, n) VALUES (1, 1), (2, 1)") // 10, 13
			run("INSERT INTO $t_own (n) VALUES (1), (2), (3)")      // 1 to 3, 120 to 130

			ref := db.ObjRef{Schema: "public", Name: n + "_" + c.table, Kind: db.KindTable}
			var plan []db.Statement
			var err error
			if c.opts != nil {
				plan, err = s.PlanAdmin(db.OpTruncate, ref, c.opts)
			} else {
				old := &db.TableDef{Schema: "public", Name: ref.Name, PrimaryKey: []string{"id"}, Columns: must(s.Columns(ctx, ref)), Indexes: must(s.Indexes(ctx, ref))}
				for i := range old.Columns {
					old.Columns[i].OrigName = old.Columns[i].Name
				}
				nw := *old
				nw.Columns = slices.Clone(old.Columns)
				nw.Columns[len(nw.Columns)-1].Type = "bigint"
				plan, err = s.PlanTable(old, &nw)
			}
			if err != nil {
				t.Fatal(err)
			}
			var texts []string
			for _, st := range plan {
				if !strings.Contains(st.Text, "schema_locked") {
					texts = append(texts, st.Text)
				}
			}
			if got, want := strings.Join(texts, "|"), strings.ReplaceAll(c.plan, "$t", n); got != want && want != "" {
				t.Errorf("plan\n%s\nwant\n%s", got, want)
			}
			if c.name == "owned" { // a failure behind the restarts leaves the rows and the numbers
				if err := s.Apply(ctx, slices.Insert(slices.Clone(plan), len(plan)-1, db.Statement{Text: "SELECT 1/0"})); err == nil {
					t.Fatal("no error")
				}
				if got := fmt.Sprint(run("SELECT (SELECT count(*) FROM $t_own), (SELECT last_value FROM $t_own_id_seq), (SELECT last_value FROM $t_ser)").Rows[0]); got != "[3 3 130]" {
					t.Errorf("after a failure %s", got)
				}
			}
			if err := s.Apply(ctx, plan); err != nil {
				t.Fatalf("%v\n%v", err, plan)
			}
			if got := run("SELECT count(*) FROM pg_depend WHERE objid = '$t_free'::regclass AND deptype IN ('a', 'i')").Rows[0][0]; fmt.Sprint(got) != "0" {
				t.Error("a table owns the shared sequence now")
			}
			var next []string
			for _, q := range []string{"a (n) VALUES (9) RETURNING id", "b (n) VALUES (9) RETURNING id", "own (n) VALUES (9) RETURNING id, no", "two (n) VALUES (9) RETURNING id, no"} {
				for _, v := range run("INSERT INTO $t_" + q).Rows[0] {
					next = append(next, fmt.Sprint(v))
				}
			}
			if got := strings.Join(next, " "); got != c.next {
				t.Errorf("next numbers %s, want %s", got, c.next)
			}
			for table, want := range map[string]string{"a": "", "two": "serial"} { // an export sets the sequence of a serial column, and the structure editor drops it with the default
				if x := must(s.Columns(ctx, db.ObjRef{Schema: "public", Name: n + "_" + table, Kind: db.KindTable}))[0].Extra; x != want {
					t.Errorf("%s.id is %q, want %q", table, x, want)
				}
			}
		})
	}
}

// #1123: Cascade with Restart identity. Every table that is emptied is unlocked for it, and locked again when it was.
func TestIntegrationTruncateCascade(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	for _, c := range []struct {
		name string
		opts map[string]string
		open string // a table that the user has unlocked
		fail bool
		rows string // in p, c, g, look and f afterwards
		next string // the numbers of the next row in p, c, g and f
	}{
		{"both", map[string]string{"cascade": "true", "restart_identity": "true"}, "", false, "[0 0 0 1 2]", "1 1 100 52"},
		{"both, one is open", map[string]string{"cascade": "true", "restart_identity": "true"}, "c", false, "[0 0 0 1 2]", "1 1 100 52"},
		{"cascade", map[string]string{"cascade": "true"}, "", false, "[0 0 0 1 2]", "3 3 102 52"},
		{"refused half way", map[string]string{"cascade": "true", "restart_identity": "true"}, "c", true, "[2 2 2 1 2]", "3 3 102 52"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := tempName()
			run := func(q string) *db.Result {
				t.Helper()
				r, err := s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)
				if err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
				return r
			}
			t.Cleanup(func() {
				for _, q := range []string{"DROP TABLE IF EXISTS $t_p, $t_c, $t_g, $t_look, $t_f CASCADE", "DROP SEQUENCE IF EXISTS $t_free, $t_gs"} {
					s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)
				}
			})
			run("CREATE SEQUENCE $t_free START 50")
			run("CREATE SEQUENCE $t_gs START 100")
			run("CREATE TABLE $t_look (id int PRIMARY KEY)")
			run("CREATE TABLE $t_p (id int GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, up int REFERENCES $t_p (id), l int REFERENCES $t_look (id))")
			run("CREATE TABLE $t_c (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, p int REFERENCES $t_p (id))")
			run("CREATE TABLE $t_g (id int DEFAULT nextval('$t_gs') PRIMARY KEY, c int REFERENCES $t_c (id), no int DEFAULT 0)")
			run("ALTER SEQUENCE $t_gs OWNED BY $t_g.id")
			run("CREATE TABLE $t_f (id int DEFAULT nextval('$t_free') PRIMARY KEY)")
			run("ALTER TABLE $t_g ALTER COLUMN no SET DEFAULT nextval('$t_free')")
			run("INSERT INTO $t_look VALUES (1)")
			run("INSERT INTO $t_p (l) VALUES (1), (1)")
			run("INSERT INTO $t_c (p) VALUES (1), (2)")
			run("INSERT INTO $t_g (c, no) VALUES (1, 1), (2, 1)")
			run("INSERT INTO $t_f DEFAULT VALUES")
			run("INSERT INTO $t_f DEFAULT VALUES")
			if c.open != "" {
				run("ALTER TABLE $t_" + c.open + " SET (schema_locked = false)")
			}

			plan, err := s.PlanAdmin(db.OpTruncate, db.ObjRef{Schema: "public", Name: n + "_p", Kind: db.KindTable}, c.opts)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(plan, func(st db.Statement) bool { return strings.HasPrefix(st.Text, "TRUNCATE") })
			if got, want := strings.Join(plan[i].Empties, ", "), strings.ReplaceAll(`"public"."$t_c" (2 rows), "public"."$t_g" (2 rows)`, "$t", n); got != want || !strings.Contains(plan[i].Text, " CASCADE /* also empties "+got) {
				t.Errorf("the plan names %s, want %s\n%s", got, want, plan[i].Text)
			}
			if says := strings.Contains(plan[i].Text, "sequence public."+n+"_free is shared with table "+n+"_f: not restarted"); says != (c.opts["restart_identity"] != "") {
				t.Errorf("shared sequence: %s", plan[i].Text)
			}
			if c.fail {
				j := slices.IndexFunc(plan[i:], func(st db.Statement) bool { return strings.Contains(st.Text, "schema_locked = true") }) + i
				if err := s.Apply(ctx, slices.Insert(slices.Clone(plan), j, db.Statement{Text: "SELECT 1/0"})); err == nil {
					t.Fatal("no error")
				}
			} else if err := s.Apply(ctx, plan); err != nil {
				t.Fatalf("%v\n%v", err, plan)
			}

			if got := fmt.Sprint(run("SELECT (SELECT count(*) FROM $t_p), (SELECT count(*) FROM $t_c), (SELECT count(*) FROM $t_g), (SELECT count(*) FROM $t_look), (SELECT count(*) FROM $t_f)").Rows[0]); got != c.rows {
				t.Errorf("rows %s, want %s", got, c.rows)
			}
			for _, table := range []string{"p", "c", "g", "look", "f"} {
				if locked := strings.Contains(fmt.Sprint(run("SELECT create_statement FROM [SHOW CREATE TABLE $t_" + table + "]").Rows[0][0]), "schema_locked = true"); locked != (table != c.open) {
					t.Errorf("%s is locked: %v", table, locked)
				}
			}
			var next []string
			for _, q := range []string{"p (l) VALUES (1)", "c (p) VALUES (NULL)", "g (no) VALUES (1)", "f DEFAULT VALUES"} {
				next = append(next, fmt.Sprint(run("INSERT INTO $t_" + q + " RETURNING id").Rows[0][0]))
			}
			if got := strings.Join(next, " "); got != c.next {
				t.Errorf("next numbers %s, want %s", got, c.next)
			}
		})
	}
}

// #1154: several marked tables, locked as every new table is, are all emptied or all left as they were, and stay locked.
func TestIntegrationTruncateMarked(t *testing.T) {
	raw, ctx := openTest(t), context.Background()
	s := must(guard.Wrap(raw, config.Connection{Name: "t", Driver: config.Cockroach}, guard.Options{}))
	for _, c := range []struct {
		name, tables string // the marked ones
		opts         map[string]string
		open         string // a table that the user has unlocked
		fail         string // what the error says
		empties      string // named besides the marked ones
		rows         string // in a, b, p, c and g afterwards
		next         string // the number of the next row in a
	}{
		{"plain", "a b", nil, "", "", "", "[0 0 2 2 2]", "3"},
		{"one is open", "a b", nil, "b", "", "", "[0 0 2 2 2]", "3"},
		{"refused", "a b p", nil, "b", "referenced by foreign key", "", "[2 2 2 2 2]", "3"},
		{"one is gone", "a b gone", nil, "", "does not exist", "", "[2 2 2 2 2]", "3"},
		{"they refer to each other", "p c g", nil, "", "", "", "[2 2 0 0 0]", "3"},
		{"cascade", "a p c", map[string]string{"cascade": "true"}, "", "", `"public"."$t_g" (2 rows)`, "[0 2 0 0 0]", "3"},
		{"restart", "a b", map[string]string{"restart_identity": "true"}, "b", "", "", "[0 0 2 2 2]", "1"},
		{"restart and cascade", "a p", map[string]string{"restart_identity": "true", "cascade": "true"}, "c", "", `"public"."$t_c" (2 rows), "public"."$t_g" (2 rows)`, "[0 2 0 0 0]", "1"},
		{"restart refused", "a p", map[string]string{"restart_identity": "true"}, "", "referenced by foreign key", "", "[2 2 2 2 2]", "3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := tempName()
			run := func(q string) *db.Result {
				t.Helper()
				r, err := raw.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)
				if err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
				return r
			}
			t.Cleanup(func() {
				raw.Exec(ctx, strings.ReplaceAll("DROP TABLE IF EXISTS $t_a, $t_b, $t_p, $t_c, $t_g CASCADE", "$t", n), 0)
			})
			run("CREATE TABLE $t_a (id int GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, n int)")
			run("CREATE TABLE $t_b (id int PRIMARY KEY)")
			run("CREATE TABLE $t_p (id int PRIMARY KEY)")
			run("CREATE TABLE $t_c (id int PRIMARY KEY REFERENCES $t_p (id))")
			run("CREATE TABLE $t_g (id int PRIMARY KEY REFERENCES $t_c (id))")
			run("INSERT INTO $t_a (n) VALUES (1), (2)")
			for _, table := range []string{"b", "p", "c", "g"} {
				run("INSERT INTO $t_" + table + " VALUES (1), (2)")
			}
			if c.open != "" {
				run("ALTER TABLE $t_" + c.open + " SET (schema_locked = false)")
			}

			var refs []db.ObjRef
			for _, table := range strings.Fields(c.tables) {
				refs = append(refs, db.ObjRef{Schema: "public", Name: n + "_" + table, Kind: db.KindTable})
			}
			plan, err := db.PlanAdminMany(s, db.OpTruncate, refs, c.opts)
			if err != nil {
				t.Fatal(err)
			}
			var empties []string
			for _, st := range plan {
				empties = append(empties, st.Empties...)
			}
			if got, want := strings.Join(empties, ", "), strings.ReplaceAll(c.empties, "$t", n); got != want {
				t.Errorf("the plan names %s, want %s", got, want)
			}
			if err := s.Apply(ctx, plan); (err != nil) != (c.fail != "") || err != nil && !strings.Contains(err.Error(), c.fail) {
				t.Errorf("error %v, want %q\n%v", err, c.fail, plan)
			}

			if got := fmt.Sprint(run("SELECT (SELECT count(*) FROM $t_a), (SELECT count(*) FROM $t_b), (SELECT count(*) FROM $t_p), (SELECT count(*) FROM $t_c), (SELECT count(*) FROM $t_g)").Rows[0]); got != c.rows {
				t.Errorf("rows %s, want %s", got, c.rows)
			}
			for _, table := range []string{"a", "b", "p", "c", "g"} {
				if locked := strings.Contains(fmt.Sprint(run("SELECT create_statement FROM [SHOW CREATE TABLE $t_" + table + "]").Rows[0][0]), "schema_locked = true"); locked != (table != c.open) {
					t.Errorf("%s is locked: %v", table, locked)
				}
			}
			if got := fmt.Sprint(run("INSERT INTO $t_a (n) VALUES (3) RETURNING id").Rows[0][0]); got != c.next {
				t.Errorf("next number %s, want %s", got, c.next)
			}
		})
	}
}
