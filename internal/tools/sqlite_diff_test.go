package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/guard"
)

func sqliteWith(t *testing.T, script string) db.Session {
	t.Helper()
	drv, err := db.Lookup(config.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	s, err := drv.Open(context.Background(), config.Connection{Name: "t", Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	var sts []db.Statement
	for _, x := range db.Split("sqlite", script) {
		sts = append(sts, db.Statement{Text: x.Text})
	}
	if err := s.Apply(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	return s
}

func sqliteTables(t *testing.T, s db.Session) []db.TableDef {
	t.Helper()
	out, err := ReadTables(context.Background(), s, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sqliteRows(t *testing.T, s db.Session, q string) string {
	t.Helper()
	res, err := s.Exec(context.Background(), q, 100)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return fmt.Sprint(res.Rows)
}

// Every pair is planned, sent for real, planned again (nothing left), and taken back by the down script.
func TestSQLiteDiffIsApplied(t *testing.T) {
	const e = "create table e(id integer primary key, a int, b text); insert into e values (1, 10, 'x'), (2, 20, 'y');"
	rows := func(cols string) string { return "select " + cols + " from e order by id" }
	for name, c := range map[string]struct{ from, to, query, want string }{
		"new unique":        {"", "create table u(id integer primary key, email text unique)", "", ""},
		"new default":       {"", "create table n(id integer primary key, at text default (datetime('now')), \"or der\" int default 5 /* x */)", "", ""},
		"new generated":     {"", "create table g(id integer primary key, a int, b int as (a*2), c text generated always as (a || ',)') stored)", "", ""},
		"new expression":    {"", "create table e(a text, b text); create index ei on e(lower(a), b desc) where a like '%) where (%'; create index ec on e(a collate nocase desc)", "", ""},
		"new autoincrement": {"", "create table e(id integer primary key autoincrement, a int)", "", ""},
		"new without type":  {"", "create table n(id integer primary key, x)", "", ""},
		"new options":       {"", "create table w(k text primary key collate nocase, v int check (v > 0), unique (v, k)) strict, without rowid", "", ""},
		"add unique":        {e, "create table e(id integer primary key, a int, b text unique)", rows("*"), "[[1 10 x] [2 20 y]]"},
		"drop unique":       {"create table e(id integer primary key, a int, b text unique); insert into e values (1, 10, 'x')", "create table e(id integer primary key, a int, b text)", rows("*"), "[[1 10 x]]"},
		"unique as index":   {e, "create table e(id integer primary key, a int, b text); create unique index eb on e(b)", rows("*"), "[[1 10 x] [2 20 y]]"},
		"column, unique":    {e, "create table e(id integer primary key, a int, b text, c text unique not null default 'q')", "", "refused rows"},
		"column, unique ok": {e, "create table e(id integer primary key, a int, b text, c text unique)", rows("*"), "[[1 10 x <nil>] [2 20 y <nil>]]"},
		"column, default":   {e, "create table e(id integer primary key, a int, b text, c text default (lower('Q')))", rows("*"), "[[1 10 x q] [2 20 y q]]"},
		"column, plain":     {e, "create table e(id integer primary key, a int, b text, c text collate nocase default 'q' check (c <> ''))", rows("*"), "[[1 10 x q] [2 20 y q]]"},
		"column, virtual":   {e, "create table e(id integer primary key, a int, b text, c int as (a*2))", rows("*"), "[[1 10 x 20] [2 20 y 40]]"},
		"column, stored":    {e, "create table e(id integer primary key, a int, b text, c int as (a*2) stored)", rows("*"), "[[1 10 x 20] [2 20 y 40]]"},
		"column, untyped":   {e, "create table e(id integer primary key, a int, b text, c)", rows("*"), "[[1 10 x <nil>] [2 20 y <nil>]]"},
		"column, key":       {e, "create table p(id integer primary key); create table e(id integer primary key, a int, b text, c int references p(id))", rows("*"), "[[1 10 x <nil>] [2 20 y <nil>]]"},
		"generated":         {"create table e(id integer primary key, a int, c int as (a*2)); insert into e values (1, 10)", "create table e(id integer primary key, a int, c int as (a*3))", rows("*"), "[[1 10 30]]"},
		"drop column":       {e, "create table e(id integer primary key, a int)", rows("*"), "[[1 10] [2 20]]"},
		"drop used column":  {"create table e(id integer primary key, a int, b text, check (b <> '')); insert into e values (1, 10, 'x')", "create table e(id integer primary key, a int)", rows("*"), "[[1 10]]"},
		"replace columns":   {"create table e(a int); insert into e values (1), (2)", "create table e(z int default 3)", "select * from e", "[[3] [3]]"},
		"type":              {e, "create table e(id integer primary key, a text not null, b text)", rows("a || typeof(a)"), "[[10text] [20text]]"},
		"collation":         {e, "create table e(id integer primary key, a int, b text collate nocase)", "select id from e where b = 'X'", "[[1]]"},
		"autoincrement":     {"create table e(id integer primary key autoincrement, a int); insert into e values (1, 1), (9, 9); delete from e where id = 9", "create table e(id integer primary key autoincrement, a text)", "insert into e(a) values ('z') returning id", "[[10]]"},
		"foreign key":       {"create table p(id integer primary key); insert into p values (1); create table e(id integer primary key, p int); insert into e values (1, 1)", "create table p(id integer primary key); create table e(id integer primary key, p int references p(id) on delete cascade)", rows("*"), "[[1 1]]"},
		"to itself":         {"create table e(id integer primary key, up int references e(id) on delete cascade); insert into e values (1, null), (2, 1), (3, 2)", "create table e(id integer primary key, up int references e(id) on delete set null, check (e.id > 0))", rows("*"), "[[1 <nil>] [2 1] [3 2]]"},
		"index moves":       {"create table old(a int); create index ix on old(a)", "create table e(a int); create index ix on e(a)", "", ""},
		"index changes":     {e + "create index ea on e(a)", "create table e(id integer primary key, a int, b text); create index ea on e(a desc)", rows("*"), "[[1 10 x] [2 20 y]]"},
		"spelling":          {e, "CREATE TABLE \"e\" (\n [id] INTEGER PRIMARY KEY, -- the key\n `a` INT, \"b\" TEXT)", "same", ""},
		"trigger":           {e + "create table l(n int); create trigger tr after insert on e begin insert into l values (new.id); end", "create table l(n int); create table e(id integer primary key, a text, b text)", "insert into e values (7, 1, 1); select n from l", "[[7]]"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			from, to := sqliteWith(t, c.from), sqliteWith(t, c.to)
			mig, err := PlanMigration(sqliteTables(t, from), sqliteTables(t, to), from.PlanTable, MigrationOptions{Dialect: "sqlite", Drops: true})
			if err != nil {
				t.Fatal(err)
			}
			if c.query == "same" {
				if !mig.Empty() {
					t.Fatal(mig.Text(false))
				}
				return
			}
			err = from.Apply(ctx, statements(mig.Up))
			if c.want == "refused rows" { // both rows get 'q': the statement says so and nothing stays
				if err == nil || !strings.Contains(mig.Text(false), MayFail) || sqliteRows(t, from, "select * from e") != "[[1 10 x] [2 20 y]]" {
					t.Fatal(err, mig.Text(false))
				}
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, mig.Text(false))
			}
			left := func(a, b db.Session) {
				t.Helper()
				sts, err := SchemaDiff(sqliteTables(t, a), sqliteTables(t, b), a.PlanTable, "sqlite")
				if err != nil || len(sts) > 0 {
					t.Fatalf("a second diff is not empty: %v %v\nafter\n%s\n%s", err, sts, mig.Text(false), mig.Text(true))
				}
			}
			left(from, to)
			for _, q := range strings.Split(c.query, "; ") {
				if q == "" {
					continue
				} else if got := sqliteRows(t, from, q); strings.HasPrefix(q, "select") && got != c.want || strings.Contains(q, "returning") && got != c.want {
					t.Errorf("%s: %s, want %s\n%s", q, got, c.want, mig.Text(false))
				}
			}
			if got := sqliteRows(t, from, "pragma foreign_key_check"); got != "[]" {
				t.Error(got)
			}
			if err := from.Apply(ctx, statements(mig.Down)); err != nil {
				t.Fatalf("down: %v\n%s", err, mig.Text(true))
			}
			left(from, sqliteWith(t, c.from))
		})
	}
}

// What cannot be done without risk to other rows is refused before anything is planned, with the reason.
func TestSQLiteDiffRefuses(t *testing.T) {
	const p = "create table p(id integer primary key, a int);"
	for name, c := range map[string]struct{ from, to, want string }{
		"referenced": {p + "create table c(p int references p(id) on delete cascade)", "create table p(id integer primary key, a text); create table c(p int references p(id) on delete cascade)", `p: SQLite can change the type of column "a" only by making the table again, and table "c" references it`},
		"will be":    {p + "create table c(p int)", "create table p(id integer primary key, a text); create table c(p int references p(id) on delete cascade)", `p: the change needs the table made again, and table "c" references it`},
		"view":       {p + "create view v as select a from p", "create table p(id integer primary key, a text)", `view "v" uses it`},
		"broken":     {p + "create view v as select a from \"nothing\"", "create table p(id integer primary key, a text)", `view "v"`},
		"trigger":    {"create table p(id integer primary key, a int, b int unique); create trigger tr after insert on p begin select new.b; end", p, `its trigger "tr" uses column "b"`},
		"virtual":    {p, "create virtual table f using fts5(a)", "f: a virtual table"},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := sqliteWith(t, c.from), sqliteWith(t, c.to)
			sts, err := SchemaDiff(sqliteTables(t, from), sqliteTables(t, to), from.PlanTable, "sqlite")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %s\n%v", err, c.want, sts)
			}
		})
	}
}

// A connection with masked columns, an audit log or read_only is wrapped, and its diff must be the same one.
func TestSQLiteDiffGuarded(t *testing.T) {
	from := sqliteWith(t, "create table e(id integer primary key, email text)")
	to, err := guard.Wrap(sqliteWith(t, "create table e(id integer primary key, email text collate nocase unique, at text default (datetime('now')))"),
		config.Connection{Name: "t", Driver: config.SQLite, Mask: []string{"email"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sts, err := SchemaDiff(sqliteTables(t, from), sqliteTables(t, to), from.PlanTable, "sqlite")
	if err != nil {
		t.Fatal(err)
	}
	if err := from.Apply(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	if sts, err = SchemaDiff(sqliteTables(t, to), sqliteTables(t, from), to.PlanTable, "sqlite"); err != nil || len(sts) > 0 {
		t.Fatalf("%v %v", sts, err)
	}
}
