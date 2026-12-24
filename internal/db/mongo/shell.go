package mongo

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"manydb/internal/db"
)

//go:embed shim.js
var shimSrc string

//go:embed values.js
var valuesSrc string

var (
	shimProg   = sync.OnceValues(func() (*goja.Program, error) { return goja.Compile("shim.js", shimSrc, false) })
	valuesProg = sync.OnceValues(func() (*goja.Program, error) { return goja.Compile("values.js", valuesSrc, false) })
)

// shortcut: toArray/forEach on a cursor stop at this many documents, raise it if people need more.
const maxScript = 50000

type shell struct {
	s    *session
	ctx  context.Context
	vm   *goja.Runtime
	fin  goja.Callable // __finish, captured before user code can replace it
	err  error         // first error raised by a native op
	aff  int64
	out  []string
	done chan struct{}
}

type curSpec struct {
	DB    string `bson:"db"`
	Coll  string `bson:"coll"`
	Kind  string `bson:"kind"`
	A     bson.A `bson:"a"`
	Sort  bson.D `bson:"sort"`
	Proj  any    `bson:"proj"`
	Opts  any    `bson:"opts"` // the options that are no method of the cursor
	Limit int64  `bson:"limit"`
	Skip  int64  `bson:"skip"`
}

type finished struct {
	K string  `bson:"k"`
	S curSpec `bson:"s"`
	V any     `bson:"v"`
	M string  `bson:"m"`
}

// maxCalls is how many calls of a script may wait for each other, about as many as in mongosh. A function that calls itself
// without end is an error then and does not fill the memory.
const maxCalls = 10_000

// newShell prepares a goja runtime bound to the session's current database; Close stops its watcher.
func (s *session) newShell(ctx context.Context) (*shell, error) {
	vals, err := valuesProg()
	if err != nil {
		return nil, err
	}
	prog, err := shimProg()
	if err != nil {
		return nil, err
	}
	sh := &shell{s: s, ctx: ctx, vm: goja.New(), done: make(chan struct{})}
	sh.vm.SetMaxCallStackSize(maxCalls)
	sh.vm.Set("__op", sh.opNative)
	sh.vm.Set("__run", sh.runNative)
	newIDs(sh.vm)
	sh.vm.Set("__print", func(t string) { sh.out = append(sh.out, t) })
	sh.vm.Set("__db", s.CurrentDatabase())
	for _, p := range []*goja.Program{vals, prog} {
		if _, err := sh.vm.RunProgram(p); err != nil {
			return nil, err
		}
	}
	fin, ok := goja.AssertFunction(sh.vm.Get("__finish"))
	if !ok {
		return nil, errors.New("shell: __finish is not callable")
	}
	sh.fin = fin
	go func() {
		select {
		case <-ctx.Done():
			sh.vm.Interrupt(ctx.Err())
		case <-sh.done:
		}
	}()
	return sh, nil
}

// newIDs gives values.js what ObjectId() and UUID() without an argument make.
func newIDs(vm *goja.Runtime) {
	vm.Set("__oid", func() string { return bson.NewObjectID().Hex() })
	vm.Set("__uuid", uuid.NewString)
}

func (sh *shell) Close() { close(sh.done) }

// eval runs JS and returns the __finish envelope for its completion value.
func (sh *shell) eval(src string) (_ *finished, err error) {
	defer func() { // a goja panic must fail this statement, not kill the TUI
		if r := recover(); r != nil {
			err = fmt.Errorf("shell: %v", r)
		}
	}()
	if err := db.TooDeep("mongo", src, false); err != nil {
		return nil, err
	}
	v, err := sh.vm.RunString(src)
	if err == nil {
		v, err = sh.fin(goja.Undefined(), v)
	}
	if err != nil {
		if sh.err != nil {
			return nil, sh.err
		}
		if sh.ctx.Err() != nil {
			return nil, sh.ctx.Err()
		}
		var deep *goja.StackOverflowError
		if errors.As(err, &deep) {
			return nil, fmt.Errorf("the script stopped after %d calls inside each other: a function seems to call itself without end", maxCalls)
		}
		var ex *goja.Exception
		if errors.As(err, &ex) {
			return nil, errors.New(ex.Value().String())
		}
		return nil, err
	}
	var f finished
	if err := bson.UnmarshalExtJSON([]byte(v.String()), false, &f); err != nil {
		return nil, fmt.Errorf("shell result: %w", err)
	}
	return &f, nil
}

