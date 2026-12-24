package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/store"
)

type resultView struct {
	title   string
	grid    *Grid
	msg     string
	hint    string // the line of msg about its parameters (paramsHint), shown also when msg does not fit
	isErr   bool
	hasRows bool
	took    time.Duration
	trunc   bool
	rows    int
	stmt    string
	pinned  bool       // survives the next run
	ref     *db.ObjRef // set when the result maps to one table and can be edited
	find    FindSpec
	raw     *db.Result // the rows as the server sent them: export and chart read these
	chart   bool       // show the chart instead of the grid
	cursor  db.Cursor  // the result was cut and is still open on the server: load more reads on in it (nil = it re-runs)
	grown   db.Grown   // puts the later pages below the rows that are there
	page    int        // rows of the first page: how many load more reads from the cursor
	limit   int        // row limit this result was fetched with when "load more" raised it
	follows bool       // not the first result of its statement
	msgView bool       // show the message lines (notices, status) instead of the rows

	cols       []db.Column  // of ref
	on         [2]string    // the database and schema that a bare table name was looked up in (readOn)
	keep       []pendingRow // edits of the result that this one replaces, for when its rows can be edited (reloadKeeping)
	otherNames bool         // read where a table name can mean another table than on the workspace (see queryTab.otherNames)
}

type queryTab struct {
	ws           *Workspace
	id           int
	name         string
	restored     bool // it came back from the last time: saved again also with auto_save_tabs = first
	ed           *Editor
	other        *Editor // split_down: the second editor of the stack; ed is always the focused one
	fileEd       *Editor // the editor that holds file's text (split_down/swap move the focus, not the file)
	focusBottom  bool    // ed is the lower editor of the stack
	res          []*resultView
	rc           int
	focusResults bool
	hideResults  bool

	running bool
	cancel  context.CancelFunc
	queue   []db.Stmt
	before  string // the statement of this run that was sent last
	batch   int
	started time.Time
	limit   int
	status  string
	said    int // App.toastSeq of the last message about what this tab ran (own)

	selKey   selKey // the selection that selCount counts the statements of (runs)
	selCount int

	cols       map[string][]string    // refKey (schema.table as written) -> column names (autocomplete)
	schemaObjs map[string][]db.Object // lower-case schema -> its objects, for shop.<table> outside the sidebar's schema

	find     finder // keys for the completion that the sidebar does not list
	loading  map[string]bool
	savedAs  string  // path of the saved query this tab edits (auto-save)
	savedSQL *string // what the file of savedAs held when it was last read or written; the writes to it run one by one and keep it
	lastAuto string
	autoBusy bool // a write to savedAs is on its way (updateSaved)
	firstErr int  // index of the first failed result in this batch, -1 if none
	replace  int  // >= 0: the next result replaces this index instead of starting a new set
	closed   bool
	grow     bool              // the run behind replace is a load more of an editable result: its new rows are added (regrown)
	keep     bool              // the re-run in place of result replace gets its pending edits
	more     bool              // the re-run in place of result replace is a load more
	override int               // row limit for the next fetch (load more); 0 = t.limit
	edFind   string            // last editor search text
	unbound  map[string]string // unboundKey(bound statement) -> the text as typed: history and the console never see variable values
	pinning  bool              // a pin or unpin is in flight
	pin      db.Session        // a dedicated connection (db.Pinner): every statement of this tab runs on it
	shares   bool              // the run is on the workspace's session, so a USE in it moves the workspace
	at       db.Stmt           // the statement sent last
	pinWant  bool              // the batch needs one connection (db.OneConnection) and the tab is not pinned: its first statement pins (see next)
	autoPin  bool              // a batch made the pin (see pinWant): it is released again when the batch is over and no transaction is open
	writes   []string          // statements that wrote, which the tabs of their tables have not heard of yet (noteWrite)
	inTx     bool              // a transaction is open on pin (the server's answer, db.InTx, else a guess from the statements)
	moved    bool              // a statement changed what table names mean on pin (db.MovesNames)
	slowDlg  *pickerDlg        // the open "taking too long" prompt
	file     string            // the .sql file this tab was opened from (open_file), "" = none
	fileText string            // the file's text as last read or written: the tab is modified when the editor differs
	resBarW  int               // the cells the result tabs had when last drawn, for clicks on them
	sum      *batchSummary     // a run of more than summaryOver statements keeps one summary instead of a result tab each
	names    textNames         // the tables and qualifiers the editor text names, kept until the text changes (see named)

	fileRaw atomic.Pointer[string] // the file's bytes as last read or written; for the jobs that write it
}

// textNames is what completion and prefetch read out of the whole editor text.
type textNames struct {
	ok    bool
	text  string
	refs  []string // refKey of every table the text names (tableRefs), each once, in the order they first appear
	quals []string // every word that stands before a dot, lower case, each once, in the order they first appear
}

// named returns the tables and the qualifiers the editor text names. Both are asked for on every key, by prefetch and
// by completion, and finding them is a pass over the whole text: it is made once per change of the text.
func (t *queryTab) named() *textNames {
	text := t.ed.Text()
	if n := &t.names; !n.ok || n.text != text {
		*n = textNames{ok: true, text: text}
		seen := map[string]bool{}
		for _, r := range tableRefs(text) {
			if !seen[r.key] {
				seen[r.key] = true
				n.refs = append(n.refs, r.key)
			}
		}
		n.quals = qualifiers(text)
	}
	return &t.names
}

// qualifiers lists the words that stand before a dot (shop.orders, o.id), lower case, each once, in the order they
// first appear: the matches of \b(\w+)\. as a plain scan (see nextRefKeyword for why).
func qualifiers(text string) []string {
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(text); {
		if !isWordByte(text[i]) {
			i++
			continue
		}
		j := i
		for j < len(text) && isWordByte(text[j]) {
			j++
		}
		if j < len(text) && text[j] == '.' {
			if q := strings.ToLower(text[i:j]); !seen[q] {
				seen[q] = true
				out = append(out, q)
			}
		}
		i = j
	}
	return out
}

func newQueryTab(ws *Workspace, id int) *queryTab {
	c := ws.a.d.Cfg.Editor
	t := &queryTab{ws: ws, id: id, name: fmt.Sprintf("SQL %d", id), cols: map[string][]string{}, schemaObjs: map[string][]db.Object{}, loading: map[string]bool{},
		limit: ws.a.d.State.RowLimit(ws.conn.Name, 1000)}
	t.ed = NewEditor(ws.caps.Dialect, EditorOpts{
		TabWidth: c.IndentWidth, UseTabs: c.Indent == "tabs", CloseBraces: c.CloseBraces, Uppercase: c.UppercaseKeywords,
		CompleteKey: c.CompleteKey, Highlight: c.HighlightCurrent, Autocomplete: c.Autocomplete, Wrap: c.Wrap, AddSpace: c.AddSpace,
	})
	t.ed.Complete = t.complete
	t.ed.OnFolds = func(f []int) { ws.a.d.State.SetFolds(t.foldKey(), f) }
	return t
}

// foldKey names this editor in the saved fold state.
func (t *queryTab) foldKey() string {
	if t.savedAs != "" {
		return t.savedAs
	}
	return fmt.Sprintf("%s/tab%d", t.ws.conn.Name, t.id)
}

func (t *queryTab) ID() int { return t.id }
func (t *queryTab) Title() string {
	pin := "" // the ● of unsaved changes is the tab bar's to add
	if t.pin != nil {
		pin += " [pinned]"
	}
	if t.inTx {
		pin += " [tx]"
	}
	return t.name + pin + t.ed.vimBadge() + t.ed.blockBadge()
}
func (t *queryTab) Init() tea.Cmd { return t.ws.a.staleQueries() }

func (t *queryTab) Context() string {
	if t.focusResults && !t.hideResults && len(t.res) > 0 {
		return keymap.Results
	}
	return keymap.Editor
}

// ---- autocomplete -----------------------------------------------------------------------

var noticeRe = regexp.MustCompile(`^(NOTICE|WARNING|INFO|LOG|DEBUG\d?): `)

