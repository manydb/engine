// finder.go: names the sidebar's list leaves out (Redis keys past the first 10,000) are searched on the server.

package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/store"
)

const (
	findDelay = 200 * time.Millisecond // a search starts when the text has rested this long
	findLimit = 1000                   // matches one search brings
	histLimit = 500                    // entries the History tab shows, of the whole history or of the matches
)

// finder runs the searches of one text box. What it finds joins the sidebar's list (sidebar.add), so opening, marking,
// pinning and completing a found key work as for a listed one.
type finder struct {
	w      *Workspace
	cancel context.CancelFunc
	text   string // the text of the last search
	busy   bool
	hits   map[string]bool // the names found for text: they count as matches whatever the box's own matching says
	note   string          // what the result leaves out, or why there is none
	rev    int             // counts the changes of hits
}

type foundMsg struct {
	f    *finder
	text string
	res  db.FoundObjects
	err  error
	done func() tea.Cmd
}

func (f *finder) stop() {
	if f.cancel != nil {
		f.cancel()
	}
	f.cancel, f.text, f.busy, f.hits, f.note = nil, "", false, nil, ""
	f.rev++
}

// search asks the server for text, instead of the text asked for before, and calls done when the matches have joined the
// list. It does nothing while the list holds everything, except for a pattern (text with a *), which only the server reads.
func (f *finder) search(text string, limit int, done func() tea.Cmd) tea.Cmd {
	if text == f.text {
		return nil
	}
	f.stop()
	if text == "" || f.w.caps.ObjectLimit == 0 || !f.w.sb.cut() && !strings.Contains(text, "*") {
		return nil
	}
	f.text, f.busy = text, true
	delay := findDelay
	if f.w.a.d.NoTimers {
		delay = 0
	}
	cmd, cancel := f.w.asyncCancel(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		m := foundMsg{f: f, text: text, done: done}
		select {
		case <-ctx.Done():
			m.err = ctx.Err()
			return m
		case <-time.After(delay):
		}
		if fo, ok := db.Finder(sess); ok {
			m.res, m.err = fo.FindObjects(ctx, text, limit)
		}
		return m
	})
	f.cancel = cancel
	return cmd
}

func (f *finder) take(m foundMsg) tea.Cmd {
	if m.text != f.text || !f.busy || errors.Is(m.err, context.Canceled) { // the text changed meanwhile
		return nil
	}
	f.busy, f.cancel = false, nil
	if m.err != nil {
		f.note = "search failed: " + errText(m.err)
	} else if m.res.Partial {
		f.note = "stopped early: type more"
	} else if m.res.More {
		f.note = "first " + thousands(len(m.res.Objects)) + " matches only"
	}
	f.hits = make(map[string]bool, len(m.res.Objects))
	for _, o := range m.res.Objects {
		f.hits[o.Name] = true
	}
	f.rev++
	f.w.sb.add(m.res.Objects)
	if m.done == nil {
		return nil
	}
	return m.done()
}

// cut says whether the server has more objects than the list.
func (s *sidebar) cut() bool { return s.total < 0 || s.total > int64(len(s.objs)) }

// findInList searches for the text of the sidebar's filter.
func (s *sidebar) findInList() tea.Cmd {
	switch s.tab {
	case 0:
	case 2:
		return s.findInHistory()
	default:
		return nil
	}
	return s.find.search(s.q.Value(), findLimit, nil)
}

// listed is the number of objects, and of how many when the list is cut.
func (s *sidebar) listed() string {
	switch {
	case s.total < 0: // the server did not say how many there are
		return "first " + thousands(len(s.objs))
	case s.cut():
		return thousands(len(s.objs)) + " of " + thousands(int(s.total))
	}
	return fmt.Sprint(len(s.objs))
}

// cutNote is the line under the sidebar's head: what the list or the search leaves out.
func (s *sidebar) cutNote(th Theme) string {
	switch {
	case s.tab == 2 && s.past.running():
		return " " + th.Warn.Render(s.w.a.spinner()) + th.Dim.Render(" searching…")
	case s.tab == 2 && s.past != nil && s.past.more:
		return " " + th.Warn.Render(fmt.Sprintf("newest %d matches", histLimit))
	case s.tab == 2 && s.past == nil && s.histMore && len(s.hist) > 0:
		return " " + th.Dim.Render(fmt.Sprintf("newest %d listed", histLimit))
	case s.tab != 0:
		return ""
	case s.find.busy:
		return " " + th.Warn.Render(s.w.a.spinner()) + th.Dim.Render(" searching all keys…")
	case s.find.note != "":
		return " " + th.Warn.Render(s.find.note)
	case s.cut() && s.q.Value() == "":
		return " " + th.Warn.Render(s.listed()+" keys listed")
	}
	return ""
}

