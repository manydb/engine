// Package schedule runs saved read-only queries on a timer and raises an alert when a result crosses a
// threshold. Schedules live in config.toml ([[schedule]]); whichever front end is running (the terminal UI or
// the web server) runs them, one process at a time, and both show the same state.
package schedule

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// MinEvery is the shortest interval: a schedule is a monitor, not a load test.
const MinEvery = 10 * time.Second

// Spec is a validated schedule.
type Spec struct {
	Name, Connection, Query, Notify string
	Every                           time.Duration
	Rule                            Rule
	Targets                         []config.AlertTarget // they may hold secrets: only their names leave this package
	Problem                         string               // why it cannot run; the others do
}

// Rule is a parsed alert condition. The zero Rule never fires.
type Rule struct {
	Subject string // "value" (the first cell of the first row) | "rows" (the row count) | "" (no rule)
	Op      string // > >= < <= = != | "changed"
	Number  float64
	Text    string // the condition as written, for messages
}

var ruleRe = regexp.MustCompile(`^(?i)\s*(?:(rows|value)\s*)?(>=|<=|!=|<>|=|==|>|<)\s*(-?\d+(?:\.\d+)?)\s*$`)

// ParseRule reads an alert condition: "> 0", "value >= 0.95", "rows > 100", "rows = 0", "changed" (the value
// differs from the previous run). "" means no alert.
func ParseRule(text string) (Rule, error) {
	t := strings.TrimSpace(text)
	if t == "" {
		return Rule{}, nil
	}
	if strings.EqualFold(t, "changed") {
		return Rule{Subject: "value", Op: "changed", Text: "changed"}, nil
	}
	m := ruleRe.FindStringSubmatch(t)
	if m == nil {
		return Rule{}, fmt.Errorf("alert %q is not a condition: want a comparison such as \"> 0\", \"rows > 100\", \"value <= 0.5\", or \"changed\"", text)
	}
	n, err := strconv.ParseFloat(m[3], 64)
	if err != nil {
		return Rule{}, fmt.Errorf("alert %q: bad number", text)
	}
	r := Rule{Subject: strings.ToLower(m[1]), Op: m[2], Number: n, Text: t}
	if r.Subject == "" {
		r.Subject = "value"
	}
	switch r.Op {
	case "==":
		r.Op = "="
	case "<>":
		r.Op = "!="
	}
	return r, nil
}

