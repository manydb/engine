package db

import (
	"errors"
	"regexp"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
)

// mongoSafe lists the shell methods a read-only statement may call. Everything else (deleteMany, eval, forEach, ...)
// makes the statement "not read-only": an allow-list fails safe, a deny-list does not.
var mongoSafe = map[string]bool{}
var mongoHelpers = map[string]bool{} // BSON value constructors: the only calls a plain document may contain

func init() {
	for _, m := range strings.Fields(`ObjectId ISODate NumberLong NumberInt NumberDecimal Date RegExp UUID BinData Timestamp MinKey MaxKey Long Int32 Double Decimal128`) {
		mongoHelpers[m] = true
	}
	for _, m := range strings.Fields(`find findOne countDocuments count estimatedDocumentCount distinct aggregate getIndexes
		getCollectionNames getCollectionInfos getCollection getSiblingDB getName stats sort limit skip project projection toArray pretty
		explain hint collation batchSize min max maxTimeMS size itcount hasNext next tryNext allowDiskUse comment`) {
		mongoSafe[m] = true
	}
}

var (
	mongoReadCmd  = map[string]bool{"find": true, "aggregate": true, "count": true, "distinct": true, "listCollections": true, "listDatabases": true, "ping": true, "buildInfo": true, "serverStatus": true, "dbStats": true, "collStats": true, "listIndexes": true, "hello": true, "isMaster": true}
	mongoWriteKey = map[string]bool{"$out": true, "$merge": true, "$function": true, "$accumulator": true, "$where": true} // writes, or JavaScript on the server
	mongoShow     = regexp.MustCompile(`(?i)^\s*(show\s+(collections|dbs|databases|tables|users|roles)|use\s+\w+)\s*;?\s*$`)
)

var ErrMongoNotPlain = errors.New("not a plain document: only values and BSON helpers like ObjectId() are allowed here")

// MongoPlainDocument parses a document in shell syntax that is only data: no calls except BSON helpers like ObjectId(), no
// functions, no $where. Anything else is ErrMongoNotPlain. The MongoDB driver evaluates what it returns. It goes by the
// parsed text alone: a word like "for" in a string is data.
func MongoPlainDocument(text string) (*ast.Program, error) {
	if longChain(text) {
		return nil, ErrMongoNotPlain
	}
	prg, err := goja.Parse("document", "("+text+"\n)")
	if err != nil {
		return nil, err
	}
	if len(prg.Body) != 1 {
		return nil, ErrMongoNotPlain
	}
	st, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok || !MongoPlainValue(st.Expression) {
		return nil, ErrMongoNotPlain
	}
	if _, ok := st.Expression.(*ast.ObjectLiteral); !ok {
		return nil, errors.New("not a document")
	}
	return prg, nil
}

