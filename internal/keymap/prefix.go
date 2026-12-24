package keymap

import (
	"fmt"
	"sort"
	"strings"
)

// Map is a resolved set of bindings plus the prefix key.
type Map struct {
	Prefix   string
	bindings []Binding
	warnings []string
	after    map[string][]Binding // Bindings(ctx) of every context that has bindings, worked out once by Build
}

// Build merges user overrides onto the defaults. prefix and overrides use the
// TOML spellings ("C-d"); an override replaces every default key of that action.
// Override values: a key string, or a list of them; a "-n " prefix means no prefix needed.
// extra are bindings that are not in the defaults (plugin shortcuts, action "plugin:<name>"); they take part in
// validation, and a [keys] override of their action replaces their key.
func Build(prefix string, overrides map[string][]string, extra ...Binding) (*Map, error) {
	extra = append([]Binding(nil), extra...)
	p, err := Parse(prefix)
	if err != nil {
		return nil, fmt.Errorf("prefix: %w", err)
	}
	m := &Map{Prefix: p}
	known := map[string][]string{} // action -> contexts
	for _, b := range DefaultBindings() {
		known[b.Action] = append(known[b.Action], b.Context)
	}
	for i, b := range extra {
		k, err := Parse(b.Key)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", b.Action, err)
		}
		extra[i].Key = k
		known[b.Action] = append(known[b.Action], b.Context)
	}
	for action, specs := range overrides {
		if _, ok := known[action]; !ok {
			return nil, fmt.Errorf("[keys] unknown action %q", action)
		}
		if len(specs) == 0 {
			return nil, fmt.Errorf("[keys] %s: an empty list would remove the action; give it a key", action)
		}
	}
	// Deterministic order so errors are stable.
	names := make([]string, 0, len(overrides))
	for a := range overrides {
		names = append(names, a)
	}
	sort.Strings(names)
	var user []Binding
	for _, action := range names {
		for _, ctx := range known[action] {
			for _, spec := range overrides[action] {
				noPrefix := false
				if rest, ok := strings.CutPrefix(spec, "-n "); ok {
					spec, noPrefix = rest, true
				}
				k, err := Parse(spec)
				if err != nil {
					return nil, fmt.Errorf("[keys] %s: %w", action, err)
				}
				d := descOf(action)
				for _, e := range extra {
					if e.Action == action {
						d = e.Desc
					}
				}
				user = append(user, Binding{Action: action, Key: k, Context: ctx, NoPrefix: noPrefix, Desc: d})
			}
		}
	}
	// A key the user binds wins over defaults: a global user binding frees that key in every
	// context, a context binding frees it in that context. Otherwise a default such as grid "x"
	// would silently shadow commit="x".
	var lost []Binding         // defaults whose key a user binding took
	by := map[string]Binding{} // lost action -> the user binding that took its key
	taken := func(d Binding) bool {
		for _, u := range user {
			if u.Key == d.Key && u.NoPrefix == d.NoPrefix && (u.Context == Global || u.Context == d.Context) {
				lost, by[d.Action] = append(lost, d), u
				return true
			}
		}
		return false
	}
	for _, b := range append(DefaultBindings(), extra...) {
		if _, over := overrides[b.Action]; !over && !taken(b) {
			m.bindings = append(m.bindings, b)
		}
	}
	m.bindings = append(m.bindings, user...)
	m.warnings = lostWarnings(m.bindings, lost, by)
	if err := m.validate(); err != nil {
		return nil, err
	}
	m.after = map[string][]Binding{Global: m.listAfter(Global)}
	for _, b := range m.bindings {
		if _, ok := m.after[b.Context]; !ok {
			m.after[b.Context] = m.listAfter(b.Context)
		}
	}
	return m, nil
}