var errNotPlain = errors.New("not a plain document: only values and BSON helpers like ObjectId() are allowed here")

// parseDoc reads a document written as extended JSON or in shell syntax ({status: 'paid', _id: ObjectId('...')}).
// This text comes from the filter bar and must never have side effects, so shell syntax must be literal data
// (checked on the parsed AST) and is evaluated in a fresh runtime that has only the BSON value helpers.
func parseDoc(text string) (bson.D, error) {
	var d bson.D
	if err := bson.UnmarshalExtJSON([]byte(text), false, &d); err == nil {
		return d, nil
	}
	if !db.MongoPlainDocument(text) { // cheap first check; the AST check below is the real gate
		return nil, errNotPlain
	}
	prg, err := goja.Parse("document", "("+text+"\n)")
	if err != nil {
		return nil, err
	}
	if len(prg.Body) != 1 {
		return nil, errNotPlain
	}
	st, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok || !db.MongoPlainValue(st.Expression) {
		return nil, errNotPlain
	}
	if _, ok := st.Expression.(*ast.ObjectLiteral); !ok {
		return nil, errors.New("not a document")
	}
	vals, err := valuesProg()
	if err != nil {
		return nil, err
	}
	p, err := goja.CompileAST(prg, false)
	if err != nil {
		return nil, err
	}
	vm := goja.New()
	newIDs(vm)
	if _, err := vm.RunProgram(vals); err != nil {
		return nil, err
	}
	ser, ok := goja.AssertFunction(vm.Get("__ser"))
	if !ok {
		return nil, errors.New("__ser is not callable")
	}
	v, err := vm.RunProgram(p)
	if err == nil {
		v, err = ser(goja.Undefined(), v, goja.Undefined(), vm.ToValue(true))
	}
	if err != nil {
		return nil, err
	}
	if jv, ok := parseJSONValue(v.String()); ok {
		if d, ok := jv.(bson.D); ok {
			return d, nil
		}
	}
	return nil, errors.New("not a document")
}

func (sh *shell) fail(err error) error {
	if sh.err == nil {
		sh.err = err
	}
	return err
}

func (sh *shell) opNative(dbn, coll, op, argsJSON string) (string, error) {
	var w struct {
		A bson.A `bson:"a"`
	}
	if err := bson.UnmarshalExtJSON([]byte(argsJSON), false, &w); err != nil {
		return "", sh.fail(fmt.Errorf("bad arguments: %w", err))
	}
	v, msg, err := sh.dispatch(dbn, coll, op, argv(w.A))
	if err != nil {
		return "", sh.fail(fmt.Errorf("%s: %w", op, err))
	}
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: exactLongs(v)}, {Key: "m", Value: msg}}, false, false)
	return string(b), err
}

func (sh *shell) runNative(specJSON string) (string, error) {
	var sp curSpec
	if err := bson.UnmarshalExtJSON([]byte(specJSON), false, &sp); err != nil {
		return "", sh.fail(err)
	}
	docs, _, err := sh.s.runCursor(sh.ctx, sp, maxScript)
	if err != nil {
		return "", sh.fail(fmt.Errorf("%s: %w", sp.Kind, err))
	}
	arr := make(bson.A, len(docs))
	for i, d := range docs {
		arr[i] = exactLongs(d)
	}
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: arr}}, false, false)
	return string(b), err
}

