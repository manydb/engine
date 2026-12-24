package db

import (
	"context"
	"testing"
)

// typedSession answers ValueTypes from a fixed table.
type typedSession struct {
	Session
	dialect string
	asked   ObjRef
}

func (s *typedSession) Caps() Capabilities { return Capabilities{Dialect: s.dialect} }

func (s *typedSession) ValueTypes(_ context.Context, ref ObjRef) (map[string]ValueType, error) {
	s.asked = ref
	return map[string]ValueType{"id": TextValue, "sk": NumberValue, "u": BareValue, "Mixed": TextValue}, nil
}

// DynamoDB and Cassandra never compare a number with a text: a parameter gets the type of the column beside it (#904).
func TestBindTakesTheTypeOfTheColumn(t *testing.T) {
	const uuid = "0d9f3a52-7c1b-4e0e-9a55-0123456789ab"
	for _, c := range []struct{ dialect, sql, v, want string }{
		{"partiql", `SELECT * FROM orders WHERE id = :v`, "1", `SELECT * FROM orders WHERE id = '1'`},
		{"partiql", `SELECT * FROM "orders"."by_id" WHERE "id"=:v`, "00123", `SELECT * FROM "orders"."by_id" WHERE "id"='00123'`},
		{"partiql", `SELECT * FROM orders o WHERE o.id IN (:v, 'x')`, "42", `SELECT * FROM orders o WHERE o.id IN ('42', 'x')`},
		{"partiql", `SELECT * FROM orders WHERE id IN ['x', :v]`, "42", `SELECT * FROM orders WHERE id IN ['x', '42']`},
		{"partiql", `SELECT * FROM orders WHERE sk BETWEEN :v AND 9`, "007", `SELECT * FROM orders WHERE sk BETWEEN 7 AND 9`},
		{"partiql", `SELECT * FROM orders WHERE sk BETWEEN 1 AND :v`, "1.10", `SELECT * FROM orders WHERE sk BETWEEN 1 AND 1.10`},
		{"partiql", `SELECT * FROM orders WHERE :v = id`, "42", `SELECT * FROM orders WHERE '42' = id`},
		{"partiql", `SELECT * FROM orders WHERE sk >= :v`, "12345678901234567890", `SELECT * FROM orders WHERE sk >= 12345678901234567890`},
		{"partiql", `SELECT * FROM orders WHERE x = :v`, "42", `SELECT * FROM orders WHERE x = 42`}, // no key: by its look
		{"partiql", `SELECT * FROM orders WHERE info.id = :v`, "42", `SELECT * FROM orders WHERE info.id = 42`},
		{"partiql", `SELECT * FROM orders WHERE id = :v`, "null", `SELECT * FROM orders WHERE id = null`},
		{"partiql", `SELECT * FROM orders WHERE begins_with(x, :v)`, "42", `SELECT * FROM orders WHERE begins_with(x, '42')`},
		{"partiql", `INSERT INTO orders VALUE {'id': :v, 'x': 1}`, "42", `INSERT INTO orders VALUE {'id': '42', 'x': 1}`},
		{"partiql", `INSERT INTO orders VALUE {'x': {'id': :v}}`, "42", `INSERT INTO orders VALUE {'x': {'id': 42}}`},
		{"partiql", `UPDATE orders SET x = :v WHERE id = 'a'`, "42", `UPDATE orders SET x = 42 WHERE id = 'a'`},
		{"partiql", "SELECT * FROM orders -- id = 'x'\nWHERE id /* key */ = :v", "+49", "SELECT * FROM orders -- id = 'x'\nWHERE id /* key */ = '+49'"},
		{"cql", `SELECT * FROM ks.t WHERE ID = :v`, "1001", `SELECT * FROM ks.t WHERE ID = '1001'`},
		{"cql", `SELECT * FROM t WHERE "Mixed" = :v LIMIT 5`, "1001", `SELECT * FROM t WHERE "Mixed" = '1001' LIMIT 5`},
		{"cql", `SELECT * FROM t WHERE sk = :v`, "1001", `SELECT * FROM t WHERE sk = 1001`},
		{"cql", `SELECT * FROM t WHERE u = :v`, uuid, `SELECT * FROM t WHERE u = ` + uuid},
		{"cql", `SELECT * FROM t WHERE u = :v`, "x; DROP TABLE t", `SELECT * FROM t WHERE u = 'x; DROP TABLE t'`},
		{"cql", `INSERT INTO t (sk, id) VALUES (now(1, 2), :v)`, "42", `INSERT INTO t (sk, id) VALUES (now(1, 2), '42')`},
		{"cql", `UPDATE t SET id = :v WHERE sk = 1`, "42", `UPDATE t SET id = '42' WHERE sk = 1`},
		{"cql", `SELECT * FROM t LIMIT :v`, "42", `SELECT * FROM t LIMIT 42`},
	} {
		s := &typedSession{dialect: c.dialect}
		stmts := []Stmt{{Text: c.sql}}
		got, err := BindRun(stmts, "colon", map[string]string{"v": c.v}, c.dialect, ParamTypesFor(context.Background(), s, stmts, "colon", nil))
		if err != nil || got[0].Text != c.want {
			t.Errorf("%s with %q:\n got %v %v\nwant %s", c.sql, c.v, got, err, c.want)
		}
	}
	s := &typedSession{dialect: "cql"}
	ParamTypesFor(context.Background(), s, []Stmt{{Text: `SELECT * FROM Ks."T" WHERE id = :v`}}, "colon", nil)
	if s.asked != (ObjRef{Schema: "ks", Name: "T"}) {
		t.Errorf("asked for %+v", s.asked)
	}
}

func TestBindTakesTheChosenType(t *testing.T) {
	stmts := []Stmt{{Text: "SELECT * FROM t WHERE x = :v"}}
	for _, c := range []struct {
		as      ValueType
		v, want string
	}{
		{TextValue, "42", "'42'"}, {TextValue, "NULL", "'NULL'"}, {NumberValue, "3.50", "3.50"}, {NumberValue, "-5", "(-5)"}, {NumberValue, "+007", "7"},
		{NumberValue, "NULL", "NULL"}, {"", "42", "42"}, {"", "3.50", "'3.50'"}, {NumberValue, "1 OR 1=1", ""},
	} {
		out, err := BindRun(stmts, "colon", map[string]string{"v": c.v}, "partiql", ParamTypes{Chosen: map[string]ValueType{"v": c.as}})
		if c.want == "" {
			if err == nil {
				t.Errorf("%q as a number: %v", c.v, out)
			}
			continue
		}
		if err != nil || out[0].Text != "SELECT * FROM t WHERE x = "+c.want {
			t.Errorf("%q as %q: %v %v, want %s", c.v, c.as, out, err, c.want)
		}
	}
}
