// query_params.go: Query parameters: finding :name / ? placeholders in the editor and asking for their values.

package ui

import (
	"context"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/keymap"
)

var paramFormats = []string{"colon", "dollar", "at", "brace", "mustache", "question"}

func (t *queryTab) paramFormat() string { return t.ws.a.d.Cfg.Editor.ParamFormat }

func (t *queryTab) paramNames(stmts []db.Stmt) []string {
	return t.paramNamesAs(stmts, t.paramFormat())
}

func (t *queryTab) paramNamesAs(stmts []db.Stmt, format string) []string {
	return db.ParamNames(db.RunParams(stmts, db.ParamFormat(format), t.lexer()))
}

// runWith runs stmts with the values of the Variables dialog in them.
func (t *queryTab) runWith(stmts []db.Stmt, vals map[string]string, format string) tea.Cmd {
	return t.withTypes(stmts, vals, format, func(types db.ParamTypes) tea.Cmd {
		bound, err := t.bindAs(stmts, vals, format, types)
		if err != nil { // a place that takes no value: nothing runs
			return t.ws.a.fail(err)
		}
		return t.runBound(bound)
	})
}

// withTypes calls then with the types of the parameters of stmts: what the dialog was told, and on an engine that needs it
// what the tables say, which is read off the UI loop.
func (t *queryTab) withTypes(stmts []db.Stmt, vals map[string]string, format string, then func(db.ParamTypes) tea.Cmd) tea.Cmd {
	if !db.AsksValueType(t.lexer()) {
		return then(db.ParamTypes{})
	}
	chosen := map[string]db.ValueType{}
	for k, v := range vals {
		if n, ok := strings.CutPrefix(k, typeKey); ok && v != byLook {
			chosen[n] = db.ValueType(v)
		}
	}
	sess := t.sess()
	return t.ws.liveCmd(func() func() tea.Cmd {
		types := db.ParamTypesFor(context.Background(), sess, stmts, db.ParamFormat(format), chosen)
		return func() tea.Cmd {
			if t.closed {
				return nil
			}
			return then(types)
		}
	})
}

func (t *queryTab) bindAs(stmts []db.Stmt, vals map[string]string, format string, types db.ParamTypes) ([]db.Stmt, error) {
	out, err := db.BindRun(stmts, db.ParamFormat(format), vals, t.sess().Caps().BindLexer(stmts), types)
	if err != nil {
		return nil, err
	}
	for i, s := range out {
		if typed := stmts[i].Text; s.Text != typed {
			if t.unbound == nil {
				t.unbound = map[string]string{}
			}
			t.unbound[unboundKey(s)] = typed
		}
	}
	return out, nil
}

// typed is the statement as the user wrote it, before variable values were substituted (what history records).
func (t *queryTab) typed(bound db.Stmt) string {
	if s, ok := t.unbound[unboundKey(bound)]; ok {
		return s
	}
	return bound.Text
}

// unboundKey keys a bound statement by its place in the batch too: two statements that bind to the same
// text (select :x with x=1, and a literal select 1) must not share one "as typed" entry.
func unboundKey(s db.Stmt) string { return strconv.Itoa(s.Start) + "\x00" + s.Text }

// varRun is the parameter format and the values, by the names it has alone, a statement last ran with.
type varRun struct {
	format string
	vals   map[string]string
}

func (t *queryTab) rememberRun(stmts []db.Stmt, vals map[string]string, format string) {
	if t.ws.varRuns == nil {
		t.ws.varRuns = map[string]varRun{}
	}
	f := db.ParamFormat(format)
	for _, s := range db.StmtParams(stmts, f, t.lexer()) {
		if len(s.Names) == 0 {
			continue
		}
		own := map[string]string{}
		for i, n := range s.Names {
			own[db.OwnName(f, i, n)] = vals[n]
		}
		t.ws.varRuns[s.Statement] = varRun{format, own}
	}
}

// formatKey names the Variables dialog's format picker among the variable fields.
const formatKey = "\x00format"

// typeKey, with the name of a variable, is the field for the type that its value is sent as.
const typeKey = "\x00type"

const byLook = "automatic"

var valueTypes = []string{byLook, string(db.TextValue), string(db.NumberValue)}

// askVars shows one field per parameter, under its statement when that has its own, pre-filled with what was typed earlier this session, and a format picker
// that overrides [editor] param_format for this run: picking a format with other variables asks again.
func (t *queryTab) askVars(stmts []db.Stmt, format string, then func(vals map[string]string, format string) tea.Cmd) tea.Cmd {
	return t.askVarsTo("run", stmts, format, nil, nil, then)
}