// exactLongs wraps the int64 values a JavaScript number cannot hold (beyond 2^53) as {"$numberLong": "..."}, which
// comes back from the script as the same int64; the others stay plain numbers, so scripts can calculate with them.
func exactLongs(v any) any {
	const max = 1 << 53
	switch x := v.(type) {
	case int64:
		if x > max || x < -max {
			return bson.D{{Key: "$numberLong", Value: strconv.FormatInt(x, 10)}}
		}
	case bson.D:
		out := make(bson.D, len(x))
		for i, e := range x {
			out[i] = bson.E{Key: e.Key, Value: exactLongs(e.Value)}
		}
		return out
	case bson.A:
		out := make(bson.A, len(x))
		for i, e := range x {
			out[i] = exactLongs(e)
		}
		return out
	}
	return v
}

type argv bson.A

func (a argv) at(i int) any {
	if i < len(a) {
		return a[i]
	}
	return nil
}

func (a argv) doc(i int) (bson.D, error) {
	switch x := a.at(i).(type) {
	case nil:
		return bson.D{}, nil
	case bson.D:
		return x, nil
	}
	return nil, fmt.Errorf("argument %d must be a document", i+1)
}

func (a argv) str(i int) (string, error) {
	if s, ok := a.at(i).(string); ok {
		return s, nil
	}
	return "", fmt.Errorf("argument %d must be a string", i+1)
}

// need is doc for an argument that must be there. A filter that is missing is not an empty one, which means every document.
func (a argv) need(i int) (bson.D, error) {
	if a.at(i) == nil {
		return nil, fmt.Errorf("missing required argument at position %d ({} means every document)", i)
	}
	return a.doc(i)
}

