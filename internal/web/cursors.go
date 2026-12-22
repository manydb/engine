package web

import (
	"context"
	"errors"
	"net/http"

	"manydb/internal/db"
)

// openResult is a cut result a query tab may continue. The entry outlives its cursor: it says that the statement ran
// through the safe-mode gate, and how far the browser has read, when it has to run again.
type openResult struct {
	tab, stmt string
	cur       db.Cursor // nil once gone
	why       string    // why it is gone
	pos       int       // rows handed out so far
}

func (ss *session) keepCursor(tab, stmt string, cur db.Cursor, pos int) string {
	id := randID(6)
	ss.curMu.Lock()
	defer ss.curMu.Unlock()
	if ss.curs == nil {
		ss.curs = map[string]*openResult{}
	}
	ss.curs[id] = &openResult{tab: tab, stmt: stmt, cur: cur, pos: pos}
	return id
}

// closeCursors ends the open results of a query tab ("" = every tab): the tab closed or runs something else.
func (ss *session) closeCursors(tab string) {
	var old []db.Cursor
	ss.curMu.Lock()
	for id, o := range ss.curs {
		if tab == "" || o.tab == tab {
			if o.cur != nil {
				old = append(old, o.cur)
			}
			delete(ss.curs, id)
		}
	}
	ss.curMu.Unlock()
	for _, c := range old {
		c.Close()
	}
}

// nextPage reads on in the open result id. known says the entry is there and stmt is what it ran; without a result,
// why tells the reason the statement has to run again.
func (ss *session) nextPage(ctx context.Context, id, stmt string, offset, limit int) (res *db.Result, known bool, why string, err error) {
	ss.curMu.Lock()
	o := ss.curs[id]
	if o == nil || o.stmt != stmt {
		ss.curMu.Unlock()
		return nil, false, "its open result was closed by a later run", nil
	}
	cur := o.cur
	o.cur = nil // taken: a second request for the same page must not read the one after it
	switch {
	case cur == nil && o.why == "":
		o.why = "another request was reading it"
	case cur != nil && o.pos != offset: // the answer to an earlier page never reached the browser
		o.why = "a page was lost on the way"
	}
	why = o.why
	ss.curMu.Unlock()
	if why != "" {
		if cur != nil {
			cur.Close()
		}
		return nil, true, why, nil
	}
	res, err = cur.Next(ctx, limit)
	var gone *db.CursorGone
	ss.curMu.Lock()
	defer ss.curMu.Unlock()
	if err != nil {
		if o.why = err.Error(); errors.As(err, &gone) {
			o.why = gone.Why
			return nil, true, gone.Why, nil
		}
		return nil, true, "", err
	}
	o.pos += len(res.Rows)
	if ss.curs[id] != o { // the tab closed meanwhile
		go cur.Close()
	} else if res.Truncated {
		o.cur = cur
	} else {
		delete(ss.curs, id)
	}
	return res, true, "", nil
}

// openCursor is id when that result can still be read on from row pos, else "".
func (ss *session) openCursor(id string, pos int) string {
	ss.curMu.Lock()
	defer ss.curMu.Unlock()
	if o := ss.curs[id]; o != nil && o.cur != nil && o.pos == pos {
		return id
	}
	return ""
}

// movePos corrects how far the browser is when it did not get every row of a page.
func (ss *session) movePos(id string, pos int) {
	ss.curMu.Lock()
	defer ss.curMu.Unlock()
	if o := ss.curs[id]; o != nil {
		o.pos = pos
	}
}

func (ss *session) forgetCursor(id string) {
	ss.curMu.Lock()
	defer ss.curMu.Unlock()
	delete(ss.curs, id)
}

// dropCursors: DELETE .../cursors/{tab}, sent when a query tab closes.
func (s *Server) dropCursors(ss *session, r *http.Request) (any, error) {
	ss.closeCursors(r.PathValue("tab"))
	return nil, nil
}
