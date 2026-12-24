package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
)

// Parameters in MongoDB statements, which are JavaScript (or one command document).

var (
	mongoIDValue   = regexp.MustCompile(`^ObjectId\((?:"([0-9a-fA-F]{24})"|'([0-9a-fA-F]{24})')\)$`)
	mongoDateValue = regexp.MustCompile(`^ISODate\((?:"([0-9TZ:.+-]{10,35})"|'([0-9TZ:.+-]{10,35})')\)$`)
)

// mongoLiteral is one value of the shell language: a number, null, ObjectId("..."), ISODate("...") or a string.
func mongoLiteral(v string) (string, error) {
	if strings.EqualFold(v, "null") {
		return "null", nil
	}
	if bareNumber(v) {
		if v[0] == '-' || v[0] == '+' { // a -:n must not become a --5
			return "(" + v + ")", nil
		}
		return v, nil
	}
	if m := mongoIDValue.FindStringSubmatch(v); m != nil {
		return `ObjectId("` + m[1] + m[2] + `")`, nil
	}
	if m := mongoDateValue.FindStringSubmatch(v); m != nil {
		return `ISODate("` + m[1] + m[2] + `")`, nil
	}
	if !utf8.ValidString(v) {
		return "", errors.New("the value is not text (UTF-8)")
	}
	var b strings.Builder
	e := json.NewEncoder(&b) // a JSON string is a JavaScript string; the encoder escapes U+2028 and U+2029 too
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// mongoPlaces checks that each parameter stands where the statement takes a value. It parses the statement with a name in
// place of each parameter and looks for the names: one that is not found as an expression of its own is the name of a
// field, a method or a variable, or lies in a string that scanParams took for code.
func mongoPlaces(stmt string, ps []param) error {
	stem := "manydbParam"
	for strings.Contains(stmt, stem) {
		stem += "_"
	}
	names := make([]string, len(ps))
	index := map[string]int{}
	for i := range ps {
		names[i] = stem + strconv.Itoa(i)
		index[names[i]] = i
	}
	src := replaceParams(stmt, ps, names)
	if t := strings.TrimSpace(src); strings.HasPrefix(t, "{") { // a command document
		src = "(" + strings.TrimSuffix(t, ";") + "\n)"
	}
	if err := TooDeep("mongo", stmt, false); err != nil { // the parser and the walk go as deep as the statement
		return err
	}
	prg, err := parseJS(src)
	if err != nil {
		return fmt.Errorf("parameter %s stands where no value can, or the statement is not complete JavaScript", ps[0].name)
	}
	w := placeWalk{index: index, found: make([]bool, len(ps)), why: make([]string, len(ps))}
	w.walk(reflect.ValueOf(prg.Body), "")
	for i, p := range ps {
		if w.why[i] != "" {
			return fmt.Errorf("parameter %s: %s", p.name, w.why[i])
		}
		if !w.found[i] {
			return fmt.Errorf("parameter %s stands for a name (of a field, collection, method or variable) and only a value can be a parameter. For a collection write db.getCollection(...)", p.name)
		}
	}
	return nil
}

func parseJS(src string) (prg *ast.Program, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return goja.Parse("", src)
}

var (
	jsExpression = reflect.TypeFor[ast.Expression]()
	jsCode       = "it is a part of code that MongoDB or the shell runs, so its value would run too"
)

type placeWalk struct {
	index map[string]int
	found []bool
	why   []string
}

// refuse marks every parameter below v.
func (w *placeWalk) refuse(v any, why string) { w.walk(reflect.ValueOf(v), why) }

// walk visits the tree below v; why is the reason to refuse a parameter there ("" = none).
func (w *placeWalk) walk(v reflect.Value, why string) {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		if id, ok := v.Interface().(*ast.Identifier); ok {
			if i, ok := w.index[id.Name.String()]; ok && v.Type() == jsExpression {
				w.found[i] = true
				if why != "" {
					w.why[i] = why
				}
			}
			return
		}
		w.walk(v.Elem(), why)
	case reflect.Slice:
		for i := range v.Len() {
			w.walk(v.Index(i), why)
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		switch x := v.Interface().(type) {
		case *ast.PropertyKeyed:
			if x.Computed {
				w.refuse(&x.Key, "it stands for the name of a field, which has to be written out")
			}
			key := mongoKey(x)
			switch {
			case why == jsCode && (key == "args" || key == "initArgs" || key == "accumulateArgs"): // data for the function
				why = ""
			case mongoJSKey[key]:
				why = jsCode
			}
			w.walk(reflect.ValueOf(&x.Value), why)
			return
		case *ast.ObjectLiteral:
			if len(x.Value) > 0 && strings.EqualFold(mongoKey(x.Value[0]), "mapReduce") {
				for _, p := range x.Value {
					if k := mongoKey(p); k == "map" || k == "reduce" || k == "finalize" {
						w.refuse(p, jsCode)
					} else {
						w.walk(reflect.ValueOf(p), why)
					}
				}
				return
			}
		case *ast.BracketExpression:
			w.walk(reflect.ValueOf(&x.Left), why)
			w.refuse(&x.Member, "it stands for the name of a method or a collection, which has to be written out. For a collection write db.getCollection(...)")
			return
		case *ast.CallExpression:
			w.call(&x.Callee, x.ArgumentList, why)
			return
		case *ast.NewExpression:
			w.call(&x.Callee, x.ArgumentList, why)
			return
		}
		w.walk(v.Elem(), why)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				w.walk(v.Field(i), why)
			}
		}
	}
}

func (w *placeWalk) call(callee *ast.Expression, args []ast.Expression, why string) {
	if id, ok := (*callee).(*ast.Identifier); ok {
		if _, ok := w.index[id.Name.String()]; ok {
			w.refuse(callee, "it stands for a function, and only a value can be a parameter")
		} else if id.Name == "eval" || id.Name == "Function" {
			why = jsCode
		}
	} else {
		w.walk(reflect.ValueOf(callee), why)
	}
	w.walk(reflect.ValueOf(args), why)
}

// mongoJSKey are the operators whose value is JavaScript.
var mongoJSKey = map[string]bool{"$where": true, "$function": true, "$accumulator": true}