// Fires evaluates the rule. value is the first cell as text (ok false when the result has no rows or the cell is
// NULL); prev is the value of the run before (hasPrev false on the first run).
func (r Rule) Fires(value string, ok bool, rows int, prev string, hasPrev bool) (bool, error) {
	switch {
	case r.Subject == "":
		return false, nil
	case r.Op == "changed":
		return hasPrev && value != prev, nil
	}
	x := float64(rows)
	if r.Subject == "value" {
		if !ok {
			return false, nil // nothing to compare: an empty result is not a threshold crossed ("rows = 0" asks for that)
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "true", "t":
				f = 1
			case "false", "f":
				f = 0
			default:
				return false, fmt.Errorf("the alert compares a number, but the query's first value is %q", clip(value, 40))
			}
		}
		x = f
	}
	switch r.Op {
	case ">":
		return x > r.Number, nil
	case ">=":
		return x >= r.Number, nil
	case "<":
		return x < r.Number, nil
	case "<=":
		return x <= r.Number, nil
	case "=":
		return x == r.Number, nil
	case "!=":
		return x != r.Number, nil
	}
	return false, nil
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// Parse validates the configured schedules against the known connections and alert targets. Every problem is
// reported with the schedule's name, so one typo does not hide the others. A connection that is not in the list (deleted
// since, say) is no error: that schedule has a Problem and does not run.
func Parse(list []config.Schedule, conns []config.Connection, alertTargets []config.AlertTarget) ([]Spec, error) {
	var out []Spec
	var errs []string
	seen := map[string]bool{}
	known := map[string]bool{}
	for _, c := range conns {
		known[c.Name] = true
	}
	targets := map[string]config.AlertTarget{}
	for i, t := range alertTargets {
		err := t.Validate()
		if _, dup := targets[t.Name]; dup {
			err = errors.New("the name is used twice")
		}
		if t.Name == NotifyTarget {
			err = errors.New("the name is taken by the notify command")
		}
		label := t.Name
		if strings.TrimSpace(t.Name) == "" {
			label, err = fmt.Sprintf("#%d", i+1), errors.New("needs a name")
		}
		if err != nil {
			errs = append(errs, "alert_target "+label+": "+err.Error())
		}
		targets[t.Name] = t
	}
	for i, s := range list {
		name := strings.TrimSpace(s.Name)
		bad := func(format string, a ...any) {
			label := name
			if label == "" {
				label = fmt.Sprintf("#%d", i+1)
			}
			errs = append(errs, "schedule "+label+": "+fmt.Sprintf(format, a...))
		}
		if name == "" {
			bad("needs a name")
			continue
		}
		if seen[strings.ToLower(name)] {
			bad("the name is used twice")
			continue
		}
		seen[strings.ToLower(name)] = true
		if strings.TrimSpace(s.Query) == "" {
			bad("needs a query")
		}
		every, err := time.ParseDuration(strings.TrimSpace(s.Every))
		switch {
		case strings.TrimSpace(s.Every) == "":
			bad("needs every (for example \"5m\")")
		case err != nil:
			bad("every %q is not a duration (for example \"30s\", \"5m\", \"1h\")", s.Every)
		case every < MinEvery:
			bad("every %s is too often: the shortest interval is %s", s.Every, MinEvery)
		}
		rule, err := ParseRule(s.Alert)
		if err != nil {
			bad("%v", err)
		}
		spec := Spec{Name: name, Connection: s.Connection, Query: s.Query, Notify: s.Notify, Every: every, Rule: rule}
		if !known[s.Connection] {
			spec.Problem = unknown(s.Connection).Error()
		}
		for j, n := range s.Targets {
			t, ok := targets[n]
			switch {
			case !ok:
				bad("unknown alert target %q: add an [[alert_target]] with that name", n)
			case slices.Contains(s.Targets[:j], n):
				bad("the target %q is listed twice", n)
			}
			spec.Targets = append(spec.Targets, t)
		}
		out = append(out, spec)
	}
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

func unknown(conn string) error {
	return fmt.Errorf("unknown connection %q: it was renamed or deleted, or its name is misspelled; change it in the [[schedule]] of config.toml", conn)
}

// Run is the outcome of one execution.
type Run struct {
	Name   string    `json:"name"`
	Time   time.Time `json:"time"`
	Value  string    `json:"value,omitempty"` // the first cell of the first row
	Rows   int       `json:"rows"`
	Alert  bool      `json:"alert"`
	Error  string    `json:"error,omitempty"`
	Millis int64     `json:"ms"`
}

// Status is a schedule with its latest run, for the dialogs.
type Status struct {
	Spec
	Last    *Run      // nil = it has not run yet
	Since   time.Time // when the alert began (zero = not alerting)
	Next    time.Time
	Running bool
	// Deliveries is the latest attempt per target of this schedule (none = nothing sent yet).
	Deliveries []Delivery
}

// Open opens a session for a connection; close releases it. Both front ends pass their own connect function, so
// masking, the audit log and read_only apply to scheduled queries as to any other.
type Open func(ctx context.Context, c config.Connection) (sess db.Session, close func(), err error)

// Runner runs the schedules.
type Runner struct {
	specs   []Spec
	conns   map[string]config.Connection
	open    Open
	logPath string
	id      string // this runner in the lock file
	// OnAlert is called when a schedule starts alerting or recovers (alert false). It must not block.
	OnAlert func(s Spec, r Run, alert bool)
	// OnDeliveryFailed is called when an alert could not be delivered to a target. It must not block.
	OnDeliveryFailed func(s Spec, d Delivery)
	// Timeout bounds one run (default 60 s, or the interval when that is shorter).
	Timeout time.Duration

	mu        sync.Mutex
	state     map[string]*Status
	prev      map[string]string
	hasPrev   map[string]bool
	delivered map[string]map[string]Delivery // schedule -> target -> latest
	stop      context.CancelFunc
	wg        sync.WaitGroup
	leader    bool
	now       func() time.Time
}

// New builds a runner. dataDir holds schedule.log (one JSON line per run) and the lock that keeps a second
// process from running the same schedules.
func New(specs []Spec, conns []config.Connection, open Open, dataDir string) *Runner {
	r := &Runner{specs: specs, conns: map[string]config.Connection{}, open: open, logPath: filepath.Join(dataDir, "schedule.log"), id: rand.Text(),
		state: map[string]*Status{}, prev: map[string]string{}, hasPrev: map[string]bool{}, delivered: map[string]map[string]Delivery{}, now: time.Now}
	for _, c := range conns {
		r.conns[c.Name] = c
	}
	for _, s := range specs {
		r.state[s.Name] = &Status{Spec: s}
		if s.Problem != "" {
			r.state[s.Name].Last = &Run{Name: s.Name, Time: r.now(), Error: s.Problem}
		}
	}
	return r
}

func (r *Runner) lockPath() string { return filepath.Join(filepath.Dir(r.logPath), "schedule.lock") }

const (
	heartbeat = 15 * time.Second
	stale     = 50 * time.Second // a lock not refreshed for this long belongs to a process that is gone
)

// claim takes the lock when nobody holds a fresh one. The lock is a file whose modification time its owner
// refreshes; that works the same on every platform and survives a crashed owner. It holds a random id: two containers
// that share the folder often have the same process id.
func (r *Runner) claim() bool {
	path := r.lockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false
	}
	if raw, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(raw)) != r.id {
		if st, err := os.Stat(path); err == nil && r.now().Sub(st.ModTime()) < stale {
			return false
		}
	}
	if err := os.WriteFile(path, []byte(r.id), 0o600); err != nil {
		return false
	}
	return r.owns() // two starters wrote at once: the one whose id is in the file keeps it
}

