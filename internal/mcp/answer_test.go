package mcp

import (
	"cmp"
	"context"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/store"
)

type emptySess struct{ *fakeSess }

func (e emptySess) Pin(context.Context) (db.Session, error) { return e, nil }
func (e emptySess) Exec(context.Context, string, int) (*db.Result, error) {
	return &db.Result{Columns: []db.ResultColumn{{Name: "a"}}, HasRows: true}, nil
}

// The answer is the text content. An output schema or a structuredContent of {} next to it would tell a client that
// the tool returned nothing.
func TestAnswersAreTextOnly(t *testing.T) {
	defer func(v string) { Version = v }(Version)
	Version = "v1.2.3"
	s := New(config.Config{General: config.General{RowLimit: 10}}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) {
		return emptySess{&fakeSess{}}, func() {}, nil
	}
	s.Hist = &store.History{Dir: t.TempDir()}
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
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.OutputSchema != nil {
			t.Errorf("%s publishes the output schema %v", tl.Name, tl.OutputSchema)
		}
	}
	if v := cs.InitializeResult().ServerInfo.Version; v != Version {
		t.Errorf("version %q, want %q", v, Version)
	}
	hints := map[string]string{"open_connection": "changes nothing for good, repeatable", "disconnect": "changes nothing for good", "execute_query": "may destroy"}
	for _, tl := range tools.Tools {
		got, a := "", tl.Annotations
		switch {
		case a == nil || a.DestructiveHint == nil:
			got = "none"
		case a.ReadOnlyHint && !*a.DestructiveHint:
			got = "reads"
		case *a.DestructiveHint && !a.ReadOnlyHint:
			got = "may destroy"
		case !*a.DestructiveHint:
			got = "changes nothing for good"
			if a.IdempotentHint {
				got += ", repeatable"
			}
		}
		if want := cmp.Or(hints[tl.Name], "reads"); got != want {
			t.Errorf("%s: hints %q, want %q", tl.Name, got, want)
		}
	}
	if len(tools.Tools) != 11 {
		t.Errorf("%d tools: a new one needs its hints checked here", len(tools.Tools))
	}
	r, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "list_connections"})
	if err != nil || r.StructuredContent != nil {
		t.Errorf("structuredContent %v, %v", r.StructuredContent, err)
	}
	// no rows and no history are empty lists, not null
	call(t, s, nil, "open_connection", map[string]any{"connection": "c"})
	if out, _ := call(t, s, nil, "execute_read_query", map[string]any{"connection": "c", "sql": "SELECT a FROM t"}); !strings.Contains(out, `"rows":[]`) {
		t.Error(out)
	}
	if out, _ := call(t, s, nil, "list_history", map[string]any{"connection": "c"}); out != "[]" {
		t.Error(out)
	}
}
