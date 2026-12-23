package mcp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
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
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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
