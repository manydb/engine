package schedule

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestParseRule(t *testing.T) {
	for in, want := range map[string]Rule{
		"> 0": {"value", ">", 0, "> 0"}, " rows>=100 ": {"rows", ">=", 100, "rows>=100"}, "VALUE <= 0.5": {"value", "<=", 0.5, "VALUE <= 0.5"},
		"== -3": {"value", "=", -3, "== -3"}, "rows <> 0": {"rows", "!=", 0, "rows <> 0"}, "Changed": {"value", "changed", 0, "changed"}, "": {}, "   ": {},
	} {
		got, err := ParseRule(in)
		if err != nil || got != want {
			t.Errorf("ParseRule(%q) = %+v %v, want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"big", "> ", "> x", "rows", "value > 1 or 2", "> 1; DROP", "count > 1", ">> 1", "> 1e9999x"} {
		if _, err := ParseRule(bad); err == nil {
			t.Errorf("ParseRule(%q) accepted", bad)
		}
	}
}

func TestRuleFires(t *testing.T) {
	rule := func(s string) Rule { r, _ := ParseRule(s); return r }
	for _, c := range []struct {
		rule, value   string
		ok            bool
		rows          int
		prev          string
		hasPrev, want bool
	}{
		{"> 0", "1", true, 1, "", false, true}, {"> 0", "0", true, 1, "", false, false}, {"> 0", " 2.5 ", true, 1, "", false, true},
		{"> 0", "", false, 0, "", false, false}, // no rows: nothing crossed
		{"rows = 0", "", false, 0, "", false, true}, {"rows > 2", "x", true, 3, "", false, true}, {"rows > 2", "x", true, 2, "", false, false},
		{"!= 1", "1.0", true, 1, "", false, false}, {"<= -1", "-1", true, 1, "", false, true}, {"= 1", "true", true, 1, "", false, true}, {"= 0", "FALSE", true, 1, "", false, true},
		{"changed", "a", true, 1, "", false, false}, {"changed", "a", true, 1, "a", true, false}, {"changed", "b", true, 1, "a", true, true}, {"changed", "", false, 0, "a", true, true},
		{"", "999", true, 9, "", false, false},
	} {
		got, err := rule(c.rule).Fires(c.value, c.ok, c.rows, c.prev, c.hasPrev)
		if err != nil || got != c.want {
			t.Errorf("%q on value %q (ok=%v rows=%d prev=%q/%v) = %v %v, want %v", c.rule, c.value, c.ok, c.rows, c.prev, c.hasPrev, got, err, c.want)
		}
	}
	if _, err := rule("> 0").Fires("abc", true, 1, "", false); err == nil || !strings.Contains(err.Error(), "abc") {
		t.Errorf("a value that is not a number: %v", err)
	}
	if _, err := rule("rows > 0").Fires("abc", true, 1, "", false); err != nil {
		t.Errorf("a row-count rule does not read the value: %v", err)
	}
}

func TestParseSchedules(t *testing.T) {
	conns := []config.Connection{{Name: "prod"}}
	ok := []config.Schedule{{Name: " jobs ", Connection: "prod", Query: "SELECT 1", Every: "5m", Alert: "> 0", Notify: "true"}, {Name: "plain", Connection: "prod", Query: "SELECT 2", Every: "10s"}}
	specs, err := Parse(ok, conns, nil)
	if err != nil || len(specs) != 2 || specs[0].Name != "jobs" || specs[0].Every != 5*time.Minute || specs[0].Rule.Op != ">" || specs[1].Rule.Subject != "" {
		t.Fatalf("%+v %v", specs, err)
	}
	if s, err := Parse(nil, conns, nil); err != nil || len(s) != 0 {
		t.Errorf("no schedules: %v %v", s, err)
	}
	bad := []config.Schedule{
		{Connection: "prod", Query: "SELECT 1", Every: "1m"},
		{Name: "a", Connection: "nope", Query: "SELECT 1", Every: "1m"},
		{Name: "b", Connection: "prod", Query: " ", Every: "1m"},
		{Name: "c", Connection: "prod", Query: "SELECT 1"},
		{Name: "d", Connection: "prod", Query: "SELECT 1", Every: "soon"},
		{Name: "e", Connection: "prod", Query: "SELECT 1", Every: "5s"},
		{Name: "f", Connection: "prod", Query: "SELECT 1", Every: "1m", Alert: "loud"},
		{Name: "g", Connection: "prod", Query: "SELECT 1", Every: "1m"}, {Name: "G", Connection: "prod", Query: "SELECT 1", Every: "1m"},
		{Name: "h", Connection: "prod", Query: "SELECT 1", Every: "-1m"},
	}
	_, err = Parse(bad, conns, nil)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"schedule #1: needs a name", "schedule b: needs a query", "schedule c: needs every", `"soon" is not a duration`,
		"schedule e: every 5s is too often", "schedule f: alert", "schedule G: the name is used twice", "schedule h: every -1m is too often"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

// A schedule whose connection is gone does not stop the ones around it.
func TestOneScheduleWithoutItsConnection(t *testing.T) {
	list := []config.Schedule{{Name: "a", Connection: "prod", Query: "SELECT 1", Every: "1m"}, {Name: "b", Connection: "gone", Query: "SELECT 1", Every: "1m"}, {Name: "c", Connection: "prod", Query: "SELECT 1", Every: "1m"}}
	conns := []config.Connection{{Name: "prod"}}
	specs, err := Parse(list, conns, nil)
	if err != nil || len(specs) != 3 {
		t.Fatalf("%v %v", specs, err)
	}
	e := &engine{}
	r := New(specs, conns, func(_ context.Context, c config.Connection) (db.Session, func(), error) {
		if c.Name != "prod" && c.Name != "live" {
			t.Errorf("opened %q", c.Name)
		}
		return e, func() {}, nil
	}, t.TempDir())
	st := r.Status()
	if len(st) != 3 || st[0].Last != nil || st[2].Last != nil || st[1].Last == nil || !strings.Contains(st[1].Last.Error, `unknown connection "gone"`) {
		t.Fatalf("%+v", st)
	}
	for _, n := range []string{"a", "c"} {
		if run, err := r.RunNow(ctx, n); err != nil || run.Error != "" {
			t.Errorf("%s: %+v %v", n, run, err)
		}
	}
	if run, _ := r.RunNow(ctx, "b"); !strings.Contains(run.Error, `unknown connection "gone"`) {
		t.Errorf("b: %+v", run)
	}
	r.Renamed("prod", "live")
	if run, _ := r.RunNow(ctx, "a"); run.Error != "" || r.Status()[0].Connection != "live" {
		t.Errorf("after the rename: %+v %+v", run, r.Status()[0])
	}
}

// engine is a scripted session: each Exec pops the next answer.
type engine struct {
	db.Session
	mu      sync.Mutex
	answers []any // *db.Result or error
	ran     []string
	opens   int
	closes  int
	block   chan struct{}
}

func (e *engine) Caps() db.Capabilities { return db.Capabilities{Dialect: "postgres"} }
func (e *engine) Exec(ctx context.Context, stmt string, _ int) (*db.Result, error) {
	e.mu.Lock()
	e.ran = append(e.ran, stmt)
	block := e.block
	var a any
	if len(e.answers) > 0 {
		a, e.answers = e.answers[0], e.answers[1:]
	}
	e.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	switch x := a.(type) {
	case error:
		return nil, x
	case *db.Result:
		return x, nil
	}
	return &db.Result{HasRows: true}, nil
}

func (e *engine) open(context.Context, config.Connection) (db.Session, func(), error) {
	e.mu.Lock()
	e.opens++
	e.mu.Unlock()
	return e, func() { e.mu.Lock(); e.closes++; e.mu.Unlock() }, nil
}

func one(v any) *db.Result {
	return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "n"}}, Rows: [][]any{{v}}}
}

