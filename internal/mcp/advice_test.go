package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/store"
)

// TestNoticeFitsTheEngine: LIMIT and substr() were advised everywhere, also where the server refuses them (#631).
func TestNoticeFitsTheEngine(t *testing.T) {
	res := &db.Result{HasRows: true, Columns: make([]db.ResultColumn, 1)}
	for range 40 {
		res.Rows = append(res.Rows, []any{strings.Repeat("x", 100<<10)})
	}
	for dialect, c := range map[string]struct {
		has []string
		not string
	}{
		"postgres":   {[]string{"OFFSET", "substr(col::text"}, "LRANGE"},
		"clickhouse": {[]string{"OFFSET", "toString(col)", "arraySlice"}, "::text"},
		"redis":      {[]string{"LRANGE", "GETRANGE"}, "OFFSET"},
		"mongo":      {[]string{"$skip", "$substrCP", "$slice"}, "OFFSET"},
		"mssql":      {[]string{"FETCH NEXT", "SUBSTRING("}, "LIMIT"},
		"partiql":    {[]string{"condition on the key"}, "in parts"},
		"unheard-of": {[]string{"only ", "long values are cut"}, "ask for"},
	} {
		n, _ := answer(res, "", dialect).(map[string]any)["notice"].(string)
		for _, w := range c.has {
			if !strings.Contains(n, w) {
				t.Errorf("%s: no %q in %q", dialect, w, n)
			}
		}
		if strings.Contains(n, c.not) {
			t.Errorf("%s: %q in %q", dialect, c.not, n)
		}
	}
}

func TestHistoryHasALimitedSize(t *testing.T) {
	h := &store.History{Dir: t.TempDir()}
	s := New(config.Config{}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.Hist = h
	for i := range 600 {
		if err := h.Append("c", store.HistoryEntry{SQL: fmt.Sprintf("select %d /* %s */", i, strings.Repeat("x", 20<<10)), Source: "editor"}); err != nil {
			t.Fatal(err)
		}
	}
	list := func(limit int) (es []store.HistoryEntry, size int, notice string) {
		t.Helper()
		ctx := context.Background()
		ct, st := sdk.NewInMemoryTransports()
		if _, err := s.build(nil).Connect(ctx, st, nil); err != nil {
			t.Fatal(err)
		}
		cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		r, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "list_history", Arguments: map[string]any{"connection": "c", "limit": limit}})
		if err != nil || r.IsError {
			t.Fatal(err, r)
		}
		text := r.Content[0].(*sdk.TextContent).Text
		if err := json.Unmarshal([]byte(text), &es); err != nil {
			t.Fatal(err)
		}
		if len(r.Content) > 1 {
			notice = r.Content[1].(*sdk.TextContent).Text
		}
		return es, len(text), notice
	}
	if es, size, notice := list(10); len(es) != 10 || notice != "" || !strings.HasSuffix(es[9].SQL, "x */") {
		t.Errorf("what fits: %d entries, %d bytes, notice %q", len(es), size, notice)
	}
	if es, size, notice := list(200); len(es) != 200 || size > maxAnswer || !strings.Contains(notice, "long statements are cut") || !strings.HasSuffix(es[0].SQL, " bytes in all]") || !strings.HasPrefix(es[0].SQL, "select 599 ") {
		t.Errorf("many: %d entries, %d bytes, notice %q", len(es), size, notice)
	}
	if es, size, notice := list(600); len(es) >= 600 || len(es) < 300 || size > maxAnswer+2 || !strings.HasPrefix(notice, fmt.Sprintf("only the newest %d of the 600 entries", len(es))) {
		t.Errorf("too many: %d entries, %d bytes, notice %q", len(es), size, notice)
	}
}
