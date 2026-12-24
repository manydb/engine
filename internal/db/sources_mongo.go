// sources_mongo.go: Which values of a MongoDB statement's result are made of a masked field but stand under another name.
// The counterpart of ResultSources for pipelines, distinct and the shell.

package db

import (
	"regexp"
	"slices"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
)

// MongoSources says where the result of stmt can hold a masked value under a name of its own. masked tells whether a
// field path is masked by its name; what stands under such a name is not listed.
type MongoSources struct {
	Paths []string // dotted paths in the result, through lists: the value and everything below it
	All   bool     // the whole result
	Lost  bool     // All, because the statement is a script or holds something that is not followed
}

// MongoResultSources follows masked fields through stmt. What it does not know counts as masked: a value is only left
// out when it is certain where it comes from.
// shortcut: a view or a collection that was filled under other names is not looked up, like a view in SQL.
func MongoResultSources(stmt string, masked func(path string) bool) (out MongoSources) {
	lost := MongoSources{All: true, Lost: true}
	if mongoWord.MatchString(stmt) {
		return MongoSources{}
	}
	if longChain(stmt) {
		return lost
	}
	defer func() { // a parser panic is "not known"
		if recover() != nil {
			out = lost
		}
	}()
	f := mongoFollow{masked: masked}
	if t := strings.TrimSpace(stmt); strings.HasPrefix(t, "{") { // the driver sends it as a command
		prg, err := goja.Parse("", "("+strings.TrimSuffix(t, ";")+"\n)")
		if err != nil || len(prg.Body) != 1 {
			return lost
		}
		st, isExpr := prg.Body[0].(*ast.ExpressionStatement)
		if !isExpr {
			return lost
		}
		res, ok := f.command(st.Expression, "")
		if !ok {
			return lost
		}
		return res
	}
	prg, err := goja.Parse("", stmt)
	if err != nil {
		return lost
	}
	for _, st := range prg.Body { // the last one is the result; the others must not change what it means
		switch x := st.(type) {
		case *ast.EmptyStatement:
		case *ast.ExpressionStatement:
			v, ok := f.chain(x.Expression)
			if !ok {
				return lost
			}
			out = v.src
		default:
			return lost
		}
	}
	return out
}