func runner(t *testing.T, e *engine, alert, query string) (*Runner, *[]string) {
	t.Helper()
	specs, err := Parse([]config.Schedule{{Name: "jobs", Connection: "prod", Query: query, Every: "1m", Alert: alert}}, []config.Connection{{Name: "prod"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := New(specs, []config.Connection{{Name: "prod"}}, e.open, t.TempDir())
	var events []string
	r.OnAlert = func(s Spec, run Run, alert bool) { events = append(events, Message(s, run, alert)) }
	return r, &events
}

var ctx = context.Background()

func TestAlertTransitions(t *testing.T) {
	e := &engine{answers: []any{one(int64(0)), one(int64(3)), one(int64(5)), errors.New("connection reset"), one(int64(0)), one(nil)}}
	r, events := runner(t, e, "> 0", "SELECT count(*) FROM failed")
	steps := []struct {
		alert  bool
		err    string
		events int
		since  bool
	}{{false, "", 0, false}, {true, "", 1, true}, {true, "", 1, true}, {false, "connection reset", 1, true}, {false, "", 2, false}, {false, "", 2, false}}
	for i, want := range steps {
		run, err := r.RunNow(ctx, "jobs")
		if err != nil {
			t.Fatal(err)
		}
		st := r.Status()[0]
		if run.Alert != want.alert || !strings.Contains(run.Error, want.err) || (want.err == "") != (run.Error == "") || len(*events) != want.events || st.Since.IsZero() == want.since {
			t.Errorf("step %d: run %+v, %d events, alerting since %v; want %+v", i, run, len(*events), st.Since, want)
		}
	}
	if (*events)[0] != "Schedule jobs: value 3 (alert > 0)" || (*events)[1] != "Schedule jobs is back to normal" {
		t.Errorf("events %q", *events)
	}
	if e.opens != 6 || e.closes != 6 {
		t.Errorf("every run opens and closes its session: %d/%d", e.opens, e.closes)
	}
	st := r.Status()[0]
	if st.Last == nil || st.Last.Rows != 1 || st.Last.Value != "" || st.Running {
		t.Errorf("a NULL value: %+v", st.Last)
	}
	latest := Latest(filepath.Join(filepath.Dir(r.logPath), "schedule.log"))
	if l, ok := latest["jobs"]; !ok || l.Rows != 1 || l.Alert {
		t.Errorf("log %+v", latest)
	}
	raw, _ := os.ReadFile(r.logPath)
	if n := strings.Count(string(raw), "\n"); n != 6 {
		t.Errorf("%d log lines, want 6", n)
	}
}

func TestChangedAndRowRules(t *testing.T) {
	e := &engine{answers: []any{one("v1"), one("v1"), errors.New("down"), one("v2"), one("v2")}}
	r, events := runner(t, e, "changed", "SELECT version()")
	var got []bool
	for i := 0; i < 5; i++ {
		run, _ := r.RunNow(ctx, "jobs")
		got = append(got, run.Alert)
	}
	if want := []bool{false, false, false, true, false}; strings.Join(strings.Fields(strings.Trim(strings.ReplaceAll(strings.ReplaceAll(sprint(got), "true", "T"), "false", "F"), "[]")), "") != "FFFTF" {
		t.Errorf("changed compares with the last run that worked: %v, want %v", got, want)
	}
	if len(*events) != 2 {
		t.Errorf("events %q", *events)
	}
	many := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "a"}}, Rows: [][]any{{"not a number"}, {"x"}, {"y"}}}
	e2 := &engine{answers: []any{many, &db.Result{HasRows: true}}}
	r2, ev2 := runner(t, e2, "rows > 2", "SELECT * FROM stuck")
	if run, _ := r2.RunNow(ctx, "jobs"); !run.Alert || run.Error != "" {
		t.Errorf("row rule on text values: %+v", run)
	}
	if run, _ := r2.RunNow(ctx, "jobs"); run.Alert || run.Rows != 0 {
		t.Errorf("empty result: %+v", run)
	}
	if (*ev2)[0] != "Schedule jobs: 3 rows (alert rows > 2)" {
		t.Errorf("%q", *ev2)
	}
	e3 := &engine{answers: []any{one("abc")}}
	r3, ev3 := runner(t, e3, "> 1", "SELECT name FROM t")
	if run, _ := r3.RunNow(ctx, "jobs"); run.Alert || !strings.Contains(run.Error, "compares a number") || len(*ev3) != 0 {
		t.Errorf("a text value under a numeric rule is an error, not an alert: %+v", run)
	}
}

