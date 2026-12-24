package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// A batch the SDK does not take and a line over its size limit get an answer; the session goes on.
func TestStdioSurvivesBatchesAndLongLines(t *testing.T) {
	s := New(config.Config{}, nil)
	ping := func(id int) string { return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, id) }
	for _, c := range []struct{ version, line, want string }{
		{"2025-06-18", `[` + ping(5) + `]`, `"code":-32600`},
		{"2025-06-18", `[]`, `"code":-32600`},
		{"2025-03-26", `[]`, `"code":-32600`},
		{"2025-03-26", `[1]`, `"code":-32600`},
		{"2025-03-26", `[` + ping(5) + `,` + ping(5) + `]`, `"code":-32600`},
		{"2025-03-26", `[` + ping(5) + `,` + ping(6) + `]`, `[{"jsonrpc":"2.0","id":5`},
		{"2025-06-18", `{"jsonrpc":"2.0","id":5,"method":"ping","params":{"_meta":{"x":"` + strings.Repeat("x", 17<<20) + `"}}}`, `"id":5,"result"`},
	} {
		// no deadline: a machine under load takes long for the 17 MB, and go test ends a session that hangs and shows where
		ctx, cancel := context.WithCancel(context.Background())
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ended := make(chan error, 1)
		go func() {
			err := s.build(nil).Run(ctx, stdioTransport{in: inR, out: outW})
			outW.CloseWithError(io.EOF)
			inR.CloseWithError(io.EOF)
			ended <- err
		}()
		out := bufio.NewReader(outR)
		ask := func(line string) string {
			go io.WriteString(inW, line+"\n")
			got, _ := out.ReadString('\n')
			return got
		}
		ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + c.version + `","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
		io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
		if got := ask(c.line); !strings.Contains(got, c.want) {
			t.Errorf("%s %.60s: got %q, want %s", c.version, c.line, got, c.want)
		}
		if got := ask(ping(9)); !strings.Contains(got, `"id":9`) {
			t.Errorf("%s %.60s ended the session (ping answered %q)", c.version, c.line, got)
		}
		inW.Close()
		<-ended
		cancel()
	}
}

// A batch is answered as one list also when the input ends right after it, when it holds a notification, and when one of
// its requests is cancelled.
func TestStdioAnswersEveryBatch(t *testing.T) {
	ping := func(id int) string { return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, id) }
	slow := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"open_connection","arguments":{"connection":"c"}}}`
	note := `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`
	cancelled := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`
	for name, c := range map[string]struct {
		lines string
		want  []string // the ids of each line that is answered
	}{
		"slow and fast":          {`[` + slow + `,` + ping(6) + `]`, []string{"[5 6]"}},
		"without a line end":     {ping(4) + "\n[" + slow + `]`, []string{"4", "[5]"}},
		"with notifications":     {`[` + note + `,` + slow + `,` + note + `,` + ping(6) + `]`, []string{"[5 6]"}},
		"only notifications":     {`[` + note + `,` + note + "]\n" + ping(4), []string{"4"}},
		"cancelled in the batch": {`[` + slow + `,` + ping(6) + `,` + cancelled + `]`, []string{"[6]"}},
		"cancelled later":        {`[` + slow + `,` + ping(6) + "]\n" + cancelled, []string{"[6]"}},
		"all cancelled":          {`[` + slow + "]\n" + cancelled + "\n" + ping(4), []string{"4"}},
	} {
		s := New(config.Config{}, []config.Connection{{Name: "c", Driver: "fake"}})
		s.connect = func(ctx context.Context, _ config.Connection) (db.Session, func(), error) {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
				return &fakeSess{}, func() {}, nil
			}
		}
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		go func() {
			s.build(nil).Run(ctx, stdioTransport{in: inR, out: outW})
			outW.Close()
		}()
		out := bufio.NewScanner(outR)
		io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n")
		out.Scan()
		io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"+c.lines)
		inW.Close()
		var got []string
		for out.Scan() {
			type msg struct{ ID int }
			var one msg
			var list []msg
			if json.Unmarshal(out.Bytes(), &list) == nil {
				ids := []int{}
				for _, m := range list {
					ids = append(ids, m.ID)
				}
				got = append(got, fmt.Sprint(ids))
			} else if err := json.Unmarshal(out.Bytes(), &one); err == nil {
				got = append(got, fmt.Sprint(one.ID))
			}
		}
		if ctx.Err() != nil {
			t.Errorf("%s: the server did not end", name)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: answered %v, want %v", name, got, c.want)
		}
		cancel()
	}
}
