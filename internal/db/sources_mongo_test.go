package db

import (
	"slices"
	"strings"
	"testing"
)

func TestMongoResultSources(t *testing.T) {
	masked := func(p string) bool { return slices.Contains(strings.Split(p, "."), "email") }
	for stmt, want := range map[string]string{
		// what stands under its own name is not listed
		`db.c.find()`: "",
		`db.c.find({email: /x/}, {email: 1, name: 1}).sort({email: 1}).limit(3)`: "",
		`db.c.find({at: {$gt: new Date(Date.now() - 864e5)}}).toArray()[0]`:      "",
		`db.c.find({_id: db.o.findOne({n: 1}).customer_id})`:                     "",
		`db.getSiblingDB("x").getCollection("c").findOne({}, {email: 0})`:        "",
		`db.a.b.find().count()`:                            "",
		`db.c.find({email: "a"}).itcount()`:                "",
		`db.c.findOne().name`:                              "",
		`db.c.distinct("name")`:                            "",
		`db.c.insertOne({email: "a"})`:                     "",
		`db.c.updateMany({}, {$set: {x: 1}}); db.c.find()`: "",
		`show collections`:                                 "",
		`use other-db;`:                                    "",
		`{find: "c"}`:                                      "",
		`{"ping": 1}`:                                      "",
		`{findAndModify: "c", query: {_id: 1}, update: {$set: {x: 1}}}`: "",
		`db.c.aggregate()`: "",
		`db.c.aggregate([{$match: {email: "a"}}, {$sort: {email: 1}}, {$project: {email: 1, name: 1, n: {$add: ["$total", 1]}}}])`: "",
		`db.c.aggregate([{$group: {_id: "$status", n: {$sum: 1}, docs: {$push: "$$ROOT"}, first: {$first: "$address"}}}])`:         "",
		`db.c.aggregate([{$group: {_id: {email: "$email", s: "$status"}, n: {$sum: 1}}}])`:                                         "",
		`db.c.aggregate([{$lookup: {from: "o", localField: "email", foreignField: "email", as: "o"}}, {$unwind: "$o"}])`:           "",
		`db.c.aggregate({$match: {a: 1}}, {$count: "n"})`:                                                                          "",
		`db.c.aggregate([{$group: {_id: "$email"}}, {$count: "n"}])`:                                                               "",
		`db.c.aggregate([{$project: {x: {$literal: "$email"}, id: {$toString: "$_id"}, s: {$meta: "textScore"}}}])`:                "",
		`db.c.aggregate([{$replaceRoot: {newRoot: "$address"}}])`:                                                                  "",

		// other names
		`db.c.distinct("email")`:                                                             "*",
		`db.c.distinct("contact.email")`:                                                     "*",
		`db["c"].distinct("e" + "mail")`:                                                     "?",
		`{distinct: "c", key: "email"}`:                                                      "values",
		`db.runCommand({distinct: "c", key: "email"})`:                                       "values",
		`db.runCommand({distinct: "c", key: "email"}).values`:                                "*",
		`db.runCommand({aggregate: "c", pipeline: [{$group: {_id: "$email"}}], cursor: {}})`: "cursor.firstBatch._id",
		`db.runCommand({aggregate: "c", pipeline: [{$group: {_id: "$email"}}], cursor: {}}).cursor.firstBatch`:       "_id",
		`{aggregate: "c", pipeline: [{$group: {_id: "$email"}}], cursor: {}}`:                                        "_id",
		`{find: "c", projection: {x: "$email"}}`:                                                                     "x",
		`{findAndModify: "c", query: {}, remove: true, fields: {x: "$email"}}`:                                       "value.x",
		`db.c.find({}, {x: "$email"})`:                                                                               "x",
		`db.c.find({}, null, {projection: {x: "$email"}})`:                                                           "x",
		`db.c.find().project({x: {$toUpper: "$email"}})`:                                                             "x",
		`db.c.findOne().email`:                                                                                       "*",
		`db.c.findOne()["email"]`:                                                                                    "*",
		`db.c.aggregate([{$group: {_id: "$email"}}])`:                                                                "_id",
		`db.c.aggregate([{$group: {_id: {e: "$email", s: "$status"}}}])`:                                             "_id.e",
		`db.c.aggregate([{$group: {_id: {e: "$email", s: "$status"}}}, {$project: {s: "$_id.s", all: "$_id"}}])`:     "_id.e all",
		`db.c.aggregate([{$group: {_id: null, l: {$push: {e: "$email", n: "$name"}}, m: {$max: "$email"}}}])`:        "l.e m",
		`db.c.aggregate([{$project: {x: "$email"}}, {$addFields: {y: "$x"}}, {$set: {z: {$concat: ["$y", "!"]}}}])`:  "x y z",
		`db.c.aggregate([{$project: {x: "$$ROOT.email", y: "$$CURRENT.email", z: "$contact.email"}}])`:               "x y z",
		`db.c.aggregate([{$project: {x: {$getField: "email"}}}])`:                                                    "x",
		`db.c.aggregate([{$project: {x: {$getField: {field: {$concat: ["em", "ail"]}, input: "$$ROOT"}}}}])`:         "x",
		`db.c.aggregate([{$project: {x: {$objectToArray: "$$ROOT"}}}])`:                                              "x",
		`db.c.aggregate([{$project: {x: {$toString: "$address"}}}])`:                                                 "x",
		`db.c.aggregate([{$project: {x: {$function: {body: "f", args: ["$name"], lang: "js"}}}}])`:                   "x",
		`db.c.aggregate([{$project: {x: {$map: {input: "$people", as: "p", in: "$$p.email"}}}}])`:                    "x",
		`db.c.aggregate([{$project: {x: {$let: {vars: {v: "$email"}, in: "$$v"}}}}])`:                                "x",
		`db.c.aggregate([{$sort: {email: 1}}, {$project: {x: {$meta: "sortKey"}}}])`:                                 "x",
		`db.c.aggregate([{$sortByCount: "$email"}])`:                                                                 "_id",
		`db.c.aggregate([{$bucketAuto: {groupBy: "$email", buckets: 2, output: {f: {$first: "$email"}}}}])`:          "_id f",
		`db.c.aggregate([{$facet: {a: [{$sortByCount: "$email"}], b: [{$count: "n"}]}}])`:                            "a._id",
		`db.c.aggregate([{$facet: {a: [{$sortByCount: "$email"}]}}]).toArray()[0].a`:                                 "_id",
		`db.c.aggregate([{$unionWith: {coll: "o", pipeline: [{$project: {x: "$email"}}]}}])`:                         "x",
		`db.c.aggregate([{$lookup: {from: "o", pipeline: [{$project: {x: "$email"}}], as: "o"}}])`:                   "o.x",
		`db.c.aggregate([{$lookup: {from: "o", let: {e: "$email"}, pipeline: [{$project: {x: "$$e"}}], as: "o"}}])`:  "o",
		`db.c.aggregate([{$replaceRoot: {newRoot: {$mergeObjects: ["$address", {x: "$email"}]}}}])`:                  "x",
		`db.c.aggregate([{$replaceWith: {$arrayToObject: [["x", "$email"]]}}])`:                                      "*",
		`db.c.aggregate([{$setWindowFields: {sortBy: {_id: 1}, output: {p: {$shift: {output: "$email", by: 1}}}}}])`: "p",
		`db.c.aggregate([{$fill: {output: {x: {value: "$email"}}}}])`:                                                "x",

		// not followed
		`db.c.find().map(d => d.email)`:                        "?",
		`db.c.find().forEach(d => print(d.email))`:             "?",
		`print(db.c.findOne().email)`:                          "?",
		`const d = db.c.findOne(); d`:                          "?",
		`JSON.stringify(db.c.findOne())`:                       "?",
		`db.c.findOne().email.length`:                          "*",
		`db.c.findOne()[k]`:                                    "?",
		`db.c.insertOne({x: db.c.findOne().email})`:            "?",
		`db.c.find({}, p)`:                                     "?",
		`db.c.aggregate(p)`:                                    "?",
		`db.c.aggregate([{["$pro" + "ject"]: {x: "$email"}}])`: "?",
		`db.c.aggregate([{$newStage: {}}])`:                    "?",
		`{currentOp: 1}`:                                       "?",
		`{distinct: "c", key: "name", key: "email"}`:           "?",
		`db.c.find(`:                                           "?",
	} {
		src := MongoResultSources(stmt, masked)
		slices.Sort(src.Paths)
		got := strings.Join(src.Paths, " ")
		if src.Lost {
			got = "?"
		} else if src.All {
			got = "*"
		}
		if got != want {
			t.Errorf("%s: %q, want %q", stmt, got, want)
		}
	}
}