func sprint(b []bool) string {
	out := "["
	for i, v := range b {
		if i > 0 {
			out += " "
		}
		if v {
			out += "true"
		} else {
			out += "false"
		}
	}
	return out + "]"
}

func TestOnlyReadsAndFailures(t *testing.T) {
	for _, q := range []string{"DELETE FROM t", "SELECT 1; DROP TABLE t", "UPDATE t SET a = 1", "CALL p()", "WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x"} {
		e := &engine{}
		r, _ := runner(t, e, "", q)
		run, _ := r.RunNow(ctx, "jobs")
		if !strings.Contains(run.Error, "only reads") || len(e.ran) != 0 {
			t.Errorf("%q: %+v, ran %v", q, run, e.ran)
		}
	}
	e := &engine{}
	r, _ := runner(t, e, "", "SELECT 1")
	if _, err := r.RunNow(ctx, "nope"); err == nil {
		t.Error("ran an unknown schedule")
	}
	r.open = func(context.Context, config.Connection) (db.Session, func(), error) {
		return nil, nil, errors.New("password authentication failed")
	}
	if run, _ := r.RunNow(ctx, "jobs"); !strings.Contains(run.Error, "password authentication failed") {
		t.Errorf("connect failure: %+v", run)
	}
	delete(r.conns, "prod")
	if run, _ := r.RunNow(ctx, "jobs"); !strings.Contains(run.Error, "unknown connection") {
		t.Errorf("a connection removed meanwhile: %+v", run)
	}
}

