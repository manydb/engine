package db

import (
	"reflect"
	"testing"
)

func TestSplitMongoFunctionBodies(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"db.a.find().forEach(d => { d.n = 1; db.b.insertOne(d); }); db.b.find()", []string{"db.a.find().forEach(d => { d.n = 1; db.b.insertOne(d); })", "db.b.find()"}},
		{"x); db.b.find()", []string{"x)", "db.b.find()"}},
		// a regex after return or ) is not recognised: its brackets must neither glue nor cut statements
		{"db.a.find().forEach(function (d) { if (d.t) return /^\\[/.test(d.t) });\ndb.b.deleteMany({})", []string{"db.a.find().forEach(function (d) { if (d.t) return /^\\[/.test(d.t) })", "db.b.deleteMany({})"}},
		{"db.a.find().forEach(d => { return /[(]/.test(d) }); db.b.drop(); db.c.find().forEach(d => { return /[)]/.test(d) })", []string{"db.a.find().forEach(d => { return /[(]/.test(d) })", "db.b.drop()", "db.c.find().forEach(d => { return /[)]/.test(d) })"}},
		{"db.a.find().forEach(d => { if (d) return /\\}\\)/.test(d); db.b.drop(); }); db.c.find()", []string{"db.a.find().forEach(d => { if (d) return /\\}\\)/.test(d); db.b.drop(); })", "db.c.find()"}},
		{"for (let i = 0; i < 3; i++) db.a.insertOne({i: i/2}); db.b.find()", []string{"for (let i = 0; i < 3; i++) db.a.insertOne({i: i/2})", "db.b.find()"}},
		{`{find: "a", filter: {n: 4/2}}; db.b.find()`, []string{`{find: "a", filter: {n: 4/2}}`, "db.b.find()"}},
		{"db.a.find().forEach(d => { f(; db.b.deleteMany({}); })", []string{"db.a.find().forEach(d => { f(; db.b.deleteMany({}); })"}}, // broken: no part of it runs alone
	} {
		var got []string
		for _, s := range Split("mongo", c.in) {
			got = append(got, s.Text)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q:\n got  %q\n want %q", c.in, got, c.want)
		}
	}
}