func (t *queryTab) complete(prefix string) []Candidate {
	var all []Candidate
	qual := ""
	word := prefix
	redis := t.ws.caps.Dialect == "redis"
	if redis {
		word = strings.TrimLeft(prefix, `"'`)
	} else if i := strings.LastIndex(prefix, "."); i >= 0 {
		qual, word = refKey(prefix[:i]), strings.Trim(prefix[i+1:], `"`)
		qual = t.aliasAtCursor(qual) // "c." where c is an alias of shop.customers
	}
	if qual != "" {
		if t.ws.caps.Dialect == "mongo" {
			if ms := mongoMethodCandidates(qual); ms != nil {
				return RankCandidates(word, ms, 50)
			}
		}
		for _, c := range t.cols[qual] {
			all = append(all, Candidate{Text: c, Kind: "column"})
		}
		objs := t.ws.sb.objs
		if so, ok := t.schemaObjs[qual]; ok { // another schema's objects, loaded by prefetch
			objs = so
		}
		for _, o := range objs { // schema.table
			if strings.EqualFold(o.Schema, qual) {
				all = append(all, Candidate{Text: o.Name, Kind: string(o.Kind)})
			}
		}
		return RankCandidates(word, all, 50)
	}
	seen := map[string]bool{}
	add := func(text, kind string) {
		k := strings.ToLower(text)
		if !seen[k] {
			seen[k] = true
			all = append(all, Candidate{Text: text, Kind: kind})
		}
	}
	cfg := t.ws.a.d.Cfg.Editor
	on := t.ws.sess.CurrentSchema()
	var others []db.Object // of the schemas that bare names are not looked up in
	for _, o := range t.ws.sb.objs {
		fn := o.Kind == db.KindFunction || o.Kind == db.KindProcedure
		if fn && !cfg.CompleteFunctions || !fn && !cfg.CompleteTables {
			continue
		}
		if redis { // keys differ in case
			c := Candidate{Text: o.Name, Kind: string(o.Kind)}
			if arg := db.RedisKeyArg(o.Name); arg != o.Name {
				c.Insert = arg
			}
			all = append(all, c)
			continue
		}
		if on != "" && o.Schema != "" && o.Schema != on {
			others = append(others, o)
			continue
		}
		add(o.Name, string(o.Kind))
		if cfg.PrefixSchema && o.Schema != "" {
			all[len(all)-1].Insert = o.Schema + "." + o.Name
		}
	}
	for _, o := range others { // a bare name would be another table, or none
		if n := len(all); !seen[strings.ToLower(o.Name)] {
			add(o.Name, string(o.Kind))
			all[n].Insert = o.Schema + "." + o.Name
		} else {
			add(o.Schema+"."+o.Name, string(o.Kind))
		}
	}
	for _, key := range t.named().refs {
		for _, c := range t.cols[key] {
			add(c, "column")
		}
	}
	for k, q := range store.Keywords(t.ws.a.queries) {
		if !seen[strings.ToLower(k)] {
			seen[strings.ToLower(k)] = true
			c := Candidate{Text: k, Kind: "saved", Insert: q.SQL}
			if sn, ok := strings.CutPrefix(k, "snippet:"); ok { // a saved query keyworded snippet:<trigger> expands from <trigger>
				c.Text, c.Kind = sn, "snippet"
			}
			all = append(all, c)
		}
	}
	switch {
	case !cfg.CompleteKeywords:
	case t.ws.caps.Dialect == "redis":
		for k := range redisCommands {
			add(k, "keyword")
		}
	case t.ws.caps.Dialect == "mongo":
		for k := range mongoWords {
			add(k, "keyword")
		}
	default:
		for k := range sqlKeywords {
			add(k, "keyword")
		}
	}
	return RankCandidates(word, all, 50)
}

type colsLoadedMsg struct {
	name string
	on   string // the schema a bare name was looked up in
	cols []string
}

type schemaObjsMsg struct {
	schema string
	objs   []db.Object
}

// prefetch loads columns for tables the buffer mentions, so t.col / bare column completion works, and the objects
// of another schema the buffer qualifies with (shop.), so schema.table completes outside the sidebar's schema.
func (t *queryTab) prefetch() tea.Cmd {
	if t.ws.caps.Dialect == "redis" {
		return t.findKeys()
	}
	var cmds []tea.Cmd
	names := t.named()
	for _, sc := range names.quals {
		if _, ok := t.schemaObjs[sc]; ok || t.loading["schema:"+sc] || strings.EqualFold(sc, t.ws.sb.schema) || len(cmds) >= 3 ||
			!slices.ContainsFunc(t.ws.sb.openable(), func(s string) bool { return strings.EqualFold(s, sc) }) {
			continue
		}
		t.loading["schema:"+sc] = true
		cmds = append(cmds, t.ws.async(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
			objs, _ := sess.Objects(ctx, sc)
			return schemaObjsMsg{schema: sc, objs: objs}
		}))
	}
	cur := t.ws.sess.CurrentSchema()
	for _, key := range names.refs {
		schema, short := splitRefKey(key)
		if _, ok := t.cols[key]; ok || t.loading[key] || len(cmds) >= 3 {
			continue
		}
		cachedHit := false
		for ref, cols := range t.ws.meta { // reuse what table tabs or the sidebar already fetched
			if strings.EqualFold(ref.Name, short) && strings.EqualFold(ref.Schema, cmp.Or(schema, cur)) {
				names := make([]string, len(cols))
				for i, c := range cols {
					names[i] = c.Name
				}
				t.cols[key], cachedHit = names, true
				break
			}
		}
		if cachedHit {
			continue
		}
		var ref *db.ObjRef
		for _, o := range t.ws.sb.objs {
			if strings.EqualFold(o.Name, short) && (schema == "" || strings.EqualFold(o.Schema, schema)) && (o.Kind == db.KindTable || o.Kind == db.KindView || o.Kind == db.KindMatView) {
				r := o.ObjRef
				ref = &r
				break
			}
		}
		if ref == nil && schema != "" && t.ws.caps.Schemas { // a table of another schema: ask for it by name
			ref = &db.ObjRef{Schema: schema, Name: short, Kind: db.KindTable}
		}
		if ref == nil {
			continue
		}
		t.loading[key] = true
		r := *ref
		cmds = append(cmds, t.ws.async(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
			cols, err := sess.Columns(ctx, r)
			names := make([]string, 0, len(cols))
			for _, c := range cols {
				names = append(names, c.Name)
			}
			if err != nil {
				names = nil
			}
			return colsLoadedMsg{name: key, on: cur, cols: names}
		}))
	}
	return tea.Batch(cmds...)
}

// findKeys searches for the keys that start with the word at the cursor when the sidebar does not list them all, and
// opens the completion again with what was found.
func (t *queryTab) findKeys() tea.Cmd {
	p, _ := t.ed.prefixAtCursor()
	word := strings.TrimLeft(p, `"'`)
	if len(word) < 2 || strings.Contains(word, "*") || !t.ed.Opts.Autocomplete {
		t.find.stop()
		return nil
	}
	t.find.w = t.ws
	return t.find.search("^"+word, 50, func() tea.Cmd {
		if now, _ := t.ed.prefixAtCursor(); now == p && !t.focusResults && !(t.ed.ac.open && t.ed.ac.chosen) { // chosen: an entry is being picked
			t.ed.refreshComplete()
		}
		return nil
	})
}

// ---- running ----------------------------------------------------------------------------

// queryTimeoutMsg fires when a batch has run longer than general.query_timeout_secs.
type queryTimeoutMsg struct{ batch int }

func (t *queryTab) timeoutTick() tea.Cmd {
	secs := t.ws.a.d.Cfg.General.QueryTimeoutSecs
	if secs <= 0 || t.ws.a.d.NoTimers {
		return nil
	}
	ws, tab, batch, gen := t.ws.id, t.id, t.batch, t.ws.gen
	return tea.Tick(time.Duration(secs)*time.Second, func(time.Time) tea.Msg {
		return wsMsg{ws: ws, tab: tab, gen: gen, msg: queryTimeoutMsg{batch}}
	})
}

type queryDoneMsg struct {
	batch  int
	stmt   db.Stmt
	res    *db.Result
	err    error
	took   time.Duration
	pinned db.Session // BEGIN pinned a connection for this statement (adoptPin takes it)
	on     string     // the database it ran on: the tab may have a connection of its own
	cursor db.Cursor  // the rest of a cut result, still open
	note   string     // what was done about a failure (db.DropFailedCopy)
}