// askVarsTo is askVars for what Enter does; last has values that go before those of the session, cancel (nil = nothing) is what Esc does.
func (t *queryTab) askVarsTo(verb string, stmts []db.Stmt, format string, last map[string]string, cancel func() tea.Cmd, then func(vals map[string]string, format string) tea.Cmd) tea.Cmd {
	groups := db.RunParams(stmts, db.ParamFormat(format), t.lexer())
	names := db.ParamNames(groups)
	fields := []formField{{Key: formatKey, Label: "Format", Kind: fChoice, Options: paramFormats, Value: format}}
	for _, g := range groups {
		if g.Statement != "" {
			fields = append(fields, formField{Key: formatKey + g.Names[0], Kind: fHeading, Value: g.Statement})
		}
		for _, n := range g.Names {
			val, ok := last[n]
			if !ok {
				val = t.ws.vars[n]
			}
			fields = append(fields, formField{Key: n, Label: n, Kind: fText, Value: val})
			if db.AsksValueType(t.lexer()) {
				fields = append(fields, formField{Key: typeKey + n, Label: "  sent as", Kind: fChoice, Options: valueTypes, Value: orDefault(t.ws.vars[typeKey+n], byLook)})
			}
		}
	}
	f := newForm("Variables", fields, func(v map[string]string) tea.Cmd {
		if t.ws.vars == nil {
			t.ws.vars = map[string]string{}
		}
		for k, x := range v {
			if !strings.HasPrefix(k, formatKey) {
				t.ws.vars[k] = x
			}
		}
		if chosen := v[formatKey]; chosen != format && strings.Join(t.paramNamesAs(stmts, chosen), ",") != strings.Join(names, ",") {
			return t.askVarsTo(verb, stmts, chosen, last, cancel, then) // the other format sees other variables
		}
		t.rememberRun(stmts, v, v[formatKey])
		return then(v, v[formatKey])
	})
	f.submit, f.onCancel = "Enter: "+verb, cancel
	if len(names) > 0 {
		f.idx = f.firstEditable(1, 1) // the first variable, not the format picker
	}
	t.ws.a.push(f)
	return nil
}

// editVars is the `variables` action: it asks for the values of what the run button would run (the selection, else the
// statement at the cursor or, with [editor] run_default = "all", every statement) and runs exactly that.
func (t *queryTab) editVars() tea.Cmd {
	where, stmts := "the statement at the cursor", t.currentStmts()
	if strings.TrimSpace(t.ed.Selection()) != "" {
		where = "the selection"
	} else if t.ws.a.d.Cfg.Editor.RunDefault == "all" {
		where, stmts = "the editor", db.Split(t.lexer(), t.ed.Text())
	}
	if len(stmts) == 0 {
		return t.ws.a.say("nothing to run")
	}
	format := t.paramFormat()
	for _, f := range append([]string{format}, paramFormats...) { // the configured format first, else whichever finds variables
		if len(t.paramNamesAs(stmts, f)) > 0 {
			format = f
			break
		}
	}
	if len(t.paramNamesAs(stmts, format)) == 0 {
		return t.ws.a.say("no parameters in %s (format: %s)", where, t.paramFormat())
	}
	// Enter saves the values and runs with them bound, also with [editor] query_params off: the user filled the dialog
	return t.askVars(stmts, format, func(vals map[string]string, f string) tea.Cmd {
		if t.running {
			return t.ws.a.did("variables saved; a query is already running")
		}
		return t.runWith(stmts, vals, f)
	})
}

// paramsOffHint: with [editor] query_params off, a run whose statements use variables the Variables dialog knows
// says how to bind them, instead of only failing on the ":".
func (t *queryTab) paramsOffHint(stmts []db.Stmt) tea.Cmd {
	for _, n := range t.paramNames(stmts) {
		if _, ok := t.ws.vars[n]; ok {
			return t.ws.a.say("Parameters are off: set [editor] query_params = true to bind :name on every run")
		}
	}
	return nil
}

// paramsHint is what the result of a refused statement says about running it with values, in the words of the browser.
func (t *queryTab) paramsHint(m queryDoneMsg) string {
	if m.err == nil {
		return ""
	}
	e := t.ws.a.d.Cfg.Editor
	return db.ParamsHint(t.lexer(), m.stmt.Text, m.err.Error(), db.ParamFormat(e.ParamFormat), e.QueryParams, func() string { return t.ws.a.d.Keys.Shown(keymap.Editor, "variables") })
}
