package mongo

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/guard"
)

// A masked field must not be readable under another name, and a statement that only uses the names must still show the rest.
func TestIntegrationMaskedFieldsUnderOtherNames(t *testing.T) {
	s, ctx := open(t)
	c := tempColl(t, s, ctx)
	exec(t, s, ctx, `db.`+c+`.insertMany([
		{_id: 1, name: "Ann", email: "ann@x.io", n: 1, contact: {email: "ann@home", city: "Oslo"}, list: [{email: "l@x.io", k: "a"}]},
		{_id: 2, name: "Bob", email: "bob@x.io", n: 2, contact: {email: "bob@home", city: "Rome"}, list: []}])`, 0)
	g, err := guard.Wrap(s, config.Connection{Name: "m", Driver: config.Mongo, Mask: []string{"email"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	run := func(stmt string) string {
		t.Helper()
		stmt = strings.ReplaceAll(stmt, "COLL", c)
		plain := exec(t, s, ctx, stmt, 0)
		r, err := g.Exec(ctx, stmt, 0)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		if len(r.Rows) != len(plain.Rows) || len(r.Docs) != len(plain.Docs) {
			t.Errorf("%s: %d rows, unmasked %d", stmt, len(r.Rows), len(plain.Rows))
		}
		if !strings.Contains(fmt.Sprint(plain), "@") {
			t.Errorf("%s: shows no address without masks either, so it proves nothing: %v", stmt, plain)
		}
		return fmt.Sprint(r.Rows, r.Docs, r.Message)
	}
	for stmt, still := range map[string]string{ // still: what has to stay readable
		`db.COLL.find()`: "Rome",
		`db.COLL.find({email: /ann/}).toArray()[0]`:       "Oslo",
		`db.COLL.findOne().contact`:                       "Oslo",
		`{find: "COLL"}`:                                  "Rome",
		`db.runCommand({find: "COLL"})`:                   "Rome",
		`db.COLL.distinct("contact")`:                     "Oslo",
		`db.COLL.distinct("email")`:                       "made from a masked field",
		`db.COLL.distinct("contact.email")`:               "",
		`{distinct: "COLL", key: "email"}`:                "ok",
		`db.runCommand({distinct: "COLL", key: "email"})`: "ok",
		`db.COLL.find({}, {x: "$email", name: 1})`:        "Bob",
		`db.COLL.findOne().email`:                         "",
		`db.COLL.find().map(d => d.email)`:                "cannot be followed",
		`db.COLL.find().forEach(d => print(d.email))`:     "The statement ran",
		`const d = db.COLL.findOne(); d`:                  "",
		`db.COLL.aggregate([{$group: {_id: "$email", n: {$sum: "$n"}}}, {$sort: {n: 1}}])`:                                "Hidden, because made from a masked field or from what may hold one: _id",
		`db.COLL.aggregate([{$group: {_id: {e: "$email", c: "$contact.city"}}}])`:                                         "Oslo",
		`db.COLL.aggregate([{$group: {_id: null, d: {$push: "$$ROOT"}}}])`:                                                "Rome",
		`db.COLL.aggregate([{$group: {_id: null, d: {$push: {who: "$email", at: "$contact.city"}}}}])`:                    "Rome",
		`db.COLL.aggregate([{$project: {x: "$email", name: 1}}])`:                                                         "Bob",
		`db.COLL.aggregate([{$addFields: {q: {$concat: ["$email", "!"]}}}])`:                                              "Bob",
		`db.COLL.aggregate([{$project: {x: "$email", name: 1}}, {$project: {y: "$x", name: 1}}])`:                         "Bob",
		`db.COLL.aggregate([{$project: {name: 1, x: {$objectToArray: "$contact"}}}])`:                                     "Bob",
		`db.COLL.aggregate([{$project: {name: 1, x: {$map: {input: "$list", as: "l", in: "$$l.email"}}}}])`:               "Bob",
		`db.COLL.aggregate([{$project: {name: 1, x: "$list.email"}}])`:                                                    "Bob",
		`db.COLL.aggregate([{$project: {name: 1, x: {$getField: "email"}}}])`:                                             "Bob",
		`db.COLL.aggregate([{$sort: {email: 1}}, {$project: {name: 1, x: {$meta: "sortKey"}}}])`:                          "Bob",
		`db.COLL.aggregate([{$replaceRoot: {newRoot: {$mergeObjects: ["$contact", {x: "$email"}]}}}])`:                    "Oslo",
		`db.COLL.aggregate([{$facet: {a: [{$sortByCount: "$email"}], b: [{$project: {name: 1}}]}}])`:                      "Bob",
		`db.COLL.aggregate([{$lookup: {from: "COLL", let: {e: "$email"}, pipeline: [{$project: {x: "$$e"}}], as: "o"}}])`: "Bob",
		`db.COLL.aggregate([{$lookup: {from: "COLL", localField: "_id", foreignField: "_id", as: "o"}}])`:                 "Rome",
		`db.COLL.aggregate([{$setWindowFields: {sortBy: {_id: 1}, output: {p: {$shift: {output: "$email", by: 1}}}}}])`:   "Bob",
		`db.COLL.aggregate([{$bucketAuto: {groupBy: "$email", buckets: 1, output: {c: {$push: "$contact.city"}}}}])`:      "Oslo",
		`{findAndModify: "COLL", query: {_id: 1}, update: {$set: {n: 1}}, fields: {x: "$email", name: 1}}`:                "Ann",
	} {
		if got := run(stmt); strings.Contains(got, "@") || !strings.Contains(got, still) {
			t.Errorf("%s: want no address, but %q in\n%s", stmt, still, got)
		}
	}
	if r, err := g.Exec(ctx, `db.`+c+`.aggregate([{$group: {_id: "$name", n: {$sum: 1}}}])`, 0); err != nil || r.Message != "" || strings.Contains(fmt.Sprint(r), guard.Masked) {
		t.Errorf("a statement without masked fields: %+v %v", r, err)
	}
}