// drop closes what a result nobody will show has open.
func (m queryDoneMsg) drop() {
	if m.pinned != nil {
		go m.pinned.Close()
	}
	if m.cursor != nil {
		go m.cursor.Close()
	}
}

// lexer is Capabilities.Lexer of the connection the tab's statements run on: a SET on a pinned one may change it.
func (t *queryTab) lexer() string { return t.sess().Caps().Lexer() }

func (t *queryTab) runCurrent() tea.Cmd {
	stmts := t.currentStmts()
	if stmts == nil {
		return t.run(nil) // it says so
	}
	return t.run(stmts)
}

// currentStmts is what run_current runs: the selection's statements, else the statement under the cursor (nil: none).
func (t *queryTab) currentStmts() []db.Stmt {
	if st, ok := t.selectedStmts(); ok {
		return st
	}
	if s, ok := t.ed.CurrentStatement(); ok {
		return []db.Stmt{s}
	}
	return nil
}

// allStmts is what run_all runs: the selection's statements too, else every statement (runScope in the web's runscope.ts).
func (t *queryTab) allStmts() []db.Stmt {
	if st, ok := t.selectedStmts(); ok {
		return st
	}
	return db.Split(t.lexer(), t.ed.Text())
}

// selectedStmts are the statements of the selection; ok is false without one, or when it holds only blanks.
func (t *queryTab) selectedStmts() (st []db.Stmt, ok bool) {
	sel := t.ed.Selection()
	if strings.TrimSpace(sel) == "" {
		return nil, false
	}
	return db.Split(t.lexer(), sel), true
}

// selKey is what the text of a selection depends on.
type selKey struct {
	ed        *Editor
	rev       uint64
	from, cur pos
	block     bool
	vmode     rune
	lexer     string
}

// runs names what run_current would run, for the hint next to its key, with a shorter form for a narrow window. A
// selection is always named: it may reach beyond the screen. sel: it is one, and run_all would run the same.
func (t *queryTab) runs() (what, short string, sel bool) {
	what, short = "run statement at cursor", "run statement"
	if !t.ed.HasSelection() {
		return what, short, false
	}
	now := selKey{ed: t.ed, rev: t.ed.rev, cur: t.ed.cur, lexer: t.lexer(), vmode: t.ed.vim.vmode}
	if from := cmp.Or(t.ed.blk, t.ed.anchor); from != nil {
		now.from, now.block = *from, t.ed.blk != nil
	}
	if now != t.selKey { // counted once per selection: the bar is drawn with every frame
		t.selKey, t.selCount = now, -1
		if st, ok := t.selectedStmts(); ok {
			t.selCount = len(st)
		}
	}
	if t.selCount < 0 { // only blanks: not taken for a selection
		return what, short, false
	}
	return "run selection (" + plural(t.selCount, "statement") + ")", "run selection", true
}

func (t *queryTab) runAll() tea.Cmd { return t.run(t.allStmts()) }

func (t *queryTab) run(stmts []db.Stmt) tea.Cmd {
	if len(stmts) == 0 {
		return t.own(func() tea.Cmd { return t.ws.a.say("nothing to run") })
	}
	if t.running {
		return t.own(func() tea.Cmd { return t.ws.a.say("a query is already running; cancel it first") })
	}
	if t.ws.a.d.Cfg.Editor.QueryParams {
		if names := t.paramNames(stmts); len(names) > 0 {
			return t.askVars(stmts, t.paramFormat(), func(vals map[string]string, format string) tea.Cmd { return t.runWith(stmts, vals, format) })
		}
	}
	return tea.Batch(t.runBound(stmts), t.paramsOffHint(stmts))
}

func (t *queryTab) runBound(stmts []db.Stmt) tea.Cmd {
	if t.ws.sends(t) { // the results would go, with the edits that are being sent
		return t.ws.a.say("%s", t.ws.sending())
	}
	stmts = db.FinishRoutineSwap(t.ws.caps.Dialect, stmts)
	var gated []db.Statement
	for _, s := range stmts {
		gated = append(gated, db.Statement{Text: s.Text})
	}
	var lost []*resultView // edited results that the user agreed to lose
	go_ := func() tea.Cmd {
		return t.leaves(stmts, func() tea.Cmd {
			return t.own(func() tea.Cmd { // it may refuse them
				return t.ws.gateAt(t.place(), t.lexer(), gated, func() tea.Cmd { return t.startOver(stmts, lost) })
			})
		})
	}
	edited := func(r *resultView) bool { return !r.pinned && r.grid != nil && r.grid.HasPending() }
	for _, r := range t.res { // an edited result is replaced by the run: ask first, like a table reload
		if edited(r) {
			t.ws.a.push(&confirmDlg{title: "Discard pending result edits?", lines: []string{"Running again replaces the results; uncommitted edits in them will be lost."}, yes: "Discard", danger: true, onYes: func() tea.Cmd {
				for _, r := range t.res {
					if edited(r) {
						lost = append(lost, r)
					}
				}
				return go_()
			}})
			return nil
		}
	}
	return go_()
}

func (t *queryTab) Busy() bool { return t.running }

// CancelWork stops the running statement (prefix . from any pane).
func (t *queryTab) CancelWork() tea.Cmd {
	if !t.running {
		return nil
	}
	return t.Cancel()
}

func (t *queryTab) start(stmts []db.Stmt) tea.Cmd { return t.startOver(stmts, nil) }

// startOver runs stmts; the edits of lost go when the run is not refused, also when result_mode = append keeps the results.
func (t *queryTab) startOver(stmts []db.Stmt, lost []*resultView) tea.Cmd {
	if t.running || t.closed {
		return nil
	}
	if err := t.ws.elsewhere(); t.pin == nil && err != nil {
		return t.ws.a.fail(err)
	}
	if t.said > 0 && t.said == t.ws.a.toastSeq {
		t.ws.a.toast = ""
	}
	for _, r := range lost {
		r.grid.DiscardPending()
	}
	t.closeCursors()
	var keep []*resultView // pinned results stay; everything else is replaced (result_mode = append keeps all)
	for _, r := range t.res {
		if r.pinned || t.ws.a.d.Cfg.Editor.ResultMode == "append" {
			keep = append(keep, r)
		}
	}
	t.replace, t.more, t.grow, t.keep, t.sum = -1, false, false, false, nil
	if len(stmts) > summaryOver {
		t.sum = &batchSummary{total: len(stmts)}
	}
	t.running, t.queue, t.res, t.rc, t.status, t.firstErr = true, stmts, keep, max(0, len(keep)-1), "", -1
	t.override, t.before = 0, ""
	_, pinnable := t.ws.sess.(db.Pinner)
	// BEGIN on the pool would end with this statement: the tab gets its own connection until COMMIT / ROLLBACK. A batch
	// with SET or a temporary table in it gets one for as long as it runs.
	t.pinWant = t.pin == nil && pinnable && db.OneConnection(t.ws.caps.Dialect, stmts)
	t.shares = t.pin == nil && !t.pinWant
	t.batch++
	t.started = time.Now()
	t.focusResults = false
	return tea.Batch(t.next(), t.timeoutTick())
}

func (t *queryTab) next() tea.Cmd {
	if len(t.queue) == 0 {
		t.running = false
		if t.cancel != nil {
			t.cancel()
		}
		return tea.Batch(t.releaseAutoPin(), t.closeSlowPrompt())
	}
	s := t.queue[0]
	before := t.before
	t.queue, t.at, t.before = t.queue[1:], s, s.Text
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	ws, sess, batch, tab, limit, gen := t.ws, t.sess(), t.batch, t.id, t.limit, t.ws.gen
	if t.override > 0 {
		limit = t.override
	}
	summary := t.sum != nil && t.replace < 0
	var pinner db.Pinner
	if t.pinWant {
		pinner, _ = t.ws.sess.(db.Pinner)
		t.pinWant = false
	}
	return func() tea.Msg {
		defer ws.a.working()()
		done := queryDoneMsg{batch: batch, stmt: s}
		if pinner != nil {
			p, err := pinner.Pin(ctx)
			if err != nil {
				done.err = fmt.Errorf("keep one connection for these statements: %w", err)
				return wsMsg{ws: ws.id, tab: tab, gen: gen, msg: done}
			}
			sess, done.pinned = p, p
		}
		start := time.Now()
		done.err = safely(func() (err error) {
			if summary {
				done.res, err = sess.Exec(ctx, s.Text, limit)
			} else {
				done.res, done.cursor, err = db.ExecCursor(ctx, sess, s.Text, limit)
			}
			return err
		})
		done.took, done.on = time.Since(start), sess.CurrentDatabase()
		if done.err != nil {
			done.note = db.DropFailedCopy(sess, before, s.Text)
		}
		return wsMsg{ws: ws.id, tab: tab, gen: gen, msg: done}
	}
}

