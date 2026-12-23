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
)

const (
	findDelay = 200 * time.Millisecond // a search starts when the text has rested this long
	findLimit = 1000                   // matches one search brings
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
	if s.tab != 0 {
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
