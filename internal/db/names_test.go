package db

import "testing"

func TestNameWhatWasRead(t *testing.T) {
	res := func(schema, name string) *Result {
		return &Result{From: &ObjRef{Schema: schema, Name: name, Kind: KindTable}}
	}
	pg := Capabilities{Dialect: "postgres"}
	for _, c := range []struct {
		in, want string
		res      *Result
	}{
		{"SELECT * FROM T -- mine", `SELECT * FROM "s 2"."t" -- mine`, res("s 2", "t")},
		{`select t.id, v from /* x */ "t" where v = 'from t' order by 1;`, `select t.id, v from /* x */ "s2"."t" where v = 'from t' order by 1;`, res("s2", "t")},
		{"select * from t as x", `select * from "s2"."t" as x`, res("s2", "t")},
		{"select * from public.t", "select * from public.t", res("public", "t")},
		{"select * from v", "select * from v", res("s2", "t")}, // a view: not the table by that name
		{"select * from t join u using (id)", "select * from t join u using (id)", res("s2", "t")},
		{"select * from t", "select * from t", &Result{}}, {"select * from t", "select * from t", nil},
	} {
		if got := NameWhatWasRead(c.in, c.res, pg); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.in, got, c.want)
		}
	}
}