// releaseAutoPin gives back the connection BEGIN pinned once the batch is over and no transaction is open.
func (t *queryTab) releaseAutoPin() tea.Cmd {
	if !t.autoPin || t.inTx || t.pin == nil {
		return nil
	}
	old := t.pin
	t.pin, t.autoPin = nil, false
	return liveCmd(func() func() tea.Cmd {
		old.Close() // waits on the pool; keep it off the UI loop
		return func() tea.Cmd { return nil }
	})
}

// adoptPin takes the connection a BEGIN run pinned (see next) and tracks the transaction state after each statement.
func (t *queryTab) adoptPin(m queryDoneMsg) tea.Cmd {
	var cmd tea.Cmd
	if m.pinned != nil {
		if m.batch != t.batch || t.closed || t.pin != nil { // cancelled meanwhile: closing it rolls the BEGIN back
			go m.pinned.Close()
			return nil
		}
		t.pin, t.autoPin, t.inTx, t.moved = m.pinned, true, false, false
		if db.TxVerb(t.ws.caps.Dialect, m.stmt.Text) == 1 {
			cmd = t.ws.a.say("This tab now keeps one connection until COMMIT or ROLLBACK")
		}
	}
	if t.pin != nil && m.batch == t.batch {
		guess := t.inTx
		if m.err == nil {
			guess = db.TxAfter(t.ws.caps.Dialect, guess, []string{m.stmt.Text})
			t.moved = t.moved || db.MovesNames(t.ws.caps.Dialect, m.stmt.Text)
		}
		t.inTx = db.InTx(t.pin, guess)
	}
	return cmd
}

// Close cancels a running statement when the tab goes away.
func (t *queryTab) Close() {
	if text := t.ed.Text(); t.ws.a.d.Cfg.Editor.AutoSaveQueries && t.autoBusy && text != t.lastAuto && t.savedAs != "" { // typed while the last auto-save was on its way
		st, path, held := t.ws.a.d.Queries, t.savedAs, t.savedSQL
		t.ws.a.offWrite("queries", "the saved query "+path, func() error { return st.UpdateFrom(path, *held, text) }, nil) // a failure is told when manydb ends
	}
	t.closed = true
	t.closeCursors()
	if t.cancel != nil { // before the pin: closing it waits for the statement that runs on it
		t.cancel()
	}
	if t.pin != nil {
		go t.pin.Close() // ends an open transaction: the close paths asked first (askClose). It may wait for a stuck statement
		t.pin, t.inTx = nil, false
	}
	t.queue = nil
	t.running = false
}

func (t *queryTab) Cancel() tea.Cmd {
	if !t.running {
		return nil
	}
	if t.cancel != nil {
		t.cancel()
	}
	t.queue = nil
	t.batch++ // late results of the cancelled statement are dropped
	t.running = false
	t.override, t.replace, t.more, t.grow, t.keep = 0, -1, false, false, false
	t.status = "cancelled"
	return tea.Batch(t.closeSlowPrompt(), t.own(func() tea.Cmd { return t.ws.a.say("query cancelled") }))
}

func (t *queryTab) Handle(msg tea.Msg) tea.Cmd {
	return t.own(func() tea.Cmd { return t.handleMsg(msg) })
}

// own notes that the message on the status line, if do leaves one, is about what this tab ran: the next run takes it away
// (startOver), or the error of a statement would stand beside the success of the corrected one.
func (t *queryTab) own(do func() tea.Cmd) tea.Cmd {
	seq := t.ws.a.toastSeq
	cmd := do()
	if t.ws.a.toastSeq != seq {
		t.said = t.ws.a.toastSeq
	}
	return cmd
}

func (t *queryTab) handleMsg(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case queryTimeoutMsg:
		if m.batch != t.batch || !t.running {
			return nil
		}
		secs := t.ws.a.d.Cfg.General.QueryTimeoutSecs
		// the prompt closes by itself when the batch finishes (passesSlowPrompt lets its results through)
		t.slowDlg = &pickerDlg{title: fmt.Sprintf("The server is taking too long (over %ds)", secs), hint: "Enter: choose   Esc: keep waiting",
			items: []pickItem{{Label: "Keep waiting", Value: "wait"}, {Label: "Cancel the query", Value: "cancel"}},
			onPick: func(it pickItem, _ bool) tea.Cmd {
				t.slowDlg = nil
				if !t.running {
					return t.ws.a.say("The statement had already finished")
				}
				if it.Value.(string) == "cancel" {
					return t.Cancel()
				}
				return t.timeoutTick()
			}}
		t.ws.a.push(t.slowDlg)
		return nil
	case explainMsg:
		return t.showExplain(m)
	case resultColsMsg:
		return t.applyResultCols(m)
	case wholeResultMsg:
		return t.duplicateWhole(m)
	case colsLoadedMsg:
		if m.on != t.ws.sess.CurrentSchema() { // the name is another table by now
			return nil
		}
		t.cols[m.name] = m.cols
		delete(t.loading, m.name)
	case schemaObjsMsg:
		if t.schemaObjs == nil {
			t.schemaObjs = map[string][]db.Object{}
		}
		t.schemaObjs[m.schema] = m.objs
		delete(t.loading, "schema:"+m.schema)
	case queryDoneMsg:
		pinNote := t.adoptPin(m)
		t.noteWrite(m)
		if m.batch != t.batch {
			m.pinned = nil // adoptPin closed it
			m.drop()
			if note := db.CancelNote(t.ws.caps.Dialect, m.stmt.Text, t.pin != nil && db.InTx(t.pin, t.inTx), m.err); note != "" {
				t.status = "cancelled, but see the message"
				t.ws.a.errorDialog("The cancel came too late", errors.New(note))
			}
			return t.tellWrites()
		}
		done := t.statementDone(m)
		return tea.Batch(pinNote, done, t.tellWrites())
	case pageDoneMsg:
		return t.pageDone(m)
	default:
		if cmd, ok := t.ws.handleGlobal(msg); ok {
			return cmd
		}
	}
	return nil
}