// clearFilter empties the filter and forgets what was found for it.
func (s *sidebar) clearFilter() {
	s.q.Set("")
	s.find.stop()
	s.past = nil
}

// pastSearch is one search of the whole history, of which the sidebar lists only the newest entries.
type pastSearch struct {
	text string
	busy bool
	hits []store.HistoryEntry // while busy those of the search before, when they hold every match of this one
	of   string               // the text hits were found for
	more bool                 // there are older matches than hits
}

func (p *pastSearch) running() bool { return p != nil && p.busy }

// findInHistory searches the history file for the filter's text, once the text has rested for a moment. Until the answer
// is there the list shows the matches among the entries it has.
func (s *sidebar) findInHistory() tea.Cmd {
	text, was := s.q.Value(), s.past
	if text == "" {
		s.past = nil
		return nil
	}
	if was != nil && was.text == text {
		return nil
	}
	p := &pastSearch{text: text, busy: true}
	if was != nil && strings.Contains(strings.ToLower(text), strings.ToLower(was.of)) {
		p.hits, p.of = was.hits, was.of
	}
	s.past = p
	if s.w.a.d.NoTimers {
		return s.readPast(p)
	}
	return tea.Tick(findDelay, func(time.Time) tea.Msg { return liveMsg{func() tea.Cmd { return s.readPast(p) }} })
}

// readPast runs the search p, unless the text changed meanwhile.
func (s *sidebar) readPast(p *pastSearch) tea.Cmd {
	if s.past != p || s.w.closed {
		return nil
	}
	var es []store.HistoryEntry
	hist, conn, text := s.w.a.d.Hist, s.w.conn.Name, p.text // read off the UI loop
	return s.w.a.offLoop("history", func() (err error) { es, err = hist.List(conn, text, histLimit+1); return err }, func(err error) tea.Cmd {
		if s.past != p {
			return nil
		}
		p.busy = false
		if err != nil {
			return s.w.a.fail(err)
		}
		id, moved := s.selectedID(), s.sel > 0
		p.more = len(es) > histLimit
		p.hits, p.of = es[:min(len(es), histLimit)], text
		if moved { // the cursor stays on its entry; one that was not moved stays on the newest match
			s.selectID(id)
		}
		return nil
	})
}

// add puts found objects into the list, which stays sorted.
func (s *sidebar) add(objs []db.Object) {
	have := make(map[db.ObjRef]bool, len(s.objs))
	for _, o := range s.objs {
		have[o.ObjRef] = true
	}
	all := slices.Clone(s.objs)
	for _, o := range objs {
		if !have[o.ObjRef] {
			all = append(all, o)
		}
	}
	if len(all) == len(s.objs) {
		return
	}
	sortObjects(all)
	s.objs = all
	s.loads++
}

func sortObjects(objs []db.Object) {
	sort.SliceStable(objs, func(i, j int) bool {
		if objs[i].Kind != objs[j].Kind {
			return kindOrder(objs[i].Kind) < kindOrder(objs[j].Kind)
		}
		return strings.ToLower(objs[i].Name) < strings.ToLower(objs[j].Name)
	})
}

// stored is the object a stored list (pinned, recent) names. A cut list may leave it out, so it is taken to be there then.
func (s *sidebar) stored(byKey map[string]db.Object, key string) (db.Object, bool) {
	o, ok := byKey[key]
	if !ok && s.cut() {
		return db.Object{ObjRef: db.ObjRef{Name: key, Kind: db.KindTable}}, true
	}
	return o, ok
}

// found takes the answer of a search in. The sidebar's cursor stays on its item; in the filter's own list it stays on the
// first match when it has not been moved.
func (s *sidebar) found(m foundMsg) tea.Cmd {
	id, at := s.selectedID(), s.sel
	s.sel = 0
	s.step(0)
	first := s.sel == at
	s.sel = at
	cmd := m.f.take(m)
	if m.f == &s.find && first {
		s.rows() // the cursor follows its item into the new list, and only then goes to the top
		s.sel = 0
		s.step(0)
	} else {
		s.selectID(id)
	}
	return cmd
}

func thousands(n int) string {
	t := fmt.Sprint(n)
	for i := len(t) - 3; i > 0; i -= 3 {
		t = t[:i] + "," + t[i:]
	}
	return t
}