// options reads the option document at argument i. A key that is not in known is an error: a statement that runs without one
// of its options does something else than it says.
func (a argv) options(i int, known ...string) (bson.D, error) {
	d, err := a.doc(i)
	if err != nil {
		return nil, err
	}
	out := bson.D{}
	for _, e := range d {
		if e.Value == nil { // not given
			continue
		}
		if !slices.Contains(known, e.Key) {
			return nil, fmt.Errorf("the option %s is not supported here: send the server's own command with db.runCommand({...})", e.Key)
		}
		switch e.Key {
		case "upsert", "ordered", "justOne", "bypassDocumentValidation":
			if _, ok := e.Value.(bool); !ok {
				return nil, fmt.Errorf("the option %s must be true or false", e.Key)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// pick returns the elements of d with these keys.
func pick(d bson.D, keys ...string) bson.D {
	var out bson.D
	for _, e := range d {
		if slices.Contains(keys, e.Key) {
			out = append(out, e)
		}
	}
	return out
}

// maxArgs is how many arguments each operation reads.
var maxArgs = map[string]int{"createCollection": 1, "createView": 3, "runCommand": 1, "findOne": 3, "countDocuments": 2, "distinct": 3, "insertOne": 2, "insertMany": 2,
	"updateOne": 3, "updateMany": 3, "replaceOne": 3, "deleteOne": 2, "deleteMany": 2, "remove": 2, "createIndex": 2, "dropIndex": 1, "renameCollection": 2}

func ok1(extra ...bson.E) bson.D { return append(bson.D{{Key: "acknowledged", Value: true}}, extra...) }

func (sh *shell) dispatch(dbn, coll, op string, a argv) (any, string, error) {
	ctx, cl := sh.ctx, sh.s.client
	c := cl.Database(dbn).Collection(coll)
	for i := maxArgs[op]; i < len(a); i++ {
		if a[i] != nil {
			return nil, "", fmt.Errorf("takes at most %d arguments here: send the server's own command with db.runCommand({...})", maxArgs[op])
		}
	}
	switch op {
	case "listDatabaseNames":
		names, err := sh.s.databases(ctx)
		return strs(names), "", err
	case "listCollectionNames":
		specs, err := sh.s.collections(ctx, dbn)
		var names []string
		for _, sp := range specs {
			names = append(names, sp.Name)
		}
		sort.Strings(names)
		return strs(names), "", err
	case "createCollection":
		o, err := a.doc(0)
		if err != nil {
			return nil, "", err
		}
		_, err = sh.s.runCmd(ctx, dbn, append(bson.D{{Key: "create", Value: coll}}, o...))
		return ok1(), "created collection " + coll, err
	case "createView":
		src, err := a.str(0)
		if err != nil {
			return nil, "", err
		}
		o, err := a.doc(2)
		if err != nil {
			return nil, "", err
		}
		if _, ok := a.at(1).(bson.A); !ok {
			return nil, "", errors.New("argument 2 (pipeline) must be an array")
		}
		_, err = sh.s.runCmd(ctx, dbn, append(bson.D{{Key: "create", Value: coll}, {Key: "viewOn", Value: src}, {Key: "pipeline", Value: a.at(1)}}, o...))
		return ok1(), "created view " + coll, err
	case "dropDatabase":
		err := cl.Database(dbn).Drop(ctx)
		return ok1(bson.E{Key: "dropped", Value: dbn}), "dropped database " + dbn, err
	case "runCommand":
		cmd, err := a.doc(0)
		if err != nil {
			return nil, "", err
		}
		out, err := sh.s.runCmd(ctx, dbn, cmd)
		if id, _ := lookup(out, "cursor.id"); toInt(id) != 0 { // the raw reply is shown as is: do not leave its cursor open
			ns, _ := lookup(out, "cursor.ns")
			cdb, coll, _ := strings.Cut(fmt.Sprint(ns), ".")
			_ = cl.Database(cdb).RunCommand(context.WithoutCancel(ctx), bson.D{{Key: "killCursors", Value: coll}, {Key: "cursors", Value: bson.A{toInt(id)}}}).Err()
		}
		return out, "", err
	case "findOne":
		f, err := a.need(0)
		if err != nil {
			return nil, "", err
		}
		o, err := a.options(2, append([]string{"sort", "skip", "projection"}, findOpts...)...)
		if err != nil {
			return nil, "", err
		}
		sp := curSpec{DB: dbn, Coll: coll, Kind: "find", A: bson.A{f}, Proj: a.at(1), Limit: 1, Opts: pick(o, findOpts...)}
		if v, ok := lookup(o, "sort"); ok {
			if sp.Sort, ok = v.(bson.D); !ok {
				return nil, "", errors.New("the option sort must be a document")
			}
		}
		if v, ok := lookup(o, "skip"); ok {
			if sp.Skip = toInt(v); sp.Skip == 0 && v != int32(0) {
				return nil, "", errors.New("the option skip must be a whole number")
			}
		}
		if v, ok := lookup(o, "projection"); ok && sp.Proj == nil {
			sp.Proj = v
		}
		docs, _, err := sh.s.runCursor(ctx, sp, 0)
		if err != nil || len(docs) == 0 {
			return nil, "", err
		}
		return docs[0], "", nil
	case "countDocuments":
		f, err := a.need(0)
		if err != nil {
			return nil, "", err
		}
		o, err := a.options(1, "limit", "skip", "collation", "hint", "let", "comment", "maxTimeMS")
		if err != nil {
			return nil, "", err
		}
		if len(o) == 0 {
			n, err := c.CountDocuments(ctx, f)
			return n, "", err
		}
		pipe := bson.A{bson.D{{Key: "$match", Value: f}}}
		for _, k := range []string{"skip", "limit"} {
			if v, ok := lookup(o, k); ok {
				pipe = append(pipe, bson.D{{Key: "$" + k, Value: v}})
			}
		}
		pipe = append(pipe, bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: nil}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}})
		docs, _, err := sh.s.runCursor(ctx, curSpec{DB: dbn, Coll: coll, Kind: "aggregate", A: bson.A{pipe}, Opts: pick(o, aggOpts...)}, 0)
		if err != nil || len(docs) == 0 {
			return int64(0), "", err
		}
		n, _ := lookup(docs[0], "n")
		return toInt(n), "", nil
	case "estimatedDocumentCount":
		n, err := c.EstimatedDocumentCount(ctx)
		return n, "", err
	case "distinct":
		field, err := a.str(0)
		if err != nil {
			return nil, "", err
		}
		f, err := a.doc(1)
		if err != nil {
			return nil, "", err
		}
		o, err := a.options(2, "collation", "hint", "comment", "maxTimeMS")
		if err != nil {
			return nil, "", err
		}
		out, err := sh.s.runCmd(ctx, dbn, append(bson.D{{Key: "distinct", Value: coll}, {Key: "key", Value: field}, {Key: "query", Value: f}}, o...))
		vals, _ := lookup(out, "values")
		return vals, "", err
	case "insertOne":
		if a.at(0) == nil {
			return nil, "", errors.New("missing required argument at position 0 (the document)")
		}
		d, err := a.doc(0)
		if err != nil {
			return nil, "", err
		}
		o, err := a.options(1, "ordered", "comment", "bypassDocumentValidation") // one document has no order
		if err != nil {
			return nil, "", err
		}
		opts := options.InsertOne()
		if v, ok := lookup(o, "comment"); ok {
			opts.SetComment(v)
		}
		if v, ok := lookup(o, "bypassDocumentValidation"); ok {
			opts.SetBypassDocumentValidation(v.(bool))
		}
		r, err := c.InsertOne(ctx, d, opts)
		if err != nil {
			return nil, "", err
		}
		sh.aff++
		return ok1(bson.E{Key: "insertedId", Value: r.InsertedID}), fmt.Sprintf("insertedId: %v", cell(r.InsertedID)), nil
	case "insertMany":
		docs, _ := a.at(0).(bson.A)
		if len(docs) == 0 {
			return nil, "", errors.New("argument 1 must be a non-empty array of documents")
		}
		o, err := a.options(1, "ordered", "comment", "bypassDocumentValidation")
		if err != nil {
			return nil, "", err
		}
		opts := options.InsertMany()
		if v, ok := lookup(o, "ordered"); ok {
			opts.SetOrdered(v.(bool))
		}
		if v, ok := lookup(o, "comment"); ok {
			opts.SetComment(v)
		}
		if v, ok := lookup(o, "bypassDocumentValidation"); ok {
			opts.SetBypassDocumentValidation(v.(bool))
		}
		r, err := c.InsertMany(ctx, []any(docs), opts)
		if err != nil {
			return nil, "", err
		}
		sh.aff += int64(len(r.InsertedIDs))
		ids := make(bson.A, len(r.InsertedIDs))
		for i, id := range r.InsertedIDs {
			ids[i] = id
		}
		return ok1(bson.E{Key: "insertedIds", Value: ids}), fmt.Sprintf("inserted %d documents", len(ids)), nil
	case "updateOne", "updateMany", "replaceOne":
		return sh.update(dbn, coll, op, a)
	case "deleteOne", "deleteMany", "remove":
		f, err := a.need(0)
		if err != nil {
			return nil, "", err
		}
		known := []string{"collation", "hint", "let", "comment", "maxTimeMS"}
		one := op == "deleteOne"
		if op == "remove" { // the second argument is justOne, or the options
			if b, ok := a.at(1).(bool); ok {
				one, a = b, a[:1]
			}
			known = append(known, "justOne")
		}
		o, err := a.options(1, known...)
		if err != nil {
			return nil, "", err
		}
		if v, ok := lookup(o, "justOne"); ok {
			one = v.(bool)
		}
		limit := int32(0)
		if one {
			limit = 1
		}
		del := append(bson.D{{Key: "q", Value: f}, {Key: "limit", Value: limit}}, pick(o, "collation", "hint")...)
		out, err := sh.s.runCmd(ctx, dbn, append(bson.D{{Key: "delete", Value: coll}, {Key: "deletes", Value: bson.A{del}}}, pick(o, "let", "comment", "maxTimeMS")...))
		if err != nil {
			return nil, "", err
		}
		n, _ := lookup(out, "n")
		sh.aff += toInt(n)
		return ok1(bson.E{Key: "deletedCount", Value: toInt(n)}), fmt.Sprintf("deleted %d", toInt(n)), nil
	case "createIndex":
		keys, err := a.doc(0)
		if err != nil || len(keys) == 0 {
			return nil, "", errors.New("createIndex needs a key document")
		}
		o, err := a.doc(1)
		if err != nil {
			return nil, "", err
		}
		spec := bson.D{{Key: "key", Value: keys}}
		if _, has := lookup(o, "name"); !has {
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s_%v", k.Key, k.Value))
			}
			spec = append(spec, bson.E{Key: "name", Value: strings.Join(parts, "_")})
		}
		spec = append(spec, o...)
		_, err = sh.s.runCmd(ctx, dbn, bson.D{{Key: "createIndexes", Value: coll}, {Key: "indexes", Value: bson.A{spec}}})
		name, _ := lookup(spec, "name")
		return ok1(bson.E{Key: "name", Value: name}), fmt.Sprintf("created index %v", name), err
	case "dropIndex":
		if v := a.at(0); v == nil || v == "*" { // "*" drops them all
			return nil, "", errors.New("argument 1 must be the name or the keys of one index: db.runCommand({dropIndexes: \"collection\", index: \"*\"}) drops them all")
		}
		_, err := sh.s.runCmd(ctx, dbn, bson.D{{Key: "dropIndexes", Value: coll}, {Key: "index", Value: a.at(0)}})
		return ok1(), "dropped index", err
	case "getIndexes":
		docs, err := sh.s.listIndexes(ctx, dbn, coll)
		arr := make(bson.A, len(docs))
		for i, d := range docs {
			arr[i] = d
		}
		return arr, "", err
	case "drop":
		return ok1(bson.E{Key: "dropped", Value: coll}), "dropped collection " + coll, c.Drop(ctx)
	case "renameCollection":
		to, err := a.str(0)
		if err != nil {
			return nil, "", err
		}
		cmd := bson.D{{Key: "renameCollection", Value: dbn + "." + coll}, {Key: "to", Value: dbn + "." + to}}
		if v := a.at(1); v != nil {
			cmd = append(cmd, bson.E{Key: "dropTarget", Value: v})
		}
		_, err = sh.s.runCmd(ctx, "admin", cmd)
		return ok1(), "renamed " + coll + " to " + to, err
	}
	return nil, "", fmt.Errorf("unsupported operation")
}

