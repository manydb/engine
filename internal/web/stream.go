package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"manydb/internal/backup"
)

// lazyWriter sends headers on the first byte, so an error before any output can still be a JSON
// error, and flushes after every write so the browser gets the file as it is produced.
type lazyWriter struct {
	w       http.ResponseWriter
	head    func()
	started bool
}

func (l *lazyWriter) start() {
	if !l.started {
		l.started = true
		l.head()
	}
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	l.start()
	n, err := l.w.Write(p)
	if f, ok := l.w.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

// sendFile streams write's output as an attachment. It returns the error only while nothing has
// been sent; after that the connection is aborted so the client sees a failed download, not a short file.
func sendFile(w http.ResponseWriter, name, ctype string, write func(io.Writer) error) error {
	lw := &lazyWriter{w: w, head: func() {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Content-Disposition", mimeAttachment(name))
		w.Header().Set("Cache-Control", "no-store")
	}}
	if err := write(lw); err != nil {
		if !lw.started {
			return err
		}
		panic(http.ErrAbortHandler)
	}
	lw.start()
	return nil
}

type sse struct {
	w http.ResponseWriter
	f http.Flusher
}

// newSSE must be called before anything else is written; errors after this point travel as events.
func newSSE(r *http.Request) (*sse, error) {
	w := rw(r)
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("streaming is not supported by this connection")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	return &sse{w, f}, nil
}

func (e *sse) send(event string, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, b)
	e.f.Flush()
}

func (s *Server) job(ss *session, r *http.Request) (*job, error) {
	ss.mu.Lock()
	j := ss.jobs[r.PathValue("jid")]
	ss.mu.Unlock()
	if j == nil {
		return nil, &apiErr{Code: http.StatusNotFound, Msg: "no such job"}
	}
	return j, nil
}

// jobEvents streams a job as `progress` (counters and hits, when they change), `line` (new
// backup / restore output) and a final `done` ({error}). The polling endpoint keeps working.
// shortcut: the job is sampled every 150 ms rather than signalled, upgrade with a cond var if that shows up in a profile.
func (s *Server) jobEvents(ss *session, r *http.Request) (any, error) {
	j, err := s.job(ss, r)
	if err != nil {
		return nil, err
	}
	ev, err := newSSE(r)
	if err != nil {
		return nil, err
	}
	t := time.NewTicker(150 * time.Millisecond)
	defer t.Stop()
	var last string
	sentLines := 0
	for {
		snap := j.snapshot()
		lines := snap["lines"].([]string)
		if done, _ := snap["done"].(bool); !done { // the last lines still change: they come when the job is over
			lines = lines[:min(len(lines), backup.KeepFirst)]
		}
		for ; sentLines < len(lines); sentLines++ {
			ev.send("line", map[string]any{"line": lines[sentLines]})
		}
		delete(snap, "lines")
		done, _ := snap["done"].(bool)
		errMsg, _ := snap["error"].(string)
		delete(snap, "done")
		delete(snap, "error")
		if b, _ := json.Marshal(snap); string(b) != last {
			last = string(b)
			ev.send("progress", snap)
		}
		if done {
			ev.send("done", map[string]any{"error": errMsg, "download": snap["download"]})
			return streamed{}, nil
		}
		select {
		case <-t.C:
		case <-r.Context().Done():
			return streamed{}, nil
		case <-ss.stop:
			return streamed{}, nil
		}
	}
}

// jobFile hands out a finished export job's file and deletes it once a download completed (a failed one can be retried).
func (s *Server) jobFile(ss *session, r *http.Request) (any, error) {
	j, err := s.job(ss, r)
	if err != nil {
		return nil, err
	}
	j.mu.Lock()
	file, name, note, ready := j.file, j.fileName, j.note, j.done && j.err == ""
	j.mu.Unlock()
	if file == "" || !ready {
		return nil, &apiErr{Code: http.StatusNotFound, Msg: "this job has no file to download (not finished, failed, or already downloaded)"}
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, bad("%v", err)
	}
	noteHeader(rw(r), note)
	sent := false
	defer func() { // also runs when an aborted download panics with ErrAbortHandler: then the file stays for a retry
		f.Close()
		if !sent {
			return
		}
		os.Remove(file)
		j.mu.Lock()
		j.file = ""
		j.mu.Unlock()
	}()
	if err := sendFile(rw(r), name, "application/octet-stream", func(w io.Writer) error { _, err := io.Copy(w, f); return err }); err != nil {
		return nil, bad("%v", err)
	}
	sent = true
	return streamed{}, nil
}

