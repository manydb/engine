package safemode

import "testing"

func TestGate(t *testing.T) {
	for _, c := range []struct {
		l                 Level
		readOnly          bool
		confirm, password bool
	}{
		{Silent, false, false, false},
		{Alert1, true, true, false},
		{Alert2, true, false, false},
		{Alert2, false, true, false},
		{Safe1, true, true, true},
		{Safe2, true, false, false},
		{Safe2, false, true, true},
	} {
		gc, gp := c.l.Gate(c.readOnly)
		if gc != c.confirm || gp != c.password {
			t.Errorf("%s readOnly=%v: got confirm=%v password=%v", c.l, c.readOnly, gc, gp)
		}
	}
	if l, err := Parse("bogus"); err == nil || l != Safe2 {
		t.Errorf("bogus must fail closed to Safe2, got %q %v", l, err)
	}
	if l, _ := Parse(""); l != Silent {
		t.Error("empty is silent")
	}
}

func TestLevelsAndLabels(t *testing.T) {
	seen := map[string]bool{}
	for _, l := range All {
		got, err := Parse(string(l))
		if err != nil || got != l {
			t.Errorf("Parse(%q) = %q %v", l, got, err)
		}
		if l.Label() == "" || seen[l.Label()] {
			t.Errorf("%s needs a label of its own: %q", l, l.Label())
		}
		seen[l.Label()] = true
	}
	if Level("nope").Label() != "" {
		t.Error("an unknown level has no label")
	}
	// names are exact: a near miss must not silently pick a weaker mode
	for _, bad := range []string{"Silent", "ALERT1", " alert1", "alert", "safe", "safe3", "off", "0"} {
		if l, err := Parse(bad); err == nil || l != Safe2 {
			t.Errorf("Parse(%q) = %q %v: want an error and the strictest mode", bad, l, err)
		}
	}
	// an unknown level asks for nothing, which is why Parse never returns one
	if c, p := Level("nope").Gate(false); c || p {
		t.Error("Gate of an unknown level")
	}
	// the modes are ordered by strictness for a write: each asks at least what the one before asks
	rank := func(l Level) int {
		c, p := l.Gate(false)
		n := 0
		if c {
			n++
		}
		if p {
			n++
		}
		return n
	}
	if !(rank(Silent) < rank(Alert1) && rank(Alert1) == rank(Alert2) && rank(Alert2) < rank(Safe1) && rank(Safe1) == rank(Safe2)) {
		t.Error("strictness order for a write")
	}
}

func TestStricterAsksForAllThatEitherAsksFor(t *testing.T) {
	for _, a := range All {
		for _, b := range All {
			s := Stricter(a, b)
			for _, ro := range []bool{true, false} {
				ac, ap := a.Gate(ro)
				bc, bp := b.Gate(ro)
				if c, p := s.Gate(ro); (ac || bc) && !c || (ap || bp) && !p {
					t.Errorf("Stricter(%s, %s) = %s asks for less (read-only %v)", a, b, s, ro)
				}
			}
			if a == b && s != a {
				t.Errorf("Stricter(%s, %s) = %s", a, b, s)
			}
		}
	}
}