// statementDone shows one statement's result and starts the next statement of the batch.
func (t *queryTab) statementDone(m queryDoneMsg) tea.Cmd {
	if sql := t.typed(m.stmt); t.sensitive() {
		t.ws.log(sql, m.took, m.err)
	} else {
		t.ws.recordOn(m.on, sql, "editor", m.took, m.err)
	}
	if m.res != nil {
		for _, l := range strings.Split(m.res.Message, "\n") {
			if noticeRe.MatchString(l) {
				t.ws.log("-- "+l, 0, nil) // RAISE NOTICE lines belong in the console too
			}
		}
	}
	left := ""
	if d := t.ws.caps.Dialect; m.err != nil && len(t.queue) > 0 && db.HaltsRun(d, m.stmt.Text) {
		left, t.queue = db.NotRun(d, m.stmt.Text, len(t.queue)), nil
	}
	left = strings.TrimSpace(left + "\n" + m.note)
	if t.sum != nil && t.replace < 0 {
		return t.summaryStep(m, left)
	}
	if t.grow && t.replace >= 0 && t.replace < len(t.res) {
		return t.regrown(m)
	}
	rv := t.toResult(m)
	if rv.hint = t.paramsHint(m); rv.hint != "" {
		rv.msg += "\n" + rv.hint
	}
	if left != "" {
		rv.msg += "\n" + left
	}
	if len(t.queue) == 0 && m.err == nil && (t.pin == nil || t.autoPin) {
		if note := db.LostSetting(t.ws.caps.Dialect, []db.Stmt{m.stmt}); note != "" {
			rv.msg = strings.TrimSpace(rv.msg + "\n" + note)
		}
	}
	if t.replace >= 0 && t.replace < len(t.res) { // a committed result is refreshed in place
		old, more, keep := t.res[t.replace], t.more, t.keep
		t.more, t.keep = false, false
		if (more || keep) && m.err != nil { // the rows that are there stay
			t.running, t.queue, t.rc, t.override, t.replace = false, nil, t.replace, 0, -1
			t.cancel()
			return tea.Batch(t.closeSlowPrompt(), t.ws.a.fail(m.err))
		}
		var note tea.Cmd
		if more && old.raw != nil && !db.StartsWith(rv.raw.Rows, old.raw.Rows) {
			note = t.ws.a.say(db.ReorderedNotice)
		}
		rv.title, rv.pinned, rv.chart, rv.find, rv.msgView = old.title, old.pinned, old.chart, old.find, old.msgView
		old.closeCursor()
		if rv.limit, t.override = t.override, 0; old.page > 0 {
			rv.page = old.page
		}
		if keep && old.grid != nil {
			rv.keep = old.grid.pendingRows()
		}
		if old.grid != nil && rv.grid != nil {
			if spots := old.grid.landing(); spots != nil && len(old.grid.Cols) == len(rv.grid.Cols) {
				rv.grid.W, rv.grid.H, rv.grid.col = old.grid.W, old.grid.H, old.grid.col
				rv.grid.goToSpot(spots)
			}
		}
		t.res[t.replace] = rv
		t.running, t.queue, t.rc, t.replace = false, nil, t.replace, -1
		t.focusResults = true
		return tea.Batch(t.makeEditable(t.rc), t.closeSlowPrompt(), note)
	}
	at := len(t.res)
	t.res = append(t.res, rv)
	if m.err != nil && t.firstErr < 0 {
		t.firstErr = at
	}
	t.rc = at
	if m.res != nil {
		for i, r := range m.res.More {
			next := t.toResult(queryDoneMsg{stmt: m.stmt, res: r, took: m.took})
			if next.follows = true; m.stmt.Label != "" {
				next.title = fmt.Sprintf("%s (%d)", m.stmt.Label, i+2)
			}
			t.res = append(t.res, next)
		}
	}
	if t.firstErr >= 0 {
		t.rc = t.firstErr // show the failure, not whatever ran after it
	}
	if m.err != nil && t.ws.a.d.Cfg.Editor.ReturnOnError {
		t.queue = nil
	}
	t.status = tookStr(time.Since(t.started)) // the run bar adds the statement and failure counts
	cmd := tea.Batch(t.next(), t.makeEditable(at))
	if !t.running && m.err != nil && len(t.res) == 1 {
		return tea.Batch(cmd, t.ws.a.fail(m.err))
	}
	return cmd
}

func (t *queryTab) toResult(m queryDoneMsg) *resultView {
	title := m.stmt.Label
	if title == "" {
		title = fmt.Sprintf("Query %d", len(t.res)+1)
	}
	rv := &resultView{title: title, took: m.took, stmt: m.stmt.Text, on: t.readOn()}
	if m.err != nil {
		rv.isErr, rv.msg = true, m.err.Error()
		return rv
	}
	r := m.res
	rv.trunc, rv.msg = r.Truncated, r.Message
	if !r.HasRows {
		if rv.msg == "" {
			rv.msg = plural(int(r.Affected), "row") + " affected"
		}
		return rv
	}
	if rv.otherNames = t.otherNames(); rv.otherNames { // decided now: the connection of a run may be given back before the result is looked at
		rv.stmt = db.NameWhatWasRead(rv.stmt, r, t.ws.caps)
	}
	cols := make([]gridCol, len(r.Columns))
	for i, c := range r.Columns {
		cols[i] = gridCol{Name: c.Name, Type: c.Type}
	}
	rv.hasRows, rv.rows, rv.raw, rv.cursor, rv.page = true, len(r.Rows), r, m.cursor, len(r.Rows)
	rv.grid = &Grid{Dialect: t.lexer(), DecodeSpatial: t.ws.a.d.Cfg.Table.DecodeSpatial, NoStripes: !t.ws.a.d.Cfg.Table.AlternatingRows}
	rv.grid.SetData(cols, r.Rows)
	rv.grid.SetDocs(r.Docs)
	return rv
}

// ---- input & actions --------------------------------------------------------------------

func (t *queryTab) Input(msg tea.Msg) tea.Cmd {
	if t.focusResults && !t.hideResults && len(t.res) > 0 {
		return t.resultsInput(msg)
	}
	switch m := msg.(type) {
	case tea.ClipboardMsg:
		t.ed.Handle(tea.PasteMsg{Content: m.Content})
		return t.afterEdit()
	case tea.KeyPressMsg:
		switch m.Keystroke() {
		case "ctrl+c":
			if sel := t.ed.Selection(); sel != "" {
				return setClip(sel)
			}
			return nil
		case "ctrl+x":
			if sel := t.ed.Selection(); sel != "" {
				t.ed.push("cut")
				t.ed.deleteSelection()
				t.ed.Changed = true
				return tea.Batch(setClip(sel), t.afterEdit())
			}
			return nil
		case "ctrl+v":
			return t.ws.a.readClip()
		case "esc":
			t.ed.Handle(m) // first: Vim's visual mode, a started command (d, 3, g) and the ":" line end with it, and the completion list
			t.ed.dropSel()
			return nil
		}
	}
	if t.ed.Handle(msg) {
		cmds := []tea.Cmd{t.afterEdit()}
		if cmd, note := t.ed.takeEx(); cmd != "" || note != "" {
			cmds = append(cmds, t.vimEx(cmd, note))
		}
		return tea.Batch(cmds...)
	}
	return nil
}

func (t *queryTab) afterEdit() tea.Cmd {
	if !t.ed.Changed {
		return nil
	}
	t.ed.Changed = false
	return tea.Batch(t.prefetch(), t.ws.a.staleQueries(), t.autoSave(), t.ws.keepTabs())
}

// autoSave writes the text of a saved query back while it is edited: one write at a time, the newest text last.
func (t *queryTab) autoSave() tea.Cmd {
	text := t.ed.Text()
	if t.savedAs == "" || !t.ws.a.d.Cfg.Editor.AutoSaveQueries || t.autoBusy || text == t.lastAuto {
		return nil
	}
	return t.updateSaved(text, false, func(err error) tea.Cmd {
		if err != nil {
			return t.ws.a.fail(err)
		}
		return t.autoSave() // what was typed meanwhile
	})
}

// edits makes the tab write to the saved query at path, whose file holds sql; text is what the tab has.
func (t *queryTab) edits(path, sql, text string) {
	t.savedAs, t.savedSQL, t.lastAuto = path, &sql, text
}

// updateSaved writes text to the saved query of the tab. When its file no longer holds what was read or written last,
// it asks first, unless force is set.
func (t *queryTab) updateSaved(text string, force bool, done func(error) tea.Cmd) tea.Cmd {
	st, path, held := t.ws.a.d.Queries, t.savedAs, t.savedSQL
	t.autoBusy, t.lastAuto = true, text
	changed := false
	return t.ws.a.offWrite("queries", "the saved query "+path, func() error {
		var err error
		if force {
			err = st.Update(path, text)
		} else {
			err = st.UpdateFrom(path, *held, text)
		}
		if errors.Is(err, store.ErrChanged) {
			changed = true
			return nil // asked about below: nothing is lost yet
		}
		if err == nil {
			*held = text
		}
		return err
	}, func(err error) tea.Cmd {
		t.autoBusy = false
		if changed {
			name := strings.TrimSuffix(path, ".sql")
			t.ws.a.push(&confirmDlg{title: "The saved query " + name + " has another text now. Overwrite it?",
				lines: []string{"It is not the text this tab opened or saved last: something else changed it.", "Overwriting it replaces that text with the text of this tab."},
				yes:   "Overwrite", danger: true,
				onYes: func() tea.Cmd { return t.updateSaved(text, true, done) },
				onNo: func() tea.Cmd {
					if !t.ws.a.d.Cfg.Editor.AutoSaveQueries || t.savedAs != path {
						return nil
					}
					t.savedAs = "" // or the next key would ask again
					return t.ws.a.say("this tab no longer writes to %s: save it under another name to keep its text", name)
				}})
			return nil
		}
		return done(err)
	})
}

