package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
	"manydb/internal/schedule"
	"manydb/internal/ui"
)

// scheduler is the [[schedule]] runner of the server, built on first use (so tests that never ask pay nothing).
type scheduler struct {
	once   sync.Once
	runner *schedule.Runner
	err    error
	mu     sync.Mutex
	alerts []map[string]any // alert changes not yet fetched by the page (bounded)
}

// push keeps a message until the page fetches it.
func (sc *scheduler) push(name string, alert bool, message string, at time.Time) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.alerts = append(sc.alerts, map[string]any{"name": name, "alert": alert, "message": message, "time": at})
	if len(sc.alerts) > 50 {
		sc.alerts = sc.alerts[len(sc.alerts)-50:]
	}
}

func (s *Server) schedules() (*schedule.Runner, error) {
	sc := &s.sched
	sc.once.Do(func() {
		if len(s.o.Cfg.Schedules) == 0 {
			return
		}
		specs, err := schedule.Parse(s.o.Cfg.Schedules, s.o.Conns, s.o.Cfg.AlertTargets)
		if err != nil {
			sc.err = err
			return
		}
		open := func(ctx context.Context, c config.Connection) (db.Session, func(), error) {
			o, err := s.o.Connect(ctx, c) // the guarded connect: masks, the audit log and read_only hold here too
			if err != nil {
				return nil, nil, err
			}
			return o.Sess, o.Close, nil
		}
		sc.runner = schedule.New(specs, s.o.Conns, open, config.DataDir())
		sc.runner.OnAlert = func(sp schedule.Spec, r schedule.Run, alert bool) {
			sc.push(sp.Name, alert, schedule.Message(sp, r, alert), r.Time)
		}
		sc.runner.OnDeliveryFailed = func(sp schedule.Spec, d schedule.Delivery) {
			sc.push(sp.Name, true, d.Failure(sp.Name), d.Time)
		}
	})
	return sc.runner, sc.err
}

// StartSchedules starts the timers; Run calls it once the server is listening.
func (s *Server) StartSchedules(ctx context.Context) {
	if r, _ := s.schedules(); r != nil {
		r.Start(ctx)
	}
}

func runJSON(r *schedule.Run) any {
	if r == nil {
		return nil
	}
	return map[string]any{"time": r.Time, "value": r.Value, "rows": r.Rows, "alert": r.Alert, "error": r.Error, "ms": r.Millis}
}

func deliveriesJSON(ds []schedule.Delivery) []any {
	out := []any{}
	for _, d := range ds {
		out = append(out, map[string]any{"target": d.Target, "time": d.Time, "test": d.Test, "error": d.Error, "tries": d.Tries})
	}
	return out
}

// listSchedules answers the schedules with their latest runs and the alert changes since the last call
// (?alerts=1 drains them: the page that asks shows them once).
func (s *Server) listSchedules(r *http.Request) (any, error) {
	runner, err := s.schedules()
	out := map[string]any{"configured": runner != nil, "schedules": []any{}, "alerts": []any{}}
	if err != nil {
		out["error"] = err.Error()
		return out, nil
	}
	if runner == nil {
		return out, nil
	}
	list := []any{}
	for _, st := range runner.Status() {
		item := map[string]any{"name": st.Name, "connection": st.Connection, "query": st.Query, "every": st.Every.String(), "alert": st.Rule.Text,
			"running": st.Running, "alerting": !st.Since.IsZero(), "last": runJSON(st.Last),
			"targets": append([]string{}, st.Outlets()...), "deliveries": deliveriesJSON(st.Deliveries)}
		if !st.Since.IsZero() {
			item["since"] = st.Since
		}
		if !st.Next.IsZero() {
			item["next"] = st.Next
		}
		list = append(list, item)
	}
	out["schedules"], out["leader"] = list, runner.Leader()
	if r.URL.Query().Get("alerts") == "1" {
		s.sched.mu.Lock()
		if len(s.sched.alerts) > 0 {
			out["alerts"], s.sched.alerts = s.sched.alerts, nil
		}
		s.sched.mu.Unlock()
	}
	return out, nil
}

func (s *Server) runSchedule(r *http.Request) (any, error) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	runner, err := s.schedules()
	if err != nil {
		return nil, bad("%v", err)
	}
	if runner == nil {
		return nil, bad("no schedules are configured")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	run, err := runner.RunNow(ctx, req.Name)
	if err != nil {
		return nil, bad("%v", err)
	}
	return runJSON(&run), nil
}

// testSchedule sends a test alert to everything the schedule's alerts go to and answers how each went.
func (s *Server) testSchedule(r *http.Request) (any, error) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	runner, err := s.schedules()
	if err != nil {
		return nil, bad("%v", err)
	}
	if runner == nil {
		return nil, bad("no schedules are configured")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	ds, err := runner.SendTest(ctx, req.Name)
	if err != nil {
		return nil, bad("%v", err)
	}
	return map[string]any{"deliveries": deliveriesJSON(ds)}, nil
}

// auditLog answers the newest audit entries, oldest first: ?connection= keeps one connection, ?filter= is a
// substring of the connection, statement, user or error, ?limit= how many (default 500, at most 5000);
// a page ends sooner when its statements are long (guard.PageText).
// "older" in the answer, passed as ?before=, gives the entries before these; it is empty at the start of the log.
func (s *Server) auditLog(r *http.Request) (any, error) {
	sec := s.o.Cfg.Security
	if !sec.Audit {
		return map[string]any{"enabled": false, "entries": []any{}}, nil
	}
	q := r.URL.Query()
	limit := 500
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, bad("limit must be a positive number")
		}
		limit = min(n, 5000)
	}
	es, older, err := guard.ReadPage(sec.AuditFile, guard.Query{Connection: q.Get("connection"), Filter: q.Get("filter"), Limit: limit, Text: guard.PageText, Before: q.Get("before")})
	if errors.Is(err, guard.ErrMoved) || errors.Is(err, guard.ErrBefore) {
		return nil, bad("%v", err)
	}
	if err != nil {
		return nil, err
	}
	if es == nil {
		es = []guard.Entry{}
	}
	return map[string]any{"enabled": true, "entries": es, "older": older}, nil
}

// notebookReport runs the posted editor text as a notebook on the session and answers the rendered report.
func (s *Server) notebookReport(ss *session, r *http.Request) (any, error) {
	var req struct{ Text, Title, Format string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return nil, bad("the editor is empty")
	}
	format, ext := "html", "html"
	switch strings.ToLower(req.Format) {
	case "", "html":
	case "markdown", "md":
		format, ext = "markdown", "md"
	default:
		return nil, bad("unknown notebook format %q (want html or markdown)", req.Format)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	report, cells := ui.NotebookReport(ctx, ss.o.Sess, ss.connection(), req.Text, req.Title, format)
	return map[string]any{"name": "notebook." + ext, "content": report, "cells": cells}, nil
}