// owns reports whether the lock is still this runner's.
func (r *Runner) owns() bool {
	raw, err := os.ReadFile(r.lockPath())
	return err == nil && strings.TrimSpace(string(raw)) == r.id
}

// beat is one heartbeat: it claims or refreshes the lock. After the computer slept every lock looks old, so its owner,
// who slept too, gets this heartbeat to refresh it before anybody takes it over.
func (r *Runner) beat(last *time.Time) bool {
	now := r.now().Round(0) // wall clock: the monotonic one stands still during the sleep
	slept := !last.IsZero() && now.Sub(*last) > 2*heartbeat
	*last = now
	return (!slept || r.owns()) && r.claim()
}

// Start runs every schedule until ctx ends or Stop is called. The first run of each is staggered a little so
// they do not all connect at once.
func (r *Runner) Start(ctx context.Context) {
	if len(r.specs) == 0 {
		return
	}
	ctx, r.stop = context.WithCancel(ctx)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		started := false
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		var last time.Time
		for {
			held := r.beat(&last)
			r.mu.Lock()
			r.leader = held
			r.mu.Unlock()
			if held && !started {
				started = true
				for i, s := range r.specs {
					if s.Problem != "" {
						continue
					}
					r.wg.Add(1)
					go r.loop(ctx, s, time.Duration(i)*time.Second+2*time.Second)
				}
			}
			select {
			case <-ctx.Done():
				if r.owns() {
					os.Remove(r.lockPath())
				}
				return
			case <-t.C:
			}
		}
	}()
}

// Stop ends the runner and waits for running queries to return.
func (r *Runner) Stop() {
	if r.stop != nil {
		r.stop()
		r.wg.Wait()
	}
}

// Renamed tells the runner that the connection from is now called to; its schedules go on under the new name.
func (r *Runner) Renamed(from, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.conns[from]; ok {
		delete(r.conns, from)
		c.Name = to
		r.conns[to] = c
	}
	for _, st := range r.state {
		if st.Connection == from {
			st.Connection = to
		}
	}
}

// Leader says whether this process is the one running the schedules.
func (r *Runner) Leader() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leader
}