func (t *queryTab) resultsInput(msg tea.Msg) tea.Cmd {
	t.rc = min(max(t.rc, 0), len(t.res)-1)
	rv := t.res[t.rc]
	if rv.grid != nil && rv.grid.Editing() { // paste into the open cell editor
		switch m := msg.(type) {
		case tea.PasteMsg:
			rv.grid.edit.Handle(m)
			return nil
		case tea.ClipboardMsg:
			rv.grid.edit.Handle(tea.PasteMsg{Content: m.Content})
			return nil
		case tea.KeyPressMsg:
			if m.Keystroke() == "ctrl+v" {
				return t.ws.a.readClip()
			}
		}
	}
	if _, ok := msg.(tea.PasteMsg); ok && rv.grid != nil {
		return t.ws.a.say(noResultPaste)
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	if rv.grid != nil && t.resultEditKeys(rv.grid, msg) {
		return nil
	}
	key := keymap.FromMsg(k)
	switch key {
	case "[", "ctrl+left":
		t.rc = max(0, t.rc-1)
		return nil
	case "]", "ctrl+right":
		t.rc = min(len(t.res)-1, t.rc+1)
		return nil
	case "esc":
		if rv.grid != nil && rv.grid.selecting { // the first Esc deselects, the next one returns to the editor
			rv.grid.ClearSelection()
			return nil
		}
		t.focusResults = false
		return nil
	case "m":
		rv.msgView, rv.chart = !rv.msgView, false // one thing at a time takes the place of the rows
		return nil
	case "s":
		if rv.msgView {
			return t.saveMessage(rv)
		}
	case "b":
		if rv.chart && rv.raw != nil {
			return t.ws.addToBoard(rv)
		}
	case "p":
		rv.pinned = !rv.pinned
		return t.ws.a.did("%s %s", rv.title, map[bool]string{true: "pinned: it stays when you run again", false: "unpinned"}[rv.pinned])
	}
	if key == "enter" && rv.isText() {
		title := map[bool]string{true: "✗ " + rv.title, false: "Messages of " + rv.title}[rv.isErr]
		t.ws.a.push(&textViewDlg{title: title, danger: rv.isErr, lines: strings.Split(marks(strings.ReplaceAll(rv.msg, "\r\n", "\n")), "\n"),
			actions: []viewAction{{Key: "c", Label: "c: copy", Do: func() tea.Cmd { return setClip(rv.msg) }}}})
		return nil
	}
	if why := t.rowsAway(); why != "" {
		return t.ws.a.say("%s", why)
	}
	g := rv.grid
	if g == nil {
		return nil
	}
	extend := strings.HasPrefix(key, "shift+")
	switch strings.TrimPrefix(key, "shift+") {
	case "down", "j":
		g.Move(1, 0, extend)
	case "up", "k":
		g.Move(-1, 0, extend)
	case "left", "h":
		g.Move(0, -1, extend)
	case "right", "l":
		g.Move(0, 1, extend)
	case "pgdown":
		g.Page(1, extend)
	case "pgup":
		g.Page(-1, extend)
	case "home":
		g.GoCol(0, extend)
	case "end":
		g.GoCol(len(g.Cols)-1, extend)
	case "g":
		g.GoRow(0, false)
	case "G":
		g.GoRow(len(g.Rows)-1, false)
	case "/":
		return t.findPrompt(rv)
	case "n":
		return t.findIn(rv, 1)
	case "N":
		return t.findIn(rv, -1)
	case "c":
		return t.copyOut(g.CopyCells(FmtPlain, "result"), "cells")
	case "y":
		return t.copyOut(g.CopyRows(FmtPlain, "result"), "rows")
	case "e":
		if g.Editable && !g.StartEdit() && g.fixed() != nil {
			return t.ws.a.fail(g.fixed())
		}
	case "enter":
		if g.Editable && g.cur() != nil && g.cur().State != rowDeleted && g.fixed() == nil {
			return editCellInPopover(t.ws, g)
		}
		return t.resultOnly("quick_look")
	}
	return nil
}

func (t *queryTab) findPrompt(rv *resultView) tea.Cmd {
	if rv.grid == nil {
		return t.ws.a.say("nothing to search in this result")
	}
	t.ws.a.findForm("Find in this result", rv.grid, &rv.find, true) // findForm offers Replace only on an editable grid
	return nil
}

func (t *queryTab) findIn(rv *resultView, dir int) tea.Cmd {
	if rv.find.Text == "" {
		return t.ws.a.say("press / to search this result")
	}
	if !rv.grid.FindSpec(rv.find, dir) {
		return t.ws.a.say("%q is not in this result", rv.find.Text)
	}
	return nil
}

func (t *queryTab) copyOut(text, what string) tea.Cmd {
	return t.ws.a.copyCells(t.curResult().grid, text, what)
}

func (t *queryTab) copyColumn(rv *resultView) tea.Cmd {
	more := ""
	if rv.trunc {
		more = "the query returns more"
	}
	return t.ws.a.copyColumn(rv.grid, more)
}

func (t *queryTab) Action(name string) (bool, tea.Cmd) {
	t.ed.ac.open = false // the list belongs to the typing before the prefix key; "complete" opens it again
	if ok, cmd := t.resultAction(name); ok {
		return true, cmd
	}
	switch name {
	case "run_current":
		return true, t.runCurrent()
	case "run_all":
		return true, t.runAll()
	case "cancel_query":
		if t.running {
			return true, t.Cancel()
		}
		return false, nil
	case "fold":
		t.ed.ToggleFold()
		return true, nil
	case "toggle_comment":
		t.ed.ToggleComment()
		return true, t.afterEdit()
	case "block_comment":
		t.ed.ToggleBlockComment()
		return true, t.afterEdit()
	case "toggle_results":
		t.hideResults = !t.hideResults
		if t.hideResults {
			t.focusResults = false
		}
		return true, nil
	case "focus_down":
		if len(t.res) > 0 && !t.hideResults {
			t.focusResults = true
		}
		return true, nil
	case "focus_up":
		t.focusResults = false
		return true, nil
	case "add_to_queries":
		return true, t.addToQueries()
	case "save_sql_as":
		return true, t.saveAs()
	case "set_limit":
		return true, t.pickLimit()
	case "beautify", "uglify":
		return true, t.reformat(name == "beautify")
	case "find":
		if rv := t.curResult(); t.focusResults && rv != nil {
			return true, t.findPrompt(rv)
		}
		return true, t.findInEditor()
	case "find_replace":
		return true, t.replaceInEditor()
	case "find_next", "find_prev":
		return true, t.findStep(map[string]int{"find_next": 1, "find_prev": -1}[name])
	case "block_select":
		return true, t.ws.a.say("%s", t.ed.toggleBlock())
	case "split_down":
		return true, t.splitDown()
	case "next_pane", "prev_pane":
		if t.other == nil {
			return false, nil
		}
		t.swapPane()
		return true, nil
	case "variables":
		return true, t.editVars()
	case "chart", "load_more", "copy_rows", "copy_cells", "copy_rows_as", "copy_cells_as", "copy_column", "column_menu", "quick_look":
		return true, t.resultOnly(name)
	case "select_next_occurrence", "select_all_occurrences", "vim_mode", "invisibles":
		return true, t.ws.a.say("%s", t.ed.extra(name))
	case "reload_tab":
		return true, nil
	case "wrap_lines":
		t.ed.Opts.Wrap = !t.ed.Opts.Wrap
		t.ed.left = 0
		return true, t.ws.a.did("line wrap %s", map[bool]string{true: "on", false: "off"}[t.ed.Opts.Wrap])
	case "explain":
		return true, t.explain()
	case "complete":
		if !t.ed.openComplete() {
			return true, t.ws.a.say("nothing to complete here")
		}
		return true, nil
	case "upper_case", "lower_case", "capitalize":
		if m := t.ed.transform(name); m != "" {
			return true, t.ws.a.say("%s", m)
		}
		return true, t.afterEdit()
	case "select_word":
		if t.focusResults {
			return false, nil
		}
		if t.ed.wordAtCursor() == "" {
			return true, t.ws.a.say("put the cursor on a word first")
		}
		return true, nil // the selection feeds use_selection_find and jump_to_selection
	case "select_all":
		if t.focusResults {
			return false, nil
		}
		t.ed.SelectAll()
		return true, nil
	case "use_selection_find":
		q := t.ed.Selection()
		if q == "" {
			q = t.ed.wordAtCursor()
		}
		if q == "" {
			return true, t.ws.a.say("put the cursor on a word or select some text first")
		}
		t.edFind = q
		return true, t.ws.a.did("find text is now %q (the find action jumps to the next match)", q)
	case "jump_to_selection":
		t.ed.scroll()
		t.focusResults = false
		return true, nil
	case "cleanup_variables":
		n := len(t.ws.vars)
		t.ws.vars, t.ws.varRuns = nil, nil
		return true, t.ws.a.did("forgot %s", plural(n, "remembered variable"))
	}
	return false, nil
}

// Do lets the workspace route undo/redo to the editor.
func (t *queryTab) Do(name string) tea.Cmd {
	if rv := t.editableResult(); rv != nil && t.focusResults {
		switch name {
		case "undo":
			rv.grid.Undo()
		case "redo":
			rv.grid.Redo()
		}
		return nil
	}
	switch name {
	case "undo":
		t.ed.Undo()
	case "redo":
		t.ed.Redo()
	}
	return t.afterEdit()
}

func (t *queryTab) pickLimit() tea.Cmd {
	var items []pickItem
	for _, n := range []int{100, 500, 1000, 5000, 10000, 50000, 100000, 500000, 0} {
		label := fmt.Sprintf("%d rows", n)
		if n == 0 {
			label = "No limit"
		}
		if n == t.limit {
			label = "• " + label
		}
		items = append(items, pickItem{Label: label, Value: n})
	}
	t.ws.a.push(&pickerDlg{title: "Row limit for query results", items: items, sel: itemAt(items, t.limit), onPick: func(it pickItem, _ bool) tea.Cmd {
		t.limit = it.Value.(int)
		t.ws.a.d.State.SetRowLimit(t.ws.conn.Name, t.limit)
		return nil
	}})
	return nil
}

func (t *queryTab) addToQueries() tea.Cmd {
	text := t.ed.Selection()
	if strings.TrimSpace(text) == "" {
		if s, ok := t.ed.CurrentStatement(); ok {
			text = s.Text
		}
	}
	if strings.TrimSpace(text) == "" {
		return t.ws.a.say("nothing to save")
	}
	t.ws.a.push(newForm("Add to saved queries", []formField{
		{Key: "name", Label: "Name", Kind: fText},
		{Key: "keywords", Label: "Keywords", Kind: fText, Value: ""},
		{Key: "folder", Label: "Folder", Kind: fText},
	}, func(v map[string]string) tea.Cmd {
		var kws []string
		for _, k := range strings.Split(v["keywords"], ",") {
			if k = strings.TrimSpace(k); k != "" {
				kws = append(kws, k)
			}
		}
		folder := strings.Trim(v["folder"], "/ ")
		return t.ws.a.ifNoQuery(folder, v["name"], func() tea.Cmd {
			whole := text == t.ed.Text()
			return t.ws.a.saveQuery(folder, v["name"], kws, text, func(q store.Query) tea.Cmd {
				if !whole {
					return nil
				}
				t.edits(q.Path, text, text) // the whole buffer was saved: keep auto-saving it
				return t.autoSave()         // what was typed meanwhile
			})
		})
	}).checked(savedQueryName))
	return nil
}

func (t *queryTab) saveAs() tea.Cmd {
	t.ws.a.push(newForm("Save SQL to file", []formField{{Key: "path", Label: "File", Kind: fText, Value: cmp.Or(t.file, "query.sql")}}, func(v map[string]string) tea.Cmd {
		path := homePath(strings.TrimSpace(v["path"]))
		if path == "" {
			return t.ws.a.fail(fmt.Errorf("file name required"))
		}
		text := t.ed.Text()
		return t.ws.a.ifFree(func() tea.Cmd {
			saved := func(err error) tea.Cmd {
				if err != nil {
					return t.ws.a.fail(err)
				}
				return t.ws.a.did("saved %s", path)
			}
			if t.file != "" && path == t.file {
				return t.writeFrom(t.ed, false, saved)
			}
			if t.file != "" && t.ed == t.fileEditor() { // a copy of the file: with its line ends
				text = likeFile(*t.fileRaw.Load(), text)
			}
			return t.ws.a.offWrite(path, path, func() error { return writeFile(path, text) }, saved)
		}, path)
	}))
	return nil
}

// ---- view -------------------------------------------------------------------------------

// layout is the editor's and the results pane's height in a tab body H lines tall; the run bar sits between them.
func (t *queryTab) layout(H int) (edH, resH int) {
	edH = H - 1
	if !t.hideResults { // an empty results pane says how to fill it
		resH = max(4, (H-1)*45/100)
		edH = H - 1 - resH
	}
	if edH < 3 {
		edH, resH = max(1, H-1), 0
	}
	return edH, resH
}

func (t *queryTab) View(th Theme, W, H int) string {
	edH, resH := t.layout(H)
	editorFocused := !t.ws.focusSB && !(t.focusResults && resH > 0)
	parts := []string{t.editorsView(th, W, edH, editorFocused), t.runBar(th, W)}
	if resH > 0 {
		parts = append(parts, t.resultsView(th, W, resH-1))
	}
	return strings.Join(parts, "\n")
}

func (t *queryTab) runBar(th Theme, W int) string {
	key := t.editorKey
	limit := "no limit"
	if t.limit > 0 {
		limit = fmt.Sprintf("limit %d", t.limit)
	}
	what, short, sel := t.runs()
	bar := func(what string, more ...string) string { // what: what run_current would run now
		if one, all := key("run_current"), key("run_all"); sel && one != "" && all != "" { // both keys run the selection
			return th.chip(one) + " " + th.chips(append([]string{all, what}, more...)...)
		} else if sel {
			return th.chips(append([]string{one + all, what}, more...)...)
		}
		if t.ws.a.d.Cfg.Editor.RunDefault == "all" { // [editor] run_default: the first chip is what the run button does
			return th.chips(append([]string{key("run_all"), "run all", key("run_current"), what}, more...)...)
		}
		return th.chips(append([]string{key("run_current"), what, key("run_all"), "run all"}, more...)...)
	}
	left := bar(what, key("set_limit"), limit)
	status := ""
	switch {
	case t.running:
		status = th.Warn.Render("⏳ running "+tookStr(time.Since(t.started))) + "  " + th.chips(key("cancel_query"), "cancel")
	case t.status == "cancelled":
		status = th.Warn.Render("⚠ cancelled")
	case t.status != "":
		failed, count := 0, len(t.res)
		for _, r := range t.res {
			if r.follows {
				count--
			}
			if r.isErr {
				failed++
			}
		}
		if t.sum != nil { // a summarised run: the counts are the statements', not the tabs'
			failed, count = t.sum.fail, t.sum.done
		}
		switch {
		case failed == 0:
			status = th.OK.Render("✓ ") + th.Dim.Render(plural(count, "statement")+" · "+t.status)
		case count == 1:
			status = th.Err.Render("✗ failed") + th.Dim.Render(" · "+t.status)
		default:
			status = th.Err.Render(fmt.Sprintf("✗ %d of %d failed", failed, count)) + th.Dim.Render(" · "+t.status)
		}
	}
	// a hairline between the keys and the status separates the editor from the results
	if status != "" {
		status = " " + status
	}
	gap := W - width(left) - width(status) - 2
	less := []string{bar(short, key("set_limit"), limit), bar(short)} // for a narrow window
	if sel {
		// how many statements it has says more than the limit
		less[0] = bar(what)
	}
	for _, less := range less {
		if gap < 1 {
			left = less
			gap = W - width(left) - width(status) - 2
		}
	}
	if gap < 1 {
		return fit(left, W)
	}
	return left + " " + th.Border.Render(strings.Repeat("─", gap)) + status + " "
}

// editorKey is the key bound to an editor action, as shown in hints ("C-d ↵"); "" when unbound.
func (t *queryTab) editorKey(action string) string {
	return strings.Replace(boundKey(t.ws.a.d.Keys, keymap.Editor, action), "Enter", "↵", 1)
}

// tookStr rounds a duration to what a person reads: 455µs, 1.5ms, 1.23s.
func tookStr(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	case d < time.Second:
		return d.Round(100 * time.Microsecond).String()
	}
	return d.Round(10 * time.Millisecond).String()
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	switch end := word[len(word)-1:]; {
	case end == "s" || end == "x" || strings.HasSuffix(word, "ch") || strings.HasSuffix(word, "sh"):
		word += "e"
	case end == "y" && !strings.ContainsAny(word[len(word)-2:], "aeou"):
		word = word[:len(word)-1] + "ie"
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// isText is whether the result shows text in place of rows: an error, the messages, or what a statement without rows did.
func (rv *resultView) isText() bool { return rv.isErr || rv.msgView || !rv.hasRows }

// rowsAway is what the current result shows in place of its rows and the key that goes back to them; "" = the rows.
func (t *queryTab) rowsAway() string {
	switch rv := t.curResult(); {
	case rv == nil || rv.isErr || !rv.hasRows:
	case rv.msgView:
		return "the message is shown, not the rows: m goes back to them"
	case rv.chart:
		return "the chart is shown, not the rows: " + orDefault(t.chartKey(), "the chart action") + " goes back to them"
	}
	return ""
}

// chartKey toggles the chart.
func (t *queryTab) chartKey() string { return boundKey(t.ws.a.d.Keys, keymap.Results, "chart") }

// Hint is shown in the frame's bottom edge.
func (t *queryTab) Hint(th Theme) string {
	if t.focusResults && len(t.res) > 0 && !t.hideResults {
		return resultHint(th, t.ws.a.d.Keys, t.curResult())
	}
	// run, run all and the limit are on the run bar under the editor; the border carries the next steps
	km := t.ws.a.d.Keys
	next := []string{boundKey(km, keymap.Global, "focus_down"), "results", boundKey(km, keymap.Editor, "add_to_queries"), "save query"}
	if t.ws.caps.Editor == "sql" {
		next = append(next, boundKey(km, keymap.Editor, "beautify"), "beautify")
	}
	return th.chips(append(next, boundKey(km, keymap.Editor, "explain"), "explain")...)
}

// resWidths are the widths of the result tabs, as resultsView draws them.
func (t *queryTab) resWidths() []int {
	ws := make([]int, len(t.res))
	for i, r := range t.res {
		ws[i] = width(r.title) + 2 + 2*boolInt(r.isErr) + 2*boolInt(r.pinned)
	}
	return ws
}

func (t *queryTab) resultsView(th Theme, W, H int) string {
	if len(t.res) == 0 {
		msg := th.Dim.Render("run a statement")
		if k := t.editorKey("run_current"); k != "" {
			msg = th.Dim.Render("run a statement with ") + th.chip(k)
		}
		if t.running {
			msg = th.Warn.Render("⏳ ") + th.Dim.Render("running…")
		}
		return emptyState(msg, W, H+1)
	}
	var tabs []string
	for i, r := range t.res {
		st := th.TabIdle
		switch {
		case i == t.rc && t.focusResults:
			st = th.TabActive
		case i == t.rc:
			st = th.TabActive.Faint(true)
		}
		label := st.Render(" " + r.title + " ")
		if r.isErr { // the mark keeps the tab's background; on an idle tab it also takes the error color
			mark := st.Render(" ✗")
			if i != t.rc {
				mark = th.on(st, th.Err).Render(" ✗")
			}
			label = mark + label
		}
		if r.pinned {
			mark := st.Render(" ◆")
			if i != t.rc {
				mark = th.on(st, th.Warn).Render(" ◆")
			}
			label = mark + label
		}
		tabs = append(tabs, label)
	}
	t.rc = min(max(t.rc, 0), len(t.res)-1)
	rv := t.res[t.rc]
	info := th.Dim.Render(tookStr(rv.took))
	if rv.hasRows {
		info = th.Dim.Render(plural(rv.rows, "row") + " · " + tookStr(rv.took))
		if rv.trunc {
			info = th.Warn.Render("⚠ limit reached") + th.Dim.Render(" · ") + info
		}
	}
	t.resBarW = W - width(info) - 2
	from, to := tabWindow(t.resWidths(), t.rc, t.resBarW)
	tabs = tabs[from:to]
	if from > 0 {
		tabs = append([]string{th.Dim.Render("‹")}, tabs...)
	}
	if to < len(t.res) {
		tabs = append(tabs, th.Dim.Render("…"))
	}
	bar := fit(strings.Join(tabs, " "), t.resBarW) + " " + info + " "
	lines := []string{fit(bar, W)}
	switch {
	case rv.isErr:
		lines = append(lines, "")
		lines = append(lines, errorLines(th, rv.msg, W)...)
	case rv.msgView:
		lines = append(lines, "")
		for _, l := range wordWrap(orDefault(rv.msg, "(no messages)"), W-6) {
			lines = append(lines, "  "+l)
		}
		lines = append(lines, "", "  "+th.Dim.Render("m: back to the rows   s: save as text"))
	case rv.hasRows && rv.chart:
		lines = append(lines, chartLines(th, rv, t.chartKey(), W, H)...)
	case rv.hasRows:
		msgLine := rv.msg != "" && H > 3 // notices of a statement that also returned rows
		rv.grid.W, rv.grid.H = W, H-boolInt(msgLine)
		lines = append(lines, rv.grid.View(th, t.focusResults))
		if msgLine {
			first, rest, more := strings.Cut(marks(rv.msg), "\n")
			if more {
				first += fmt.Sprintf(" (+%d more lines: m)", strings.Count(rest, "\n")+1)
			}
			lines = append(lines, th.Dim.Render(fit(" "+first, W)))
		}
	default:
		lines = append(lines, "")
		for i, l := range wordWrap(rv.msg, W-6) {
			if i == 0 {
				lines = append(lines, "  "+th.OK.Render("✓ ")+l+th.Dim.Render(" · "+tookStr(rv.took)))
			} else {
				lines = append(lines, "    "+l)
			}
		}
	}
	out := strings.Split(strings.Join(lines, "\n"), "\n")
	if cut := len(out) - H; cut > 1 && H > 1 && rv.isText() {
		key := "↵"
		if !t.focusResults {
			key = boundKey(t.ws.a.d.Keys, keymap.Global, "focus_down") + " ↵"
		}
		at := H
		if hint := wordWrap(rv.hint, W-6); rv.hint != "" && len(hint)+3 < H { // the servers with the longest messages would hide it
			at -= len(hint)
			for i, l := range hint {
				out[at+1+i] = "    " + th.Dim.Render(l)
			}
		}
		out[at] = fit("  "+th.Dim.Render("… "+plural(cut, "more line")+"  ")+th.chips(key, "all of it"), W)
	}
	for len(out) < H+1 {
		out = append(out, strings.Repeat(" ", W))
	}
	return strings.Join(out[:H+1], "\n")
}

// emptyState centers a one-line message a little above the middle of a W x H area.
func emptyState(msg string, W, H int) string {
	return lipgloss.Place(W, H, lipgloss.Center, 0.4, msg)
}

var (
	sqlStateRe = regexp.MustCompile(`\s*\((SQLSTATE \w+)\)\s*$`)
	errHintRe  = regexp.MustCompile(`(?i)^\s*(line \d|hint|detail|position|where|context|\^)`)
)

// errorLines renders a failed statement: the first line bold in the error color, the rest dim,
// position / hint lines indented further, and a trailing "(SQLSTATE x)" moved to its own dim line.
func errorLines(th Theme, msg string, W int) []string {
	head, rest, _ := strings.Cut(strings.TrimSpace(marks(strings.ReplaceAll(msg, "\r\n", "\n"))), "\n")
	code := ""
	if m := sqlStateRe.FindStringSubmatchIndex(head); m != nil {
		code, head = head[m[2]:m[3]], head[:m[0]]
	}
	bold := th.Err.Bold(true)
	var out []string
	for i, l := range wordWrap(head, W-6) {
		lead := "    "
		if i == 0 {
			lead = "  " + bold.Render("✗") + " "
		}
		out = append(out, lead+bold.Render(l))
	}
	if rest != "" {
		for _, l := range strings.Split(rest, "\n") {
			ind := "    "
			if errHintRe.MatchString(l) {
				ind = "      "
			}
			for _, w := range wordWrap(strings.TrimRight(l, " \t\r"), W-len(ind)-2) {
				out = append(out, ind+th.Dim.Render(w))
			}
		}
	}
	if code != "" {
		out = append(out, "    "+th.Dim.Render(code))
	}
	return out
}

var _ = sort.Strings