func TestTimeoutAndNoOverlap(t *testing.T) {
	e := &engine{block: make(chan struct{})}
	r, _ := runner(t, e, "", "SELECT pg_sleep(100)")
	r.Timeout = 50 * time.Millisecond
	start := time.Now()
	run, _ := r.RunNow(ctx, "jobs")
	if run.Error == "" || time.Since(start) > 5*time.Second {
		t.Errorf("a query past its timeout: %+v after %s", run, time.Since(start))
	}
	r.Timeout = 10 * time.Second
	done := make(chan Run)
	go func() { run, _ := r.RunNow(ctx, "jobs"); done <- run }()
	for i := 0; i < 200 && !r.Status()[0].Running; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := r.RunNow(ctx, "jobs"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second run started while the first was running: %v", err)
	}
	close(e.block)
	if run := <-done; run.Error != "" {
		t.Errorf("first run: %+v", run)
	}
}

func TestStartRunsOnATimerAndOneProcessLeads(t *testing.T) {
	e := &engine{}
	dir := t.TempDir()
	specs, _ := Parse([]config.Schedule{{Name: "tick", Connection: "prod", Query: "SELECT 1", Every: "10s"}}, []config.Connection{{Name: "prod"}}, nil)
	first := New(specs, []config.Connection{{Name: "prod"}}, e.open, dir)
	if !first.claim() {
		t.Fatal("could not take a free lock")
	}
	if !first.claim() {
		t.Error("the owner lost its own lock on the next heartbeat")
	}
	other := New(specs, []config.Connection{{Name: "prod"}}, e.open, dir)
	os.WriteFile(other.lockPath(), []byte("999999"), 0o600) // held by another live process
	if other.claim() {
		t.Error("took a lock that another process refreshed just now")
	}
	old := time.Now().Add(-2 * stale)
	os.Chtimes(other.lockPath(), old, old)
	if !other.claim() {
		t.Error("a lock left by a dead process was never taken over")
	}
	// not the leader: the state shown comes from the log the leader writes
	os.WriteFile(filepath.Join(dir, "schedule.log"), []byte(`{"name":"tick","time":"2026-01-01T00:00:00Z","value":"7","rows":1,"alert":true,"ms":3}`+"\n"+`garbage`+"\n"), 0o600)
	follower := New(specs, []config.Connection{{Name: "prod"}}, e.open, dir)
	st := follower.Status()
	if len(st) != 1 || st[0].Last == nil || st[0].Last.Value != "7" || st[0].Since.IsZero() {
		t.Errorf("follower status %+v", st)
	}
	// Start with nothing to run returns at once; Stop is safe either way
	empty := New(nil, nil, e.open, dir)
	empty.Start(ctx)
	empty.Stop()
	os.Remove(other.lockPath())
	live := New(specs, []config.Connection{{Name: "prod"}}, e.open, t.TempDir())
	cctx, cancel := context.WithCancel(ctx)
	live.Start(cctx)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && live.Status()[0].Last == nil {
		time.Sleep(50 * time.Millisecond)
	}
	if !live.Leader() || live.Status()[0].Last == nil || live.Status()[0].Next.IsZero() {
		t.Errorf("the first run did not happen: leader=%v %+v", live.Leader(), live.Status()[0])
	}
	cancel()
	live.Stop()
	if _, err := os.Stat(live.lockPath()); err == nil {
		t.Error("the lock was left behind after a clean stop")
	}
}