// BuildChecked is Build with the extra bindings added one at a time: an extra that does not parse or that
// clashes with a default, a [keys] entry or an earlier extra is left out and described in conflicts, instead of
// failing the whole map. An error means the prefix or overrides alone are invalid.
func BuildChecked(prefix string, overrides map[string][]string, extra ...Binding) (m *Map, conflicts []string, err error) {
	// The first Build must already know the extra actions, or a [keys] override of an installed plugin is
	// "unknown". Their keys are irrelevant here (an overridden action's own key is never bound), so a fixed one stands in.
	var known []Binding
	for _, b := range extra {
		if _, over := overrides[b.Action]; over {
			known = append(known, Binding{Action: b.Action, Key: "f12", Context: b.Context, Desc: b.Desc})
		}
	}
	if m, err = Build(prefix, overrides, known...); err != nil {
		return nil, nil, err
	}
	var ok []Binding
	for _, b := range extra {
		cand := append(append([]Binding(nil), ok...), b)
		// the other extras with a [keys] override must be known too, or their override is "unknown action" (P1-05)
		for _, k := range known {
			if k.Action != b.Action && !hasAction(cand, k.Action) {
				cand = append(cand, k)
			}
		}
		nm, e := Build(prefix, overrides, cand...)
		if e == nil {
			found := false
			for _, x := range nm.All() {
				if x.Action == b.Action {
					found = true
				}
			}
			if !found {
				e = fmt.Errorf("[keys] %s: %s is taken by another binding", b.Action, b.Key)
			}
		}
		if e != nil {
			conflicts = append(conflicts, fmt.Sprintf("%s (%s): %v", b.Action, b.Key, e))
			continue
		}
		ok, m = cand, nm
	}
	return m, conflicts, nil
}

// lostWarnings says, per action, which [keys] entry took its key (T-P2-06): the settings dialog refuses such an
// edit (TakenFrom); a hand-written config.toml gets this warning at start and in `manydb -keys`.
func lostWarnings(bindings, lost []Binding, by map[string]Binding) []string {
	var out, order []string
	ctxs := map[string][]string{}
	for _, b := range lost {
		if ctxs[b.Action] == nil {
			order = append(order, b.Action)
		}
		ctxs[b.Action] = append(ctxs[b.Action], b.Context)
	}
	for _, a := range order {
		u, where := by[a], strings.Join(ctxs[a], ", ")
		k := Display(u.Key)
		if u.NoPrefix {
			k = "-n " + k
		}
		var left []string // the keys a still has: "now unbound" would be false while one remains
		for _, b := range bindings {
			if b.Action == a {
				d := Display(b.Key)
				if b.NoPrefix {
					d = "-n " + d
				}
				left = append(left, d)
			}
		}
		msg := fmt.Sprintf("[keys] %s = %q takes the key from %s (%s); %s is now unbound", u.Action, k, a, where, a)
		if len(left) > 0 {
			msg = fmt.Sprintf("[keys] %s = %q takes the key from %s (%s); %s keeps %s", u.Action, k, a, where, a, strings.Join(left, ", "))
		}
		out = append(out, msg)
	}
	return out
}

// Warnings are the actions a [keys] override left without a key, one line each.
func (m *Map) Warnings() []string { return m.warnings }

func hasAction(bs []Binding, action string) bool {
	for _, x := range bs {
		if x.Action == action {
			return true
		}
	}
	return false
}

func descOf(action string) string {
	for _, d := range defaults {
		if d.action == action {
			return d.desc
		}
	}
	return action
}

func (m *Map) validate() error {
	if m.Prefix == "esc" {
		return fmt.Errorf("prefix: esc cancels the prefix and cannot be the prefix")
	}
	seen := map[string]string{} // ctx|noprefix|key -> action
	for _, b := range m.bindings {
		if b.Key == "esc" {
			return fmt.Errorf("[keys] %s: esc cancels the prefix and cannot be bound", b.Action)
		}
		if b.Key == m.Prefix {
			return fmt.Errorf("[keys] %s: %s is the prefix key and cannot be bound", b.Action, Display(b.Key))
		}
		id := fmt.Sprintf("%s|%t|%s", b.Context, b.NoPrefix, b.Key)
		if prev, dup := seen[id]; dup && prev != b.Action {
			return fmt.Errorf("[keys] %s and %s are both bound to %s in %s", prev, b.Action, Display(b.Key), b.Context)
		}
		seen[id] = b.Action
	}
	return nil
}

// All returns every resolved binding (defaults with user overrides applied).
func (m *Map) All() []Binding { return append([]Binding(nil), m.bindings...) }

// Lookup resolves a key typed after the prefix: focused context first, then global.
func (m *Map) Lookup(ctx, key string) (string, bool) {
	for _, c := range []string{ctx, Global} {
		for _, b := range m.bindings {
			if !b.NoPrefix && b.Context == c && b.Key == key {
				return b.Action, true
			}
		}
		if ctx == Global {
			break
		}
	}
	return "", false
}