var (
	mongoWord = regexp.MustCompile(`(?i)^\s*(show|use)\s+[^\s;]+\s*;?\s*$`)

	// commands whose reply holds no value of a document under another name
	mongoNoValues = wordSet(`ping buildInfo hello isMaster ismaster serverStatus dbStats dbstats collStats collstats listCollections listDatabases
		listIndexes count create createIndexes drop dropIndexes dropDatabase insert update delete explain collMod renameCollection
		connectionStatus hostInfo getParameter setParameter validate compact killOp killCursors endSessions usersInfo rolesInfo
		createUser updateUser dropUser createRole updateRole dropRole grantRolesToUser revokeRolesFromUser`)
	// methods of a collection and of db whose answer is a count, names, or what was written
	mongoCounts = wordSet(`getName countDocuments count estimatedDocumentCount getIndexes`)
	mongoWrites = wordSet(`insert insertOne insertMany updateOne updateMany replaceOne deleteOne deleteMany remove createIndex dropIndex drop
		renameCollection getCollectionNames createCollection createView dropDatabase`)
	mongoSame = wordSet(`sort limit skip pretty toArray next slice reverse at`) // the same documents

	// stages that leave the names of the fields as they are
	mongoKeepStage = wordSet(`$match $sort $limit $skip $sample $unset $unwind $densify $redact $out $merge $search $vectorSearch`)
	// operators whose result is a plain value, or their operand with the names inside it unchanged
	mongoOps = wordSet(`$abs $acos $acosh $add $addToSet $allElementsTrue $and $anyElementTrue $arrayElemAt $arrayToObject $asin $asinh $atan
		$atan2 $atanh $avg $binarySize $bitAnd $bitNot $bitOr $bitXor $bottom $bottomN $bsonSize $ceil $cmp $concat $concatArrays $cond $cos $cosh
		$count $covariancePop $covarianceSamp $dateAdd $dateDiff $dateFromParts $dateFromString $dateSubtract $dateToParts $dateToString
		$dateTrunc $dayOfMonth $dayOfWeek $dayOfYear $degreesToRadians $denseRank $derivative $divide $documentNumber $eq $exp $expMovingAvg
		$filter $first $firstN $floor $gt $gte $hour $ifNull $in $indexOfArray $indexOfBytes $indexOfCP $integral $isArray $isNumber
		$isoDayOfWeek $isoWeek $isoWeekYear $last $lastN $let $linearFill $ln $locf $log $log10 $lt $lte $ltrim $map $max $maxN $median
		$mergeObjects $millisecond $min $minN $minute $mod $month $multiply $ne $not $or $percentile $pow $push $radiansToDegrees $rand
		$range $rank $reduce $regexFind $regexFindAll $regexMatch $replaceAll $replaceOne $reverseArray $round $rtrim $sampleRate $second
		$setDifference $setEquals $setField $setIntersection $setIsSubset $setUnion $shift $sin $sinh $size $slice $sortArray $split
		$sqrt $stdDevPop $stdDevSamp $strLenBytes $strLenCP $strcasecmp $substr $substrBytes $substrCP $subtract $sum $switch $tan $tanh $toBool
		$toDate $toDecimal $toDouble $toInt $toLong $toLower $toObjectId $toUpper $top $topN $trim $trunc $tsIncrement $tsSecond $type
		$unsetField $week $year $zip`)
	mongoMeta     = wordSet(`textScore searchScore vectorSearchScore geoNearDistance geoNearPoint randVal recordId`) // the others return field values
	mongoVars     = wordSet(`NOW CLUSTER_TIME REMOVE DESCEND PRUNE KEEP USER_ROLES`)
	mongoConstant = wordSet(`Date Math Number String Boolean parseInt parseFloat undefined NaN Infinity`)
)

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

type mongoFollow struct{ masked func(string) bool }

// hidden: the value at path is masked, is made of a masked one, or has one below it that would lose its place.
func (f mongoFollow) hidden(in MongoSources, path string) bool {
	if in.All || f.masked(path) {
		return true
	}
	return slices.ContainsFunc(in.Paths, func(p string) bool {
		return p == path || strings.HasPrefix(p, path+".") || strings.HasPrefix(path, p+".")
	})
}

func (s *MongoSources) add(path string) {
	if path == "" {
		s.All = true
	} else if !slices.Contains(s.Paths, path) {
		s.Paths = append(s.Paths, path)
	}
}

// under adds what sub has, seen from the document that holds it at path.
func (s *MongoSources) under(path string, sub MongoSources) {
	if sub.All {
		s.add(path)
	}
	for _, p := range sub.Paths {
		s.add(mongoJoin(path, p))
	}
}