func TestNotifyCommandGetsTheAlertInItsEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is a POSIX shell line")
	}
	out := filepath.Join(t.TempDir(), "out.txt")
	e := &engine{answers: []any{one("5; rm -rf / $(evil) `x`")}}
	specs, _ := Parse([]config.Schedule{{Name: "n", Connection: "prod", Query: "SELECT 1", Every: "1m", Alert: "changed", Notify: `printf '%s|%s|%s' "$MANYDB_SCHEDULE" "$MANYDB_VALUE" "$MANYDB_ALERT" > ` + out}}, []config.Connection{{Name: "prod"}}, nil)
	r := New(specs, []config.Connection{{Name: "prod"}}, e.open, t.TempDir())
	r.prev["n"], r.hasPrev["n"] = "old", true
	if run, _ := r.RunNow(ctx, "n"); !run.Alert {
		t.Fatalf("%+v", run)
	}
	var got []byte
	for i := 0; i < 100 && len(got) == 0; i++ {
		time.Sleep(30 * time.Millisecond)
		got, _ = os.ReadFile(out)
	}
	if string(got) != "n|5; rm -rf / $(evil) `x`|changed" {
		t.Errorf("the value reaches the command as data, never as shell text: %q", got)
	}
}

func TestOnlyTheLockHolderRuns(t *testing.T) {
	dir, e := t.TempDir(), &engine{}
	conns := []config.Connection{{Name: "prod"}}
	specs, _ := Parse([]config.Schedule{{Name: "tick", Connection: "prod", Query: "SELECT 1", Every: "10s"}}, conns, nil)
	specs[0].Every = 5 * time.Millisecond
	mine, other := New(specs, conns, e.open, dir), New(specs, conns, e.open, dir)
	if !mine.claim() || other.claim() { // both have this test's process id, as two containers may
		t.Fatal("two runners share the lock")
	}
	runs := func() int { e.mu.Lock(); defer e.mu.Unlock(); return len(e.ran) }
	cctx, cancel := context.WithCancel(ctx)
	mine.wg.Add(1)
	go mine.loop(cctx, specs[0], 0)
	for deadline := time.Now().Add(5 * time.Second); runs() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if runs() == 0 {
		t.Fatal("the holder does not run")
	}
	os.WriteFile(other.lockPath(), []byte(other.id), 0o600) // the other one took over
	time.Sleep(50 * time.Millisecond)                       // a run that had begun ends
	before := runs()
	time.Sleep(100 * time.Millisecond)
	if n := runs(); n != before {
		t.Errorf("%d runs after the lock was lost", n-before)
	}
	cancel()
	mine.wg.Wait()

	// stopping a runner that lost the lock leaves the new owner's file
	third := New(specs, conns, e.open, dir)
	third.Start(ctx)
	third.Stop()
	if !other.owns() {
		t.Error("the owner's lock was removed")
	}
}

func TestASleepIsNotATakeover(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	owner, other := New(nil, nil, nil, dir), New(nil, nil, nil, dir)
	owner.now, other.now = func() time.Time { return now }, func() time.Time { return now }
	var a, b time.Time
	if !owner.beat(&a) || other.beat(&b) {
		t.Fatal("the first one holds the lock")
	}
	now = now.Add(time.Hour) // both slept; the other wakes first and sees a lock an hour old
	if other.beat(&b) {
		t.Fatal("took the lock of an owner that only slept")
	}
	if !owner.beat(&a) {
		t.Fatal("the owner lost its lock")
	}
	os.Chtimes(owner.lockPath(), now, now)
	for range 4 { // the owner is gone: a later heartbeat takes over
		now = now.Add(heartbeat)
		other.beat(&b)
	}
	if !other.owns() {
		t.Fatal("a dead owner's lock was never taken")
	}
}