// Bindings lists what is valid after the prefix in ctx (focused context shadows global), for which-key,
// in defaults-table order (the web help dialog shows the same order). The terminal UI asks for it for every hint
// of every frame, so the list of each context is made once; it is shared, and callers do not change it.
func (m *Map) Bindings(ctx string) []Binding {
	if l, ok := m.after[ctx]; ok {
		return l
	}
	return m.listAfter(ctx)
}

// Shown is the key of action while ctx is focused, as every hint writes it: "C-d s", or "C-s" for a binding without the
// prefix. "" when no key there does it, also because the focused pane has another use for that key.
func (m *Map) Shown(ctx, action string) string {
	if b, ok := m.For(ctx, action); ok {
		return m.Text(b)
	}
	return ""
}

// For is the binding that does action while ctx is focused; one with the prefix goes before one without.
func (m *Map) For(ctx, action string) (Binding, bool) {
	for _, b := range m.Bindings(ctx) {
		if b.Action == action {
			return b, true
		}
	}
	for _, c := range []string{ctx, Global} {
		for _, b := range m.bindings {
			if a, _ := m.bare(ctx, b.Key); b.NoPrefix && b.Context == c && b.Action == action && a == action {
				return b, true
			}
		}
	}
	return Binding{}, false
}

// ShownAnywhere is Shown for the first pane that has a key for action, for a hint about another pane.
func (m *Map) ShownAnywhere(action string) string {
	for _, noPrefix := range []bool{false, true} {
		for _, b := range m.bindings {
			if b.Action == action && b.NoPrefix == noPrefix {
				return m.Text(b)
			}
		}
	}
	return ""
}

// Text is what is typed for b: the prefix and the key, or the key alone.
func (m *Map) Text(b Binding) string {
	if b.NoPrefix {
		return Display(b.Key)
	}
	return Display(m.Prefix) + " " + Display(b.Key)
}

// bare resolves a key typed without the prefix.
func (m *Map) bare(ctx, key string) (string, bool) {
	for _, c := range []string{ctx, Global} {
		for _, b := range m.bindings {
			if b.NoPrefix && b.Context == c && b.Key == key {
				return b.Action, true
			}
		}
	}
	return "", false
}

func (m *Map) listAfter(ctx string) []Binding {
	taken := map[string]bool{}
	var out []Binding
	for _, c := range []string{ctx, Global} {
		for _, b := range m.bindings {
			if b.NoPrefix || b.Context != c || taken[b.Key] {
				continue
			}
			taken[b.Key] = true
			out = append(out, b)
		}
		if ctx == Global {
			break
		}
	}
	return out[:len(out):len(out)] // an append by a caller copies instead of writing into the shared list
}

// Result of feeding one key press to the state machine.
type Result struct {
	Action      string // non-empty: run this action
	Pending     bool   // prefix is active, show which-key
	Passthrough bool   // deliver the key to the focused widget unchanged
	Unknown     bool   // a key after the prefix matched nothing
}

// Machine is the tmux-style prefix state machine.
type Machine struct {
	Map     *Map
	pending bool
}

func (s *Machine) Pending() bool { return s.pending }

// Feed handles one key press (canonical string) while ctx is focused.
func (s *Machine) Feed(ctx, key string) Result {
	if s.pending {
		s.pending = false
		switch {
		case key == "esc":
			return Result{}
		case key == s.Map.Prefix: // prefix twice sends the raw key, like tmux
			return Result{Passthrough: true}
		}
		if a, ok := s.Map.Lookup(ctx, key); ok {
			return Result{Action: a}
		}
		return Result{Unknown: true}
	}
	if key == s.Map.Prefix {
		s.pending = true
		return Result{Pending: true}
	}
	if a, ok := s.Map.bare(ctx, key); ok {
		return Result{Action: a}
	}
	return Result{Passthrough: true}
}

// TakenFrom reports an action that has a binding in old but none in next (same context and prefix-ness), other than
// the one being edited: a user binding wins over a default, so rebinding onto a default's key would silently remove
// that action, or just one of its context bindings such as Grid but not Results (P2-79).
func TakenFrom(old, next *Map, edited string) error {
	have := map[string]bool{}
	id := func(b Binding) string { return fmt.Sprintf("%s|%s|%t", b.Action, b.Context, b.NoPrefix) }
	for _, b := range next.All() {
		have[id(b)] = true
	}
	for _, b := range old.All() {
		if b.Action != edited && !have[id(b)] {
			return fmt.Errorf("this takes the key from %s (%s): pick another key", b.Action, Display(b.Key))
		}
	}
	return nil
}