// execStream is /exec as SSE. Per result i (a statement can have several): `columns` {i, stmt, columns}, `rows` {i, cells, shown?, notText?, isText?}
// in batches of 100, then `done` {i, affected, message, noticeId, durationMs, truncated, hasRows, error};
// `end` closes the stream. The gate, parameters and row limit are exactly /exec's, and fail the
// same way (a JSON error before the stream starts).
// shortcut: a statement's rows are fetched whole (up to the limit) and then sent in batches; a db.Cursor could feed them page by page.
func (s *Server) execStream(ss *session, r *http.Request) (any, error) {
	stmts, limit, sess, run, err := s.execPrep(ss, r)
	if err != nil {
		return nil, err
	}
	defer run.release()
	defer ss.startRun(r, &run)()
	ev, err := newSSE(r)
	if err != nil {
		return nil, err
	}
	var ran []string
	if len(stmts) > summarizeOver {
		it, n := ss.runSummary(r, sess, stmts, limit, run)
		// the same shape as the per-statement done below (and a columns event first), so the client state does not depend on the batch size
		ev.send("columns", map[string]any{"i": 0, "stmt": it.Stmt, "label": it.Label, "columns": it.Columns})
		ev.send("done", map[string]any{"i": 0, "stmt": it.Stmt, "label": it.Label, "error": it.Error, "affected": it.Affected, "message": it.Message, "noticeId": it.NoticeID,
			"durationMs": it.DurationMs, "truncated": it.Truncated, "hasRows": it.HasRows, "docs": it.Docs,
			"editable": it.Editable, "table": it.Table, "resultId": it.ResultID})
		for _, st := range stmts[:n] {
			ran = append(ran, st.Text)
		}
		ev.send("end", run.done(ss, ran))
		return streamed{}, nil
	}
	defer func() { ev.send("end", run.done(ss, ran)) }() // the pin and transaction state, also after a cancel
	n := 0
	send := func(it execItem) { // n counts the results, not the statements
		if it.Error == "" {
			ev.send("columns", map[string]any{"i": n, "stmt": it.Stmt, "label": it.Label, "columns": it.Columns})
			for from := 0; from < len(it.Cells); from += 100 {
				rows := map[string]any{"i": n, "cells": it.Cells[from:min(from+100, len(it.Cells))]}
				if s := it.Shown.part(from, 100); len(s) > 0 {
					rows["shown"] = s
				}
				if m := it.NotText.part(from, 100); len(m) > 0 {
					rows["notText"] = m
				}
				if m := it.IsText.part(from, 100); len(m) > 0 {
					rows["isText"] = m
				}
				ev.send("rows", rows)
			}
		}
		ev.send("done", map[string]any{"i": n, "stmt": it.Stmt, "label": it.Label, "error": it.Error, "affected": it.Affected, "message": it.Message, "noticeId": it.NoticeID,
			"durationMs": it.DurationMs, "truncated": it.Truncated, "hasRows": it.HasRows, "docs": it.Docs,
			"editable": it.Editable, "table": it.Table, "resultId": it.ResultID, "cursor": it.Cursor})
		n++
	}
	for i, st := range stmts {
		it := ss.execOne(r, sess, st, limit, i < maxEditablePerBatch, run)
		ran, run.before = append(ran, st.Text), st.Text
		stop := it.after(ss, run, i, len(stmts))
		send(it)
		for _, m := range it.more {
			send(m)
		}
		if stop {
			break
		}
		if r.Context().Err() != nil {
			return streamed{}, nil
		}
	}
	return streamed{}, nil
}