// mongoReadOnly parses the statement the way the driver runs it and accepts only what it knows to be a read: a chain
// of allowed methods on db whose arguments are literal data, or a command document that names a read command. Looking
// at the text is not enough: JavaScript has too many ways to spell a name ("$\out", ["$o"+"ut"]) and to call a
// function without writing its call ((db.c.drop)(), new db.c.drop, {toJSON: db.c.drop}, [1,2].sort(db.c.drop)).
func mongoReadOnly(stmt string) (ok bool) {
	if longChain(stmt) {
		return false
	}
	if mongoShow.MatchString(stmt) {
		return true
	} // white space and comments are for the parser too: an empty program falls through to true below
	defer func() { // a parser panic is "not known to be a read"
		if recover() != nil {
			ok = false
		}
	}()
	if t := strings.TrimSpace(stmt); strings.HasPrefix(t, "{") { // the driver sends it as a command
		prg, err := goja.Parse("", "("+strings.TrimSuffix(t, ";")+"\n)")
		if err != nil || len(prg.Body) != 1 {
			return false
		}
		st, isExpr := prg.Body[0].(*ast.ExpressionStatement)
		return isExpr && mongoReadCommand(st.Expression)
	}
	prg, err := goja.Parse("", stmt)
	if err != nil {
		return false
	}
	for _, st := range prg.Body {
		switch x := st.(type) {
		case *ast.EmptyStatement:
		case *ast.ExpressionStatement:
			if !mongoReadChain(x.Expression) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// mongoReadChain: db, db.name, chain[0], chain.method(data) with an allowed method.
func mongoReadChain(e ast.Expression) bool {
	switch x := e.(type) {
	case *ast.Identifier:
		return x.Name.String() == "db"
	case *ast.DotExpression:
		return mongoReadChain(x.Left)
	case *ast.BracketExpression: // toArray()[0]; a string member could name any method
		_, index := x.Member.(*ast.NumberLiteral)
		return index && mongoReadChain(x.Left)
	case *ast.CallExpression:
		dot, ok := x.Callee.(*ast.DotExpression)
		if !ok || !mongoReadChain(dot.Left) {
			return false
		}
		name := dot.Identifier.Name.String()
		if name == "runCommand" || name == "adminCommand" {
			return len(x.ArgumentList) == 1 && mongoReadCommand(x.ArgumentList[0])
		}
		return mongoSafe[name] && mongoPlainList(x.ArgumentList)
	}
	return false
}

// mongoReadCommand: a document whose first key names a read command.
func mongoReadCommand(e ast.Expression) bool {
	o, ok := e.(*ast.ObjectLiteral)
	return ok && len(o.Value) > 0 && MongoPlainValue(o) && mongoReadCmd[mongoKey(o.Value[0])]
}

// MongoCommand is the command that a statement like {"insert": "c", ...} names, "" when it is no command document or not
// plain data. The driver takes the same text for a command.
func MongoCommand(stmt string) (name string) {
	defer stopPanic(func() { name = "" })
	t := strings.TrimSpace(stmt)
	if !strings.HasPrefix(t, "{") {
		return ""
	}
	prg, err := MongoPlainDocument(strings.TrimSuffix(t, ";"))
	if err != nil {
		return ""
	}
	if o := prg.Body[0].(*ast.ExpressionStatement).Expression.(*ast.ObjectLiteral); len(o.Value) > 0 {
		return mongoKey(o.Value[0])
	}
	return ""
}

func mongoKey(p ast.Property) string {
	if k, ok := p.(*ast.PropertyKeyed); ok {
		if s, ok := k.Key.(*ast.StringLiteral); ok {
			return s.Value.String()
		}
	}
	return ""
}

func mongoPlainList(es []ast.Expression) bool {
	for _, e := range es {
		if !MongoPlainValue(e) {
			return false
		}
	}
	return true
}

// MongoPlainValue reports whether e is literal data without a stage that writes or an operator that runs JavaScript:
// literals, signs, arithmetic, object and array literals, and BSON helper calls.
func MongoPlainValue(e ast.Expression) bool {
	switch x := e.(type) {
	case nil: // array hole
		return true
	case *ast.StringLiteral, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral, *ast.RegExpLiteral:
		return true
	case *ast.Identifier: // neither can be assigned to
		return x.Name == "NaN" || x.Name == "Infinity"
	case *ast.UnaryExpression:
		return !x.Postfix && (x.Operator == token.MINUS || x.Operator == token.PLUS) && MongoPlainValue(x.Operand)
	case *ast.BinaryExpression:
		switch x.Operator {
		case token.PLUS, token.MINUS, token.MULTIPLY, token.SLASH:
			return MongoPlainValue(x.Left) && MongoPlainValue(x.Right)
		}
	case *ast.ArrayLiteral:
		return mongoPlainList(x.Value)
	case *ast.ObjectLiteral:
		for _, p := range x.Value {
			k, ok := p.(*ast.PropertyKeyed)
			if !ok || k.Computed || k.Kind != ast.PropertyKindValue || mongoWriteKey[mongoKey(k)] || !MongoPlainValue(k.Value) {
				return false
			}
		}
		return true
	case *ast.CallExpression:
		return mongoHelperCall(x.Callee, x.ArgumentList)
	case *ast.NewExpression:
		return mongoHelperCall(x.Callee, x.ArgumentList)
	}
	return false
}

func mongoHelperCall(callee ast.Expression, args []ast.Expression) bool {
	id, ok := callee.(*ast.Identifier)
	return ok && mongoHelpers[id.Name.String()] && mongoPlainList(args)
}
