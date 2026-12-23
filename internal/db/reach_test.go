package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// defSess is a catalog: name -> definition.
type defSess struct {
	Session
	strings string
	defs    map[string]*Definition
	err     error
	asked   int
}

func (s *defSess) Caps() Capabilities { return Capabilities{Dialect: "postgres", Strings: s.strings} }
func (s *defSess) Definitions(_ context.Context, n Names) (out []*Definition, ok bool, err error) {
	s.asked++
	for kind, l := range map[string][]string{"r": n.Relations, "f": n.Functions, "o": n.Operators} {
		for _, name := range l {
			if d := s.defs[kind+name]; d != nil {
				out = append(out, d)
			}
		}
	}
	return out, true, s.err
}

func (s *defSess) add(kind, name, text string, lang Language) {
	if s.defs == nil {
		s.defs = map[string]*Definition{}
	}
	s.defs[kind+name] = NewDefinition("postgres", kind+name, "object "+name, text, lang)
}

func TestSideEffectsInsideViewsAndFunctions(t *testing.T) {
	s := &defSess{}
	s.add("r", "bad", "SELECT dblink_exec('x', 'y')", LangQuery)
	s.add("r", "My View", "SELECT * FROM public.bad", LangQuery)
	s.add("r", "good", "SELECT id, 'dblink_exec(1)' AS note FROM t", LangQuery)
	s.add("r", "loops", "SELECT * FROM loops, good", LangQuery)
	s.add("f", "fn", "CREATE FUNCTION public.fn() RETURNS text LANGUAGE sql STABLE AS $function$ SELECT dblink_exec('x', 'y') $function$", LangSQL)
	s.add("f", "dyn", "CREATE FUNCTION public.dyn() AS $function$ BEGIN EXECUTE 'SELECT * FROM bad'; END $function$", LangSQL)
	s.add("f", "said", "CREATE FUNCTION public.said() AS $function$ BEGIN -- dblink_exec('x')\n RETURN 'ok'; END $function$", LangSQL)
	s.add("f", "out", "CREATE FUNCTION public.out() AS $function$ BEGIN COPY t TO '/tmp/x'; END $function$", LangSQL)
	s.add("f", "py", "plpy.execute(\"select dblink_exec('x', 'y')\")  # don't", LangOther)
	s.add("f", "agg", "public.fn() -()", LangQuery)
	s.add("o", "@@@", "public.fn()", LangQuery)
	for _, c := range []struct {
		sql string
		bad bool
	}{
		{"SELECT * FROM bad", true},
		{"SELECT * FROM public.BAD b", true},
		{`SELECT * FROM "My View"`, true},
		{`SELECT * FROM "BAD"`, false}, // another name
		{"SELECT * FROM/**/bad", true},
		{"SELECT 1FROM bad", true},
		{"SELECT * FROM good JOIN loops USING (id)", false},
		{"SELECT 'bad', \"id\" FROM t -- bad", false},
		{"SELECT fn()", true},
		{"SELECT app . fn /* */ ()", true},
		{"SELECT r.fn FROM t r", true},
		{"SELECT fn FROM t", false}, // a column: a function needs its () or a row before it
		{"SELECT dyn()", true},
		{"SELECT said()", false},
		{"SELECT out()", true},
		{"SELECT py()", true},
		{"SELECT agg(x) FROM t", true},
		{"SELECT 1 @@@ 2", true},
		{"SELECT 1 @@@-2", true},
		{"SELECT * FROM crosstab('SELECT * FROM bad') AS c(a text)", true},
		{"SELECT * FROM crosstab('SELECT * FROM good') AS c(a text)", false},
		{"SELECT table_to_xml('bad', true, true, '')", true},
		{"SELECT schema_to_xml('public', true, true, '')", true},
		{"SELECT 1 ` fn(2) ` 3", true},
		{"SELECT 1", false},
	} {
		for name, f := range map[string]func(context.Context, Session, string) (string, error){"side effect": SideEffectReached, "read_only": EscapesReadOnlyReached} {
			if got, err := f(context.Background(), s, c.sql); err != nil || (got != "") != c.bad {
				t.Errorf("%s %s: %q %v, want refused %v", name, c.sql, got, err, c.bad)
			}
		}
	}
	if got, _ := SideEffectReached(context.Background(), s, `SELECT * FROM "My View"`); got != "dblink_exec (called in object bad)" {
		t.Errorf("the message names where: %q", got)
	}
}

func TestDefinitionsThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	s := &defSess{err: errors.New("no catalog")}
	if _, err := SideEffectReached(ctx, s, "SELECT * FROM t"); err == nil {
		t.Error("a statement whose names could not be looked up must not pass")
	}
	if _, err := SideEffectReached(ctx, s, "SELECT 1"); err != nil {
		t.Errorf("a statement without a name does not need the catalog: %v", err)
	}
	s = &defSess{defs: map[string]*Definition{"rv": {ID: "1", Object: "view public.v", Unreadable: "permission denied"}}}
	if _, err := EscapesReadOnlyReached(ctx, s, "SELECT * FROM v"); err == nil || !strings.Contains(err.Error(), "view public.v") {
		t.Errorf("an object that could not be read: %v", err)
	}
	if fn, err := EscapesReadOnlyReached(ctx, s, "SELECT * FROM t"); fn != "" || err != nil {
		t.Errorf("a statement that does not name it: %q %v", fn, err)
	}
}

// The number of catalog queries has an end, and past it a statement is refused, not passed.
func TestDefinitionsDepth(t *testing.T) {
	s := &defSess{}
	for i := range 50 {
		s.add("r", fmt.Sprintf("v%d", i), fmt.Sprintf("SELECT * FROM v%d", i+1), LangQuery)
	}
	if _, err := SideEffectReached(context.Background(), s, "SELECT * FROM v0"); err == nil || s.asked != reachDepth {
		t.Errorf("%v after %d queries", err, s.asked)
	}
	if _, err := SideEffectReached(context.Background(), s, "SELECT * FROM v45"); err != nil {
		t.Error(err)
	}
}

func TestReadCodeNames(t *testing.T) {
	c := readCode("postgres", `SELECT a.B, "Q""x"(1), é.f(2) FROM s."T" WHERE x <=-1 AND n = 'lit'`, LangQuery)
	for _, r := range []string{"b", `Q"x`, "T", "s", "é"} {
		if !slices.Contains(c.names.Relations, r) {
			t.Errorf("no relation %s in %q", r, c.names.Relations)
		}
	}
	if slices.Contains(c.names.Relations, "lit") {
		t.Error("a literal is no name")
	}
	if want := []string{"b", `Q"x`, "f", "T"}; !slices.Equal(c.names.Functions, want) {
		t.Errorf("functions %q, want %q", c.names.Functions, want)
	}
	if want := []string{"<=-", "<=", "="}; !slices.Equal(c.names.Operators, want) {
		t.Errorf("operators %q, want %q", c.names.Operators, want)
	}
}
