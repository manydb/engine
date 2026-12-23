package db

import "testing"

func TestEditableSelect(t *testing.T) {
	type r struct {
		schema, table string
		ok            bool
	}
	for in, want := range map[string]r{
		`select * from users`: {"", "users", true},
		`SELECT id, name AS name, u.email email FROM public.users u WHERE name = 'a (join)' ORDER BY id LIMIT 5;`: {"public", "users", true},
		"select `id` from `db`.`t` where id in (select 1)":                                                        {}, // a name on MySQL only
		`select u.* from users as u`:                    {"", "users", true},
		`select * from a join b on a.id=b.id`:           {},
		`select * from a, b`:                            {},
		`select distinct id from a`:                     {},
		`select count(*) from a`:                        {},
		`select id from a group by id`:                  {},
		`select id from a union select id from b`:       {},
		`select id from (select 1) x`:                   {},
		`select 1 from a`:                               {},
		`select id from a; select 2`:                    {},
		`with x as (select 1) select * from x`:          {},
		`select id from a where name = 'it''s' limit 1`: {"", "a", true},
		`select name as id, id as name from t`:          {},
		`select name n from t`:                          {},
		`update a set b=1`:                              {},
	} {
		s, tb, ok := EditableSelect(in, "postgres")
		if s != want.schema || tb != want.table || ok != want.ok {
			t.Errorf("%q = %q %q %v, want %+v", in, s, tb, ok, want)
		}
	}
	if s, tb, ok := EditableSelect("select `id` from `db`.`t` where id in (select 1)", "mysql"); s != "db" || tb != "t" || !ok {
		t.Errorf("mysql: %q %q %v", s, tb, ok)
	}
}

func TestStatementRangeAt(t *testing.T) {
	in := "select 1;\nselect 2;"
	if s, e, ok := StatementRangeAt("postgres", in, 12); !ok || in[s:e] != "select 2" {
		t.Errorf("%d %d %v", s, e, ok)
	}
	if _, _, ok := StatementRangeAt("postgres", "  ", 1); ok {
		t.Error("empty text has no statement")
	}
}

func TestEditableSelectDoubleQuoteByDialect(t *testing.T) {
	const q = `select "id" from t`
	if _, tb, ok := EditableSelect(q, "postgres"); !ok || tb != "t" {
		t.Errorf("postgres: \"id\" is an identifier: %v %q", ok, tb)
	}
	for _, d := range []string{"mysql", "mariadb"} {
		if _, _, ok := EditableSelect(q, d); ok {
			t.Errorf("%s: \"id\" is a string literal, so the column is not the PK", d)
		}
	}
}

// The table an edit goes to is the one the server read.
func TestEditableSelectFoldsNames(t *testing.T) {
	for _, c := range []struct{ dialect, in, schema, table string }{
		{"oracle", `select * from hr.Users`, "HR", "USERS"}, {"oracle", `select * from "Users"`, "", "Users"}, {"snowflake", `select * from users`, "", "USERS"},
		{"postgres", `SELECT * FROM Public.Users`, "public", "users"}, {"postgres", `select * from "Users"`, "", "Users"}, {"mysql", "select * from Users", "", "Users"},
		{"postgres", "SELECT * FROM Ünder_RV", "", "Ünder_rv"}, {"postgres", "SELECT * FROM Заказы", "", "Заказы"}, {"cockroach", "SELECT * FROM Ünder", "", "ünder"}, {"oracle", "SELECT * FROM über", "", "ÜBER"},
	} {
		if s, tb, ok := EditableSelect(c.in, c.dialect); !ok || s != c.schema || tb != c.table {
			t.Errorf("%s %s: %q %q %v", c.dialect, c.in, s, tb, ok)
		}
	}
}

func TestFindTable(t *testing.T) {
	o := func(schema, name string, k Kind) Object {
		return Object{ObjRef: ObjRef{Schema: schema, Name: name, Kind: k}}
	}
	for _, c := range []struct {
		dialect, schema, name, want string
		objs                        []Object
	}{
		{"postgres", "app", "users", "", []Object{o("app", "Users", KindTable), o("public", "users", KindTable)}}, // the server read public.users
		{"postgres", "", "users", "users", []Object{o("", "Users", KindTable), o("", "users", KindTable)}},
		{"oracle", "HR", "USERS", "", []Object{o("HR", "users", KindTable)}}, {"clickhouse", "", "users", "", []Object{o("", "Users", KindTable)}},
		{"mssql", "dbo", "users", "Users", []Object{o("dbo", "Users", KindTable)}}, {"mysql", "", "USERS", "", []Object{o("", "Users", KindTable), o("", "users", KindTable)}},
		{"sqlite", "", "v", "", []Object{o("", "v", KindView)}},
	} {
		if ref, ok := FindTable(c.objs, c.schema, c.name, c.dialect); ok != (c.want != "") || ok && ref.Name != c.want {
			t.Errorf("%s %s.%s: %+v %v", c.dialect, c.schema, c.name, ref, ok)
		}
	}
}
