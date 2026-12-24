package mongo

import (
	"fmt"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// What each call does was compared with mongosh 2.14. A call it refuses is refused here too; so is an option that this shell
// does not pass on, where mongosh runs the statement without it.
func TestIntegrationShellOptions(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := s.client.Database("manydb").Collection(name)
	const (
		missing = "missing required argument at position 0"
		unknown = "is not supported here"
	)
	bob := `{collation: {locale: "en", strength: 2}}`
	for _, q := range []struct {
		stmt, left string // the _ids of the documents afterwards, with a + for the ones that have a field a
		err        string
	}{
		{"remove({s: 'new'}, true)", "2 3", ""},
		{"remove({s: 'new'}, {justOne: true})", "2 3", ""},
		{"remove({}, true)", "2 3", ""},
		{"remove({s: 'new'}, false)", "3", ""},
		{"remove({s: 'new'}, {justOne: false})", "3", ""},
		{"remove({s: 'new'})", "3", ""},
		{"remove({})", "", ""},
		{"remove({n: 'bob'}, {justOne: true, " + bob[1:] + ")", "2 3", ""},
		{"remove({s: 'new'}, 1)", "1 2 3", "argument 2 must be a document"},
		{"remove({s: 'new'}, {justOne: 1})", "1 2 3", "justOne must be true or false"},
		{"remove({s: 'new'}, {limit: 1})", "1 2 3", "option limit " + unknown},
		{"remove()", "1 2 3", missing},
		{"remove(null)", "1 2 3", missing},
		{"deleteMany()", "1 2 3", missing},
		{"deleteMany(undefined)", "1 2 3", missing},
		{"deleteOne()", "1 2 3", missing},
		{"deleteMany('x')", "1 2 3", "must be a document"},
		{"deleteMany([])", "1 2 3", "must be a document"},
		{"deleteMany({})", "", ""},
		{"deleteOne({})", "2 3", ""},
		{"deleteMany({n: 'bob'}, " + bob + ")", "", ""},
		{"deleteMany({s: 'new'}, {hint: 'nope'})", "1 2 3", "hint"},
		{"deleteMany({s: 'new'}, {limit: 1})", "1 2 3", "option limit " + unknown},
		{"deleteMany({s: 'new'}, {justOne: true})", "1 2 3", "option justOne " + unknown},
		{"deleteMany({s: 'new'}, true)", "1 2 3", "must be a document"},
		{"deleteOne({s: 'new'}, {sort: {_id: -1}})", "1 2 3", "option sort " + unknown},
		{"deleteMany({s: 'new'}, {}, true)", "1 2 3", "at most 2 arguments"},
		{"deleteMany({$expr: {$eq: ['$_id', '$$x']}}, {let: {x: 2}, comment: 'c', maxTimeMS: 5000})", "1 3", ""},

		{"updateMany()", "1 2 3", missing},
		{"updateMany(null, {$set: {a: 1}})", "1 2 3", missing},
		{"updateMany({})", "1 2 3", "(update) is required"},
		{"updateOne({s: 'new'}, {$set: {a: 1}})", "1+ 2 3", ""},
		{"updateMany({n: 'bob'}, {$set: {a: 1}}, " + bob + ")", "1+ 2+ 3+", ""},
		{"updateOne({s: 'new'}, {$set: {a: 1}}, {multi: true})", "1 2 3", "option multi " + unknown},
		{"updateMany({s: 'new'}, {$set: {a: 1}}, {multi: false})", "1 2 3", "option multi " + unknown},
		{"updateOne({_id: 9}, {$set: {a: 1}}, {upsert: true})", "1 2 3 9+", ""},
		{"updateOne({_id: 9}, {$set: {a: 1}}, {upsert: 1})", "1 2 3", "upsert must be true or false"},
		{"updateOne({_id: 9}, {$set: {a: 1}}, true)", "1 2 3", "argument 3 must be a document"},
		{"updateMany({s: 'new'}, {$set: {a: 1}}, false, true)", "1 2 3", "at most 3 arguments"},
		{"updateMany({$expr: {$eq: ['$_id', '$$x']}}, {$set: {a: 1}}, {let: {x: 2}})", "1 2+ 3", ""},
		{"replaceOne()", "1 2 3", missing},
		{"replaceOne({_id: 1})", "1 2 3", "is required"},
		{"replaceOne({_id: 1}, [{$set: {a: 1}}])", "1 2 3", "must be a document"},
		{"replaceOne({_id: 9}, {a: 1}, {upsert: true})", "1 2 3 9+", ""},
		{"replaceOne({_id: 1}, {a: 1}, {new: true})", "1 2 3", "option new " + unknown},

		{"insertOne()", "1 2 3", missing},
		{"insertOne({_id: 9}, {bogus: 1})", "1 2 3", "option bogus " + unknown},
		{"insertOne({_id: 9}, {comment: 'c'})", "1 2 3 9", ""},
		{"insertMany([{_id: 1}, {_id: 10}, {_id: 11}])", "1 2 3", "duplicate key"},
		{"insertMany([{_id: 1}, {_id: 10}, {_id: 11}], {ordered: false})", "1 2 3 10 11", "duplicate key"},
		{"insertMany([{_id: 1}, {_id: 10}], {ordered: 0})", "1 2 3", "ordered must be true or false"},
		{"insert([{_id: 1}, {_id: 10}], {ordered: false})", "1 2 3 10", "duplicate key"},
		{"insert({_id: 9}, {ordered: false})", "1 2 3 9", ""},
		{"insert()", "1 2 3", missing},

		{"createIndex({n: 1}, true)", "1 2 3", "must be a document"},
		{"createIndex({n: 1}, {}, 1)", "1 2 3", "at most 2 arguments"},
		{"dropIndex()", "1 2 3", "one index"},
		{"dropIndex('*')", "1 2 3", "one index"},
		{"drop({writeConcern: {w: 1}})", "1 2 3", "at most 0 arguments"},
		{"renameCollection()", "1 2 3", "must be a string"},

		// not in this shell: refused by name, never taken for something else
		{"update({s: 'new'}, {$set: {a: 1}}, {multi: true})", "1 2 3", "update() is not available"},
		{"findOneAndDelete({})", "1 2 3", "findOneAndDelete() is not available"},
		{"findOneAndUpdate({}, {$set: {a: 1}})", "1 2 3", "findOneAndUpdate() is not available"},
		{"findOneAndReplace({}, {a: 1})", "1 2 3", "findOneAndReplace() is not available"},
		{"findAndModify({remove: true})", "1 2 3", "findAndModify() is not available"},
	} {
		if err := c.Drop(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := c.InsertMany(ctx, []any{bson.D{{Key: "_id", Value: 1}, {Key: "s", Value: "new"}, {Key: "n", Value: "bob"}},
			bson.D{{Key: "_id", Value: 2}, {Key: "s", Value: "new"}, {Key: "n", Value: "Bob"}}, bson.D{{Key: "_id", Value: 3}, {Key: "s", Value: "old"}, {Key: "n", Value: "BOB"}}}); err != nil {
			t.Fatal(err)
		}
		_, err := s.Exec(ctx, "db."+name+"."+q.stmt, 0)
		if q.err == "" && err != nil || q.err != "" && (err == nil || !strings.Contains(err.Error(), q.err)) {
			t.Errorf("%s: error %v, want %q", q.stmt, err, q.err)
		}
		cur, err := c.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatal(err)
		}
		var docs []bson.D
		if err := cur.All(ctx, &docs); err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, d := range docs {
			id, _ := lookup(d, "_id")
			mark := ""
			if _, ok := lookup(d, "a"); ok {
				mark = "+"
			}
			left = append(left, fmt.Sprint(id)+mark)
		}
		if got := strings.Join(left, " "); got != q.left {
			t.Errorf("%s leaves %q, want %q", q.stmt, got, q.left)
		}
	}
}

func TestIntegrationShellReadOptions(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	exec(t, s, ctx, "db."+name+".insertMany([{_id: 1, n: 'bob'}, {_id: 2, n: 'Bob'}, {_id: 3, n: 'BOB'}])", 0)
	bob := `{collation: {locale: "en", strength: 2}}`
	for _, q := range []struct{ stmt, want string }{ // the first column of the rows, or the error
		{"findOne()", "1"},
		{"findOne(undefined, {n: 0}, {sort: {_id: -1}})", "3"},
		{"findOne({}, {}, {sort: {_id: -1}, skip: 1})", "2"},
		{"findOne({_id: {$gt: 1}, n: 'bob'}, {}, " + bob + ")", "2"},
		{"findOne({}, {}, {skip: 'x'})", "must be a whole number"},
		{"findOne(null)", "missing required argument"},
		{"findOne({}, {}, {bogus: 1})", "option bogus is not supported"},
		{"find()", "1 2 3"},
		{"find(null)", "filter must be a document"},
		{"find('x')", "filter must be a document"},
		{"find({}, {}, {sort: {_id: -1}, limit: 1})", "3"},
		{"find({}, {}, {skip: 1, limit: 5})", "2 3"},
		{"find({}, {}, {limit: 1}).limit(2)", "1 2"},
		{"find({}, null, {projection: {_id: 0, n: 1}, limit: 1})", "bob"},
		{"find({n: 'bob'}, {}, " + bob + ")", "1 2 3"},
		{"find({n: 'bob'}, {}, " + bob + ").sort({_id: -1}).skip(1).limit(1)", "2"},
		{"find({n: 'bob'}, {}, " + bob + ").toArray()", "1 2 3"},
		{"find({}, {}, {hint: 'nope'})", "hint"},
		{"find({}, {}, {batchSize: 1})", "1 2 3"},
		{"find({}, {}, {bogus: 1})", "option bogus is not supported"},
		{"find({}, {}, true)", "argument 3 must be a document"},
		{"find().limit('x')", "limit needs a whole number"},
		{"find().limit(NumberInt(1))", "1"},
		{"find().sort({_id: -1}).limit(1).count()", "1"},
		{"find({n: 'bob'}, {}, " + bob + ").count()", "3"},
		{"countDocuments()", "3"},
		{"count({})", "3"},
		{"countDocuments({}, {limit: 1})", "1"},
		{"countDocuments({}, {skip: 1})", "2"},
		{"countDocuments({_id: 9}, {skip: 1})", "0"},
		{"countDocuments({n: 'bob'}, " + bob + ")", "3"},
		{"countDocuments({}, {bogus: 1})", "option bogus is not supported"},
		{"countDocuments(null)", "missing required argument"},
		{"estimatedDocumentCount({bogus: 1})", "at most 0 arguments"},
		{"distinct('n', {}, " + bob + ")", "bob"},
		{"distinct('_id', {n: 'Bob'})", "2"},
		{"distinct('n', {}, {bogus: 1})", "option bogus is not supported"},
		{"aggregate()", "1 2 3"},
		{"aggregate([{$match: {n: 'bob'}}], " + bob + ")", "1 2 3"},
		{"aggregate([{$match: {$expr: {$eq: ['$_id', '$$x']}}}], {let: {x: 2}, allowDiskUse: true, batchSize: 1})", "2"},
		{"aggregate([], {batchSize: 1})", "1 2 3"},
		{"aggregate({$match: {_id: {$gt: 1}}}, {$sort: {_id: -1}})", "3 2"},
		{"aggregate([]).project({_id: 0, n: 1})", "bob Bob BOB"},
		{"aggregate([], {explain: true})", "option explain is not supported"},
		{"aggregate(null)", "nil"},
	} {
		r, err := s.Exec(ctx, "db."+name+"."+q.stmt, 0)
		if err != nil {
			if !strings.Contains(err.Error(), q.want) {
				t.Errorf("%s: %v, want %q", q.stmt, err, q.want)
			}
			continue
		}
		var got []string
		for _, row := range r.Rows {
			got = append(got, fmt.Sprint(row[0]))
		}
		if strings.Join(got, " ") != q.want {
			t.Errorf("%s = %q, want %q", q.stmt, strings.Join(got, " "), q.want)
		}
	}
	for _, stmt := range []string{"db.getCollection()", "db.getSiblingDB().x.find()", "db.createCollection()", "db." + name + "x.createView()", "db.createCollection('" + name + "x', 1)",
		"db.createView('" + name + "x', '" + name + "')", "db.getSiblingDB('manydb_test_none').dropDatabase({w: 1})", "db.runCommand()", "db.runCommand({ping: 1}, {x: 1})"} {
		if _, err := s.Exec(ctx, stmt, 0); err == nil {
			t.Errorf("%s ran", stmt)
		}
	}
}