func strs(ss []string) bson.A {
	out := make(bson.A, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func (sh *shell) update(dbn, coll, op string, a argv) (any, string, error) {
	f, err := a.need(0)
	if err != nil {
		return nil, "", err
	}
	if a.at(1) == nil {
		return nil, "", errors.New("argument 2 (update) is required")
	}
	// The server tells an update from a replacement by the first key only, and a replacement drops every other field:
	// like mongosh, refuse the form that does not belong to the method.
	d, ok := a.at(1).(bson.D)
	if !ok && op == "replaceOne" { // the server would run a pipeline as an update
		return nil, "", errors.New("the replacement must be a document")
	}
	if ok {
		operators := len(d) > 0 && strings.HasPrefix(d[0].Key, "$")
		if op == "replaceOne" && operators {
			return nil, "", errors.New("the replacement document must not contain update operators such as $set: use updateOne")
		}
		if op != "replaceOne" && !operators {
			return nil, "", errors.New("the update document needs update operators such as $set: use replaceOne to replace the whole document")
		}
	}
	each, whole := []string{"upsert", "arrayFilters", "collation", "hint", "sort"}, []string{"let", "comment", "maxTimeMS", "bypassDocumentValidation"}
	o, err := a.options(2, append(each, whole...)...)
	if err != nil {
		return nil, "", err
	}
	u := append(bson.D{{Key: "q", Value: f}, {Key: "u", Value: a.at(1)}, {Key: "multi", Value: op == "updateMany"}}, pick(o, each...)...)
	out, err := sh.s.runCmd(sh.ctx, dbn, append(bson.D{{Key: "update", Value: coll}, {Key: "updates", Value: bson.A{u}}}, pick(o, whole...)...))
	if err != nil {
		return nil, "", err
	}
	n, _ := lookup(out, "n")
	mod, _ := lookup(out, "nModified")
	up, _ := lookup(out, "upserted")
	ups, _ := up.(bson.A)
	matched := toInt(n) - int64(len(ups))
	res := ok1(bson.E{Key: "matchedCount", Value: matched}, bson.E{Key: "modifiedCount", Value: toInt(mod)})
	msg := fmt.Sprintf("matched %d, modified %d", matched, toInt(mod))
	sh.aff += toInt(mod) + int64(len(ups))
	if len(ups) > 0 {
		id, _ := lookup(ups[0].(bson.D), "_id")
		res = append(res, bson.E{Key: "upsertedId", Value: id})
		msg += fmt.Sprintf(", upsertedId: %v", cell(id))
	}
	return res, msg, nil
}

var (
	reUse  = regexp.MustCompile(`(?is)^use\s+(\S+?)\s*;?\s*$`)
	reShow = regexp.MustCompile(`(?is)^show\s+(dbs|databases|collections|tables)\s*;?\s*$`)
)

// execShell handles `use`, `show ...` and Mongo-shell JavaScript.
func (s *session) execShell(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if m := reUse.FindStringSubmatch(stmt); m != nil {
		name := strings.Trim(m[1], `"'`)
		if err := s.UseDatabase(ctx, name); err != nil {
			return nil, err
		}
		return &db.Result{Message: "switched to db " + name}, nil
	}
	if m := reShow.FindStringSubmatch(stmt); m != nil {
		stmt = `__named(db.getCollectionNames(), "collection")`
		if k := strings.ToLower(m[1]); k == "dbs" || k == "databases" {
			stmt = `__named(__call("", "", "listDatabaseNames", []), "database")`
		}
	}
	sh, err := s.newShell(ctx)
	if err != nil {
		return nil, fmt.Errorf("shell: %w", err)
	}
	defer sh.Close()
	f, err := sh.eval(stmt)
	if err != nil {
		return nil, err
	}
	switch f.K {
	case "c":
		docs, trunc, err := s.runCursor(ctx, f.S, limit)
		if err != nil {
			return nil, err
		}
		r := render(docs, nil, nil)
		r.Truncated = trunc
		return r, nil
	case "u":
		msg := strings.Join(sh.out, "\n")
		if msg == "" {
			msg = "OK"
		}
		return &db.Result{Message: msg}, nil
	}
	if f.M != "" {
		return &db.Result{Message: f.M, Affected: sh.aff}, nil
	}
	var docs []bson.D
	switch v := f.V.(type) {
	case bson.D:
		docs = []bson.D{v}
	case bson.A:
		for _, e := range v {
			if d, ok := e.(bson.D); ok {
				docs = append(docs, d)
			} else {
				docs = append(docs, bson.D{{Key: "value", Value: e}})
			}
		}
	default:
		docs = []bson.D{{{Key: "value", Value: v}}}
	}
	trunc := limit > 0 && len(docs) > limit
	if trunc {
		docs = docs[:limit]
	}
	r := render(docs, nil, nil)
	r.Truncated = trunc
	return r, nil
}

var (
	findOpts = []string{"collation", "hint", "let", "comment", "maxTimeMS", "min", "max", "returnKey", "showRecordId", "allowDiskUse", "batchSize", "noCursorTimeout"}
	aggOpts  = []string{"collation", "hint", "let", "comment", "maxTimeMS", "allowDiskUse", "bypassDocumentValidation", "batchSize"}
)

// runCursor executes a find/aggregate spec; max>0 caps the rows (one extra is read to flag truncation).
func (s *session) runCursor(ctx context.Context, sp curSpec, max int) ([]bson.D, bool, error) {
	eff := sp.Limit
	if eff < 0 {
		eff = -eff
	}
	if max > 0 && (eff == 0 || eff > int64(max)+1) {
		eff = int64(max) + 1
	}
	d := s.client.Database(sp.DB)
	c := d.Collection(sp.Coll)
	known := findOpts
	if sp.Kind == "aggregate" {
		known = aggOpts
	}
	extra, err := argv{sp.Opts}.options(0, known...)
	if err != nil {
		return nil, false, err
	}
	var arg0 any
	if len(sp.A) > 0 {
		arg0 = sp.A[0]
	}
	var cur *mdb.Cursor
	if sp.Kind == "aggregate" {
		if arg0 == nil {
			arg0 = bson.A{}
		}
		// cursor .sort/.skip become trailing stages (sort first, as in mongosh); the read loop applies the limit,
		// so a pipeline ending in $out is untouched unless the user chained them
		if pipe, ok := arg0.(bson.A); ok {
			if len(sp.Sort) > 0 {
				pipe = append(pipe, bson.D{{Key: "$sort", Value: sp.Sort}})
			}
			if sp.Skip > 0 {
				pipe = append(pipe, bson.D{{Key: "$skip", Value: sp.Skip}})
			}
			if sp.Proj != nil {
				pipe = append(pipe, bson.D{{Key: "$project", Value: sp.Proj}})
			}
			arg0 = pipe
		}
		if len(extra) > 0 { // the server knows its options, and checks their values
			size := pick(extra, "batchSize")
			cmd := bson.D{{Key: "aggregate", Value: sp.Coll}, {Key: "pipeline", Value: arg0}, {Key: "cursor", Value: append(bson.D{}, size...)}}
			cur, err = d.RunCommandCursor(ctx, append(cmd, slices.DeleteFunc(extra, func(e bson.E) bool { return e.Key == "batchSize" })...))
		} else {
			cur, err = c.Aggregate(ctx, arg0)
		}
	} else {
		if _, ok := arg0.(bson.D); !ok {
			return nil, false, errors.New("the filter must be a document")
		}
		if len(extra) > 0 {
			cmd := bson.D{{Key: "find", Value: sp.Coll}, {Key: "filter", Value: arg0}, {Key: "skip", Value: sp.Skip}}
			if eff > 0 {
				cmd = append(cmd, bson.E{Key: "limit", Value: eff})
			}
			if len(sp.Sort) > 0 {
				cmd = append(cmd, bson.E{Key: "sort", Value: sp.Sort})
			}
			if sp.Proj != nil {
				cmd = append(cmd, bson.E{Key: "projection", Value: sp.Proj})
			}
			cur, err = d.RunCommandCursor(ctx, append(cmd, extra...))
		} else {
			opts := options.Find().SetSkip(sp.Skip)
			if eff > 0 {
				opts.SetLimit(eff)
			}
			if len(sp.Sort) > 0 {
				opts.SetSort(sp.Sort)
			}
			if sp.Proj != nil {
				opts.SetProjection(sp.Proj)
			}
			cur, err = c.Find(ctx, arg0, opts)
		}
	}
	if err != nil {
		return nil, false, err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	var docs []bson.D
	for cur.Next(ctx) {
		var d bson.D
		if err := cur.Decode(&d); err != nil {
			return nil, false, err
		}
		docs = append(docs, d)
		if eff > 0 && int64(len(docs)) >= eff {
			break
		}
	}
	if err := cur.Err(); err != nil {
		return nil, false, err
	}
	trunc := max > 0 && len(docs) > max
	if trunc {
		docs = docs[:max]
	}
	return docs, trunc, nil
}
