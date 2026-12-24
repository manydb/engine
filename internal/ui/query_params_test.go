package ui

import (
	"errors"
	"strings"
	"testing"

	"manydb/internal/config"
)

func TestM2VariablesBindParam(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.QueryParams = true })
	h.connect()
	h.prefix("e")
	h.typeText("select :id")
	h.prefix("alt+enter")
	h.want("Variables")
	h.typeText("7")
	h.press("enter")
	if len(h.fake.execs) != 1 || !strings.Contains(h.fake.execs[0], "7") || strings.Contains(h.fake.execs[0], ":id") {
		t.Fatalf("execs %v", h.fake.execs)
	}
	h.prefix("alt+enter") // the value is remembered
	h.want("Variables")
	h.want("7")
}

func TestM4CleanupVariablesForgetsThem(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.a.ws().vars = map[string]string{"a": "1"}
	h.run("cleanup_variables")
	if h.a.ws().vars != nil {
		t.Fatal("variables must be forgotten")
	}
	h.run("wrap_lines")
	if h.a.ws().tab().(*queryTab).ed.Opts.Wrap {
		t.Fatal("wrap_lines must toggle the default (on) off")
	}
}

func TestM8VariablesFormatPicker(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.QueryParams = true })
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("select :a, @b")
	h.run("run_all")
	h.want("Variables")
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	if v := f.values(); v[formatKey] != "colon" || v["a"] != "" {
		t.Fatalf("starts on the configured format: %v", v)
	}
	setChoice(t, h, formatKey, "at") // @b is a variable in the at format
	h.press("enter")
	setField(t, h, "b", "5")
	h.press("enter")
	if len(h.fake.execs) != 1 || h.fake.execs[0] != "select :a, 5" {
		t.Fatalf("execs %v", h.fake.execs)
	}
	// the variables action offers whichever format finds variables
	q.ed.SetText("select ${x}")
	h.run("variables")
	if v := h.a.overlays[len(h.a.overlays)-1].(*formDlg).values(); v[formatKey] != "brace" {
		t.Fatalf("format %v", v)
	}
}

// T-P2-10: Enter in the Variables dialog saves the values and runs with them bound, even with query_params off;
// a later run with the values unbound says how to turn parameters on.
func TestFlowVariablesDialogRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.queryTab().ed.SetText("select * from customers where id = :id")
	h.run("variables")
	h.want("Variables")
	h.typeText("2")
	h.press("enter")
	if n := len(h.fake.execs); n == 0 || strings.Contains(h.fake.execs[n-1], ":id") || !strings.Contains(h.fake.execs[n-1], "2") {
		t.Fatalf("the statement must run with :id bound: %v", h.fake.execs)
	}
	h.prefix("enter")
	h.want("Parameters are off")
}

// A parameter in a place that takes no value stops the run with the reason.
func TestVariableWithoutAPlace(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.QueryParams = true })
	h.connect()
	h.prefix("e")
	h.queryTab().ed.SetText("select * from t_${v}")
	for _, v := range []string{"x", "5"} {
		h.run("variables")
		setField(t, h, "v", v)
		h.press("enter")
		if v == "x" {
			h.want("cannot be a part of a name")
			if len(h.fake.execs) != 0 {
				t.Fatalf("execs %v", h.fake.execs)
			}
		}
	}
	if len(h.fake.execs) != 1 || h.fake.execs[0] != "select * from t_5" {
		t.Fatalf("execs %v", h.fake.execs)
	}
}

// The variables action asks for the parameters of what it runs and runs only that: the statement at the cursor, the
// selection, or everything with run_default = "all".
func TestVariablesRunsWhatItAsksFor(t *testing.T) {
	const text = "delete from a where id = :gone;\nselect :n;\ndelete from b"
	for _, c := range []struct {
		name, def, sel string
		row            int
		want           string // execs, "" = nothing to ask
		fields         int
	}{
		{"cursor", "current", "", 1, "select 7", 1},
		{"no parameter at the cursor", "current", "", 2, "", 0},
		{"selection", "current", "select :n", 0, "select 7", 1},
		{"selection with run_default all", "all", "select :n", 0, "select 7", 1},
		{"all", "all", "", 1, "delete from a where id = '7'|select 7|delete from b", 2},
	} {
		h := newHarness(t, func(_ *config.Connection, cfg *config.Config) { cfg.Editor.RunDefault = c.def })
		h.connect()
		h.prefix("e")
		q := h.queryTab()
		q.ed.SetText(text)
		q.ed.cur = pos{c.row, 3}
		if c.sel != "" {
			q.ed.cur = pos{1, 0}
			for range len(c.sel) {
				h.press("shift+right")
			}
		}
		h.run("variables")
		if c.want == "" {
			h.want("no parameters in the statement at the cursor")
			continue
		}
		f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
		if n := len(f.values()) - 1; n != c.fields {
			t.Errorf("%s: asks for %d values: %v", c.name, n, f.values())
		}
		for k := range f.values() {
			if k != formatKey {
				setField(t, h, k, "7")
			}
		}
		h.press("enter")
		for len(h.a.overlays) > 0 { // safe mode's question
			h.press("y")
		}
		if got := strings.Join(h.fake.execs, "|"); got != c.want {
			t.Errorf("%s: ran %q, want %q", c.name, got, c.want)
		}
	}
}

// Every ? of a run has its own field, under the statement it is in, and its own value.
func TestPositionalVariablesOfSeveralStatements(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) {
		c.Editor.QueryParams, c.Editor.ParamFormat = true, "question"
	})
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("insert into t values (21, ?);\ninsert into t values (22, ?)")
	h.run("run_all")
	h.want("insert into t values (21, ?)")
	h.typeText("first")
	h.press("tab")
	h.typeText("second")
	h.press("enter")
	for len(h.a.overlays) > 0 { // safe mode's question
		h.press("y")
	}
	if got := strings.Join(h.fake.execs, "|"); got != "insert into t values (21, 'first')|insert into t values (22, 'second')" {
		t.Fatalf("ran %q", got)
	}
	if v := h.a.ws().vars; len(v) != 2 {
		t.Fatalf("remembered %q", v)
	}
	q.ed.cur = pos{1, 0}
	h.run("run_current") // alone it starts at 1 again
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	if v := f.values(); len(v) != 2 || v["1"] != "first" {
		t.Fatalf("fields %q", v)
	}
}

// A statement that the server refuses because of a parameter says how to run it with values; one refused for something else does not.
func TestRefusedParameterSaysHowToRun(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	run := func(sql, msg string) string {
		h.fake.failSelect = errors.New(msg)
		q := h.a.ws().tab().(*queryTab)
		q.ed.SetText(sql)
		h.run("run_all")
		return q.res[len(q.res)-1].msg
	}
	msg := `ERROR: syntax error at or near ":" (SQLSTATE 42601) at line 1, column 36`
	if got, want := run("select * from customers where id = :id", msg), msg+"\n:id was sent as it is written. C-d M-v asks for its value and runs the statement with it; [editor] query_params = true asks on every run."; got != want {
		t.Errorf("%q", got)
	}
	h.want("C-d M-v asks for its value")
	run("select * from customers where id = :id", msg+strings.Repeat("\nExpected one of: ALL, DISTINCT", 60)) // longer than the pane
	h.a.toast = ""                                                                                            // it lies over the pane for some seconds
	h.want("more lines")
	h.want("C-d M-v asks for its value")
	msg = `ERROR: column "idd" does not exist (SQLSTATE 42703) at line 1, column 31`
	if got := run("select * from customers where idd = :id", msg); got != msg {
		t.Errorf("%q", got)
	}
}