func (r *Runner) loop(ctx context.Context, s Spec, first time.Duration) {
	defer r.wg.Done()
	timer := time.NewTimer(first)
	defer timer.Stop()
	r.setNext(s.Name, r.now().Add(first))
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if r.owns() { // another process may have taken over since the last heartbeat
			r.RunNow(ctx, s.Name)
		}
		r.setNext(s.Name, r.now().Add(s.Every))
		timer.Reset(s.Every)
	}
}

func (r *Runner) setNext(name string, t time.Time) {
	r.mu.Lock()
	if st := r.state[name]; st != nil {
		st.Next = t
	}
	r.mu.Unlock()
}

// RunNow executes one schedule now and records the outcome. A schedule that is already running is not started
// a second time; its name unknown is an error.
func (r *Runner) RunNow(ctx context.Context, name string) (Run, error) {
	r.mu.Lock()
	st := r.state[name]
	if st == nil {
		r.mu.Unlock()
		return Run{}, fmt.Errorf("no schedule named %q", name)
	}
	if st.Running {
		r.mu.Unlock()
		return Run{}, fmt.Errorf("schedule %q is already running", name)
	}
	st.Running = true
	s := st.Spec
	prev, hasPrev := r.prev[name], r.hasPrev[name]
	r.mu.Unlock()

	run := r.execute(ctx, s, prev, hasPrev)

	r.mu.Lock()
	st.Running = false
	was := !st.Since.IsZero()
	st.Last = &run
	if run.Error == "" {
		r.prev[name], r.hasPrev[name] = run.Value, true
	}
	changed := false
	switch {
	case run.Alert && !was:
		st.Since, changed = run.Time, true
	case !run.Alert && run.Error == "" && was: // a failed run says nothing about the condition: the alert stays
		st.Since, changed = time.Time{}, true
	}
	onAlert := r.OnAlert
	r.mu.Unlock()

	r.appendLog(run)
	if changed {
		if onAlert != nil {
			onAlert(s, run, run.Alert)
		}
		if run.Alert {
			go r.deliver(context.Background(), s, alertMsg{Schedule: s.Name, Connection: s.Connection, Condition: s.Rule.Text, Value: run.Value, Rows: run.Rows,
				Message: Message(s, run, true), Time: run.Time})
		}
	}
	return run, nil
}