func mongoJoin(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

type mongoField struct {
	key string
	val ast.Expression
}

// mongoFields are the members of an object literal, not ok when a name or a part of it is only known when it runs.
func mongoFields(e ast.Expression) (out []mongoField, ok bool) {
	o, ok := e.(*ast.ObjectLiteral)
	if !ok {
		return nil, false
	}
	for _, p := range o.Value {
		k, ok := p.(*ast.PropertyKeyed)
		if !ok || k.Computed || k.Kind != ast.PropertyKindValue {
			return nil, false
		}
		switch n := k.Key.(type) {
		case *ast.StringLiteral:
			out = append(out, mongoField{n.Value.String(), k.Value})
		case *ast.NumberLiteral:
			out = append(out, mongoField{n.Literal, k.Value})
		default:
			return nil, false
		}
	}
	return out, true
}

func mongoText(e ast.Expression) (string, bool) {
	s, ok := e.(*ast.StringLiteral)
	if !ok {
		return "", false
	}
	return s.Value.String(), true
}

// ref says whether "$field", "$$ROOT.field" or "$$variable.field" can be a masked value. What a variable of $let, $map or
// $lookup stands for is judged where it gets its value.
func (f mongoFollow) ref(in MongoSources, s string) bool {
	path, ok := strings.CutPrefix(s, "$")
	if !ok {
		return false
	}
	name, isVar := strings.CutPrefix(path, "$")
	if !isVar {
		return f.hidden(in, path)
	}
	name, path, _ = strings.Cut(name, ".")
	switch {
	case (name == "ROOT" || name == "CURRENT") && path == "":
		return in.All || len(in.Paths) > 0
	case name == "ROOT" || name == "CURRENT":
		return f.hidden(in, path)
	case mongoVars[name]:
		return false
	case name == "" || name[0] >= 'A' && name[0] <= 'Z':
		return true
	}
	return path != "" && f.masked(path)
}

// expr says whether the value of an aggregation expression can hold a masked value that its own names do not hide.
func (f mongoFollow) expr(in MongoSources, e ast.Expression) bool {
	switch x := e.(type) {
	case nil, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral, *ast.RegExpLiteral:
		return false
	case *ast.StringLiteral:
		return f.ref(in, x.Value.String())
	case *ast.UnaryExpression:
		_, number := x.Operand.(*ast.NumberLiteral)
		return !number
	case *ast.CallExpression, *ast.NewExpression: // ObjectId(...), new Date(...)
		return !MongoPlainValue(x)
	case *ast.ArrayLiteral:
		return slices.ContainsFunc(x.Value, func(v ast.Expression) bool { return f.expr(in, v) })
	}
	fields, ok := mongoFields(e)
	if !ok {
		return true
	}
	return slices.ContainsFunc(fields, func(m mongoField) bool {
		if strings.HasPrefix(m.key, "$") {
			return f.operator(in, m.key, m.val)
		}
		return f.expr(in, m.val)
	})
}

func (f mongoFollow) operator(in MongoSources, op string, arg ast.Expression) bool {
	switch op {
	case "$literal":
		return false
	case "$meta":
		s, ok := mongoText(arg)
		return !ok || !mongoMeta[s]
	case "$getField":
		field := arg
		if fields, ok := mongoFields(arg); ok {
			for _, m := range fields {
				if m.key == "field" {
					field = m.val
				} else if f.expr(in, m.val) {
					return true
				}
			}
		}
		s, ok := mongoText(field)
		return !ok || strings.HasPrefix(s, "$") || f.hidden(in, s)
	case "$toString", "$convert": // an object becomes text with its masked fields in it, on servers that can do that
		if fields, ok := mongoFields(arg); ok && op == "$convert" {
			for _, m := range fields {
				if m.key == "input" {
					arg = m.val
				}
			}
		}
		s, ok := mongoText(arg)
		return !ok || f.ref(in, s) || s != "_id" && !strings.HasSuffix(s, "._id") && s != "$_id"
	}
	return !mongoOps[op] || f.expr(in, arg)
}

// assign notes in out what e puts at path of the new document.
func (f mongoFollow) assign(in MongoSources, path string, e ast.Expression, out *MongoSources) {
	if path != "" && f.masked(path) {
		return // hidden by its name
	}
	if s, ok := mongoText(e); ok && path == "" && (s == "$$ROOT" || s == "$$CURRENT") {
		out.under("", in)
		return
	}
	if fields, ok := mongoFields(e); ok {
		if len(fields) == 1 {
			switch m := fields[0]; m.key {
			case "$push", "$addToSet", "$first", "$last":
				if _, ok := m.val.(*ast.ObjectLiteral); ok {
					f.assign(in, path, m.val, out)
					return
				}
			case "$mergeObjects":
				if list, ok := m.val.(*ast.ArrayLiteral); ok {
					for _, v := range list.Value {
						f.assign(in, path, v, out)
					}
					return
				}
			}
		}
		if !slices.ContainsFunc(fields, func(m mongoField) bool { return strings.HasPrefix(m.key, "$") }) {
			for _, m := range fields {
				f.assign(in, mongoJoin(path, m.key), m.val, out)
			}
			return
		}
	}
	if f.expr(in, e) {
		out.add(path)
	}
}

// projection is assign for the second argument of find and for $project: what is only kept or left out is no expression.
func (f mongoFollow) projection(in MongoSources, e ast.Expression) MongoSources {
	out := in
	out.Paths = slices.Clone(in.Paths)
	switch e.(type) {
	case nil, *ast.NullLiteral:
		return out
	}
	fields, ok := mongoFields(e)
	if !ok {
		return MongoSources{All: true, Lost: true}
	}
	for _, m := range fields {
		if inner, ok := mongoFields(m.val); ok && len(inner) == 1 && inner[0].key == "$elemMatch" {
			continue // a part of the field's own list
		}
		f.assign(in, m.key, m.val, &out)
	}
	return out
}

func (f mongoFollow) pipeline(in MongoSources, e ast.Expression) MongoSources {
	list, ok := e.(*ast.ArrayLiteral)
	if !ok {
		return MongoSources{All: true, Lost: true}
	}
	return f.stages(in, list.Value)
}

func (f mongoFollow) stages(in MongoSources, list []ast.Expression) MongoSources {
	for _, st := range list {
		fields, ok := mongoFields(st)
		if !ok || len(fields) != 1 {
			return MongoSources{All: true, Lost: true}
		}
		if in, ok = f.stage(in, fields[0].key, fields[0].val); !ok {
			return MongoSources{All: true, Lost: true}
		}
	}
	return in
}

func (f mongoFollow) stage(in MongoSources, name string, arg ast.Expression) (out MongoSources, ok bool) {
	if mongoKeepStage[name] {
		return in, true
	}
	switch name {
	case "$indexStats", "$collStats", "$count":
		return out, true
	case "$project":
		return f.projection(in, arg), true
	case "$replaceWith":
		f.assign(in, "", arg, &out)
		return out, true
	case "$sortByCount":
		if f.expr(in, arg) {
			out.add("_id")
		}
		return out, true
	case "$documents":
		list, ok := arg.(*ast.ArrayLiteral)
		if ok {
			for _, d := range list.Value {
				f.assign(in, "", d, &out)
			}
		}
		return out, ok
	case "$unionWith":
		out.under("", in)
		if _, ok := mongoText(arg); ok {
			return out, true
		}
	}
	fields, ok := mongoFields(arg)
	if !ok {
		return out, false
	}
	at := func(key string) ast.Expression {
		for _, m := range fields {
			if m.key == key {
				return m.val
			}
		}
		return nil
	}
	switch name {
	case "$addFields", "$set":
		out.under("", in)
		f.assign(in, "", arg, &out)
	case "$group":
		for _, m := range fields {
			f.assign(in, m.key, m.val, &out)
		}
	case "$replaceRoot":
		f.assign(in, "", at("newRoot"), &out)
	case "$bucket", "$bucketAuto":
		if f.expr(in, at("groupBy")) {
			out.add("_id")
		}
		if o := at("output"); o != nil {
			f.assign(in, "", o, &out)
		}
	case "$setWindowFields":
		out.under("", in)
		f.assign(in, "", at("output"), &out)
	case "$fill":
		out.under("", in)
		o, ok := mongoFields(at("output"))
		if !ok {
			return out, false
		}
		for _, m := range o { // {field: {value: expression}} or {field: {method: "locf"}}
			if !f.masked(m.key) && f.expr(in, m.val) {
				out.add(m.key)
			}
		}
	case "$facet":
		for _, m := range fields {
			out.under(m.key, f.pipeline(in, m.val))
		}
	case "$unionWith":
		if p := at("pipeline"); p != nil {
			out.under("", f.pipeline(MongoSources{}, p))
		}
	case "$graphLookup":
		out = in
	case "$lookup":
		out.under("", in)
		as, ok := mongoText(at("as"))
		if !ok {
			return out, false
		}
		if l := at("let"); l != nil && f.expr(in, l) {
			out.add(as)
		}
		if p := at("pipeline"); p != nil {
			out.under(as, f.pipeline(MongoSources{}, p))
		}
	case "$geoNear": // the place itself, or how far it is
		out.under("", in)
		if key, ok := mongoText(at("key")); !ok || f.hidden(in, key) {
			for _, k := range []string{"distanceField", "includeLocs"} {
				if p, ok := mongoText(at(k)); ok {
					out.add(p)
				} else if at(k) != nil {
					return out, false
				}
			}
		}
	default:
		return out, false
	}
	return out, true
}

// command follows a command document; reply is where its documents stand in what is shown: "" for the documents themselves.
func (f mongoFollow) command(e ast.Expression, reply string) (out MongoSources, ok bool) {
	fields, ok := mongoFields(e)
	if !ok || len(fields) == 0 {
		return out, false
	}
	seen := map[string]ast.Expression{}
	for _, m := range fields {
		if _, twice := seen[m.key]; twice {
			return out, false
		}
		seen[m.key] = m.val
	}
	switch name := fields[0].key; {
	case mongoNoValues[name]:
		return out, true
	case name == "find" || name == "aggregate":
		sub := f.projection(out, seen["projection"])
		if name == "aggregate" {
			sub = f.pipeline(out, seen["pipeline"])
		}
		if sub.Lost {
			return out, false
		}
		out.under(reply, sub)
	case strings.EqualFold(name, "findAndModify"):
		if _, stages := seen["update"].(*ast.ArrayLiteral); stages {
			return out, false
		}
		out.under("value", f.projection(out, seen["fields"]))
	case name == "distinct":
		if key, ok := mongoText(seen["key"]); !ok || f.masked(key) {
			out.add("values")
		}
	default:
		return out, false
	}
	return out, true
}

type mongoLink int

const (
	mongoDB mongoLink = iota
	mongoColl
	mongoDocs // a cursor, documents, or a value taken from them
)

type mongoValue struct {
	kind mongoLink
	src  MongoSources
}

// chain follows db.coll.method(...).method(...)[0].field. Everything else is JavaScript, which can do anything with a value.
func (f mongoFollow) chain(e ast.Expression) (v mongoValue, ok bool) {
	var left ast.Expression
	var name string
	switch x := e.(type) {
	case *ast.Identifier:
		return v, x.Name.String() == "db"
	case *ast.DotExpression:
		left, name = x.Left, x.Identifier.Name.String()
	case *ast.BracketExpression:
		if _, index := x.Member.(*ast.NumberLiteral); index {
			v, ok = f.chain(x.Left)
			return v, ok && v.kind == mongoDocs
		}
		if name, ok = mongoText(x.Member); !ok {
			return v, false
		}
		left = x.Left
	case *ast.CallExpression:
		return f.call(x)
	default:
		return v, false
	}
	if v, ok = f.chain(left); !ok {
		return v, false
	}
	if v.kind != mongoDocs {
		return mongoValue{kind: mongoColl}, true
	}
	in := v.src
	v.src = MongoSources{All: in.All || f.masked(name)}
	for _, p := range in.Paths { // seen from the member
		if p == name || strings.HasPrefix(name, p+".") {
			v.src.All = true
		} else if rest, ok := strings.CutPrefix(p, name+"."); ok {
			v.src.Paths = append(v.src.Paths, rest)
		}
	}
	return v, true
}

func (f mongoFollow) call(x *ast.CallExpression) (v mongoValue, ok bool) {
	dot, ok := x.Callee.(*ast.DotExpression)
	if !ok {
		return v, false
	}
	if v, ok = f.chain(dot.Left); !ok {
		return v, false
	}
	name := dot.Identifier.Name.String()
	arg := func(i int) ast.Expression {
		if i < len(x.ArgumentList) {
			return x.ArgumentList[i]
		}
		return nil
	}
	for _, a := range x.ArgumentList {
		if !mongoQuiet(a, !mongoWrites[name]) {
			return v, false
		}
	}
	on := v.kind
	v = mongoValue{kind: mongoDocs, src: v.src}
	switch {
	case on == mongoDB && name == "getSiblingDB":
		v.kind = mongoDB
	case on == mongoDB && name == "getCollection":
		v.kind = mongoColl
	case on == mongoDB && (name == "runCommand" || name == "adminCommand"):
		v.src, ok = f.command(arg(0), "cursor.firstBatch")
		return v, ok
	case on != mongoDocs && (mongoCounts[name] || mongoWrites[name]):
	case on == mongoColl && (name == "find" || name == "findOne"):
		v.src = f.projection(v.src, arg(1))
		if arg(2) != nil {
			opts, ok := mongoFields(arg(2))
			if !ok {
				return v, false
			}
			for _, o := range opts {
				if o.key == "projection" {
					v.src = f.projection(v.src, o.val)
				}
			}
		}
	case on == mongoColl && name == "aggregate":
		if _, list := arg(0).(*ast.ArrayLiteral); list {
			v.src = f.pipeline(v.src, arg(0))
		} else {
			v.src = f.stages(v.src, x.ArgumentList)
		}
	case on == mongoColl && name == "distinct":
		key, isText := mongoText(arg(0))
		v.src = MongoSources{All: !isText || f.masked(key), Lost: !isText}
	case on == mongoDocs && mongoSame[name]:
	case on == mongoDocs && (name == "project" || name == "projection"):
		v.src = f.projection(v.src, arg(0))
	case on == mongoDocs && (name == "count" || name == "itcount" || name == "hasNext"):
		v.src = MongoSources{}
	default:
		return v, false
	}
	return v, !v.src.Lost
}

// mongoQuiet: an argument that only computes a value: no function, assignment or print. withDB allows a query inside
// it, as in find({_id: db.a.findOne().b}); not for a write, whose answer can repeat its arguments.
func mongoQuiet(e ast.Expression, withDB bool) bool {
	all := func(es ...ast.Expression) bool {
		return !slices.ContainsFunc(es, func(e ast.Expression) bool { return !mongoQuiet(e, withDB) })
	}
	switch x := e.(type) {
	case nil, *ast.StringLiteral, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral, *ast.RegExpLiteral:
		return true
	case *ast.Identifier:
		n := x.Name.String()
		return mongoHelpers[n] || mongoConstant[n] || withDB && n == "db"
	case *ast.DotExpression:
		return x.Identifier.Name != "constructor" && all(x.Left)
	case *ast.BracketExpression:
		_, index := x.Member.(*ast.NumberLiteral)
		return index && all(x.Left)
	case *ast.CallExpression:
		return all(x.Callee) && all(x.ArgumentList...)
	case *ast.NewExpression:
		return all(x.Callee) && all(x.ArgumentList...)
	case *ast.UnaryExpression:
		return !x.Postfix && (x.Operator == token.MINUS || x.Operator == token.PLUS || x.Operator == token.NOT) && all(x.Operand)
	case *ast.BinaryExpression:
		return all(x.Left, x.Right)
	case *ast.ConditionalExpression:
		return all(x.Test, x.Consequent, x.Alternate)
	case *ast.TemplateLiteral:
		return x.Tag == nil && all(x.Expressions...)
	case *ast.ArrayLiteral:
		return all(x.Value...)
	case *ast.ObjectLiteral:
		for _, p := range x.Value {
			k, ok := p.(*ast.PropertyKeyed)
			if !ok || k.Kind != ast.PropertyKindValue || !all(k.Value) || k.Computed && !all(k.Key) {
				return false
			}
		}
		return true
	}
	return false
}