func (r *Runner) execute(ctx context.Context, s Spec, prev string, hasPrev bool) Run {
	start := r.now()
	run := Run{Name: s.Name, Time: start}
	fail := func(err error) Run {
		run.Error, run.Millis = err.Error(), r.now().Sub(start).Milliseconds()
		return run
	}
	r.mu.Lock()
	c, ok := r.conns[s.Connection]
	r.mu.Unlock()
	if !ok {
		return fail(unknown(s.Connection))
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = min(60*time.Second, s.Every)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sess, closer, err := r.open(ctx, c)
	if err != nil {
		return fail(err)
	}
	defer closer()
	// A schedule runs unattended, so it only reads: nothing asks before a statement that changes data.
	if !db.IsReadOnly(sess.Caps().Lexer(), s.Query) {
		return fail(errors.New("the query changes data (or is more than one statement): a schedule only reads"))
	}
	res, err := sess.Exec(ctx, s.Query, 1000)
	if err != nil {
		return fail(err)
	}
	valueOK := false
	if res != nil {
		run.Rows = len(res.Rows)
		if len(res.Rows) > 0 && len(res.Rows[0]) > 0 && !db.IsNull(res.Rows[0][0]) {
			run.Value, valueOK = db.FormatValue(res.Rows[0][0]), true
		}
	}
	run.Millis = r.now().Sub(start).Milliseconds()
	alert, err := s.Rule.Fires(run.Value, valueOK, run.Rows, prev, hasPrev)
	if err != nil {
		run.Error = err.Error()
		return run
	}
	run.Alert = alert
	return run
}

const maxLog = 8 << 20

// deliveryLine is a line of the log about a delivery; it has no name, so readers of runs skip it.
type deliveryLine struct {
	Schedule string    `json:"schedule"`
	Delivery *Delivery `json:"delivery"`
}

func (r *Runner) appendLog(entry any) {
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(r.logPath), 0o700) != nil {
		return
	}
	if st, err := os.Stat(r.logPath); err == nil && st.Size() > maxLog {
		os.Rename(r.logPath, r.logPath+".1")
	}
	f, err := os.OpenFile(r.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	f.Write(append(line, '\n'))
	f.Close()
}

// Status lists every schedule by name. In a process that is not the leader the latest runs come from the log
// the leader writes.
func (r *Runner) Status() []Status {
	r.mu.Lock()
	leader := r.leader
	out := make([]Status, 0, len(r.state))
	delivered := map[string]map[string]Delivery{}
	for n, m := range r.delivered {
		delivered[n] = maps.Clone(m)
	}
	for _, st := range r.state {
		c := *st
		if st.Last != nil {
			l := *st.Last
			c.Last = &l
		}
		out = append(out, c)
	}
	r.mu.Unlock()
	if !leader {
		latest, logged := readLog(r.logPath)
		for n, m := range logged {
			for t, d := range m {
				if delivered[n] == nil {
					delivered[n] = map[string]Delivery{}
				}
				if d.Time.After(delivered[n][t].Time) {
					delivered[n][t] = d
				}
			}
		}
		for i := range out {
			if l, ok := latest[out[i].Name]; ok && (out[i].Last == nil || l.Time.After(out[i].Last.Time)) {
				l := l
				out[i].Last = &l
				if l.Alert {
					out[i].Since = l.Time
				}
				out[i].Next = l.Time.Add(out[i].Every)
			}
		}
	}
	for i := range out {
		for _, t := range out[i].Outlets() {
			if d, ok := delivered[out[i].Name][t]; ok {
				out[i].Deliveries = append(out[i].Deliveries, d)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// Latest reads the newest run of each schedule from a log file.
func Latest(path string) map[string]Run {
	runs, _ := readLog(path)
	return runs
}

// readLog reads the newest run of each schedule and the newest delivery to each of its targets.
func readLog(path string) (map[string]Run, map[string]map[string]Delivery) {
	runs, sent := map[string]Run{}, map[string]map[string]Delivery{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return runs, sent
	}
	for _, line := range strings.Split(string(raw), "\n") {
		var e struct {
			Run
			deliveryLine
		}
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		if e.Name != "" {
			runs[e.Name] = e.Run
		}
		if d := e.Delivery; d != nil {
			if sent[e.Schedule] == nil {
				sent[e.Schedule] = map[string]Delivery{}
			}
			sent[e.Schedule][d.Target] = *d
		}
	}
	return runs, sent
}

// Message is the one-line text of an alert change.
func Message(s Spec, r Run, alert bool) string {
	if !alert {
		return fmt.Sprintf("Schedule %s is back to normal", s.Name)
	}
	what := "value " + clip(r.Value, 60)
	if s.Rule.Subject == "rows" {
		what = fmt.Sprintf("%d rows", r.Rows)
	}
	return fmt.Sprintf("Schedule %s: %s (alert %s)", s.Name, what, s.Rule.Text)
}

// notify runs the schedule's command through the shell with the alert in its environment. The command is the
// user's own, from their config file; the values from the database are passed as environment variables, never
// spliced into the command line.
func notify(ctx context.Context, s Spec, m alertMsg) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sh, flag := "/bin/sh", "-c"
	if runtime.GOOS == "windows" {
		sh, flag = "cmd", "/C"
	}
	cmd := exec.CommandContext(ctx, sh, flag, s.Notify)
	cmd.Env = append(os.Environ(), "MANYDB_SCHEDULE="+s.Name, "MANYDB_CONNECTION="+s.Connection, "MANYDB_VALUE="+m.Value,
		"MANYDB_ROWS="+strconv.Itoa(m.Rows), "MANYDB_ALERT="+s.Rule.Text, "MANYDB_MESSAGE="+m.Message)
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("timed out")
	}
	return err // an exit status: what the command printed is not kept, it may hold a secret
}
