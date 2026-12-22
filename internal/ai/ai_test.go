package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/config"
)

func TestHelpers(t *testing.T) {
	if got := Mentions("join @orders with @app.settings and @orders, mail@x"); !reflect.DeepEqual(got, []string{"orders", "app.settings", "x"}) {
		t.Errorf("mentions %v", got) // "mail@x" is a known false positive
	}
	if got := SQLBlocks("a\n```sql\nSELECT 1;\n```\nb\n```sql\nSELECT 2\n```"); !reflect.DeepEqual(got, []string{"SELECT 1;", "SELECT 2"}) {
		t.Errorf("blocks %v", got)
	}
	if p := SystemPrompt("postgres", "app", map[string]string{"orders": "CREATE TABLE orders(id int)"}); !strings.Contains(p, "CREATE TABLE orders(id int)") || !strings.Contains(p, "postgres") {
		t.Errorf("prompt %q", p)
	}
}

func TestOpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" || !strings.Contains(string(b), `"model":"m"`) || !strings.Contains(string(b), "hi") {
			t.Errorf("bad request %s %s %s", r.URL.Path, r.Header.Get("Authorization"), b)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "yo"}}}})
	}))
	defer srv.Close()
	c := New(config.AI{Provider: "openai", Model: "m", BaseURL: srv.URL + "/v1"}, "k")
	got, err := c.Chat(context.Background(), "sys", []Message{{"user", "hi"}})
	if err != nil || got != "yo" {
		t.Errorf("%q %v", got, err)
	}
}

func TestAnthropic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" || !strings.Contains(string(b), `"model":"claude-x"`) || !strings.Contains(string(b), "sys") {
			t.Errorf("bad request %s %s", r.URL.Path, b)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()
	c := New(config.AI{Provider: "anthropic", Model: "claude-x", BaseURL: srv.URL}, "k")
	got, err := c.Chat(context.Background(), "sys", []Message{{"user", "hi"}})
	if err != nil || got != "hello" {
		t.Errorf("%q %v", got, err)
	}
}

func TestOpenAIParts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/chat/completions" || strings.Count(string(b), `"role"`) != 2 { // system + one non-empty message
			t.Errorf("bad request %s %s", r.URL.Path, b)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}]}`)
	}))
	defer srv.Close()
	c := New(config.AI{Provider: "openai", Model: "m", BaseURL: srv.URL}, "")
	got, err := c.Chat(context.Background(), "sys", []Message{{"user", "hi"}, {"assistant", " "}})
	if err != nil || got != "ab" {
		t.Errorf("%q %v", got, err)
	}
}

func stream(t *testing.T, provider string, h http.HandlerFunc) (shown, reply string, err error) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	c := New(config.AI{Provider: provider, Model: "m", BaseURL: srv.URL}, "k")
	reply, err = c.Stream(context.Background(), "sys", []Message{{"user", "hi"}}, func(s string) { shown += s + "|" })
	return shown, reply, err
}

// #10: the reply arrives in pieces; what a server does instead of streaming still gives an answer.
func TestStreamOpenAI(t *testing.T) {
	const a, b = `data: {"choices":[{"delta":{"role":"assistant","content":"Hel"}}]}` + "\n\n", `data: {"choices":[{"delta":{"content":"lo"},"finish_reason":null}]}` + "\n\n"
	const stop, usage = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n", `data: {"choices":[],"usage":{"total_tokens":3}}` + "\n\n"
	for name, tc := range map[string]struct{ body, shown, reply, err string }{
		"stream":          {": hello\n\n" + a + b + stop + usage + "data: [DONE]\n\n", "Hel|lo|", "Hello", ""},
		"no [DONE]":       {a + b + stop, "Hel|lo|", "Hello", ""},
		"CRLF":            {strings.ReplaceAll(a+b+stop, "\n", "\r\n"), "Hel|lo|", "Hello", ""},
		"cut off":         {a + b, "Hel|lo|", "Hello", "before the answer was complete"},
		"cut in a line":   {a + b[:20], "Hel|", "Hel", "before the answer was complete"},
		"error half-way":  {a + `data: {"error":{"message":"overloaded"}}` + "\n\n", "Hel|", "Hel", "overloaded"},
		"plain JSON body": {`{"choices":[{"message":{"content":"Hello"}}]}`, "", "Hello", ""},
	} {
		shown, reply, err := stream(t, "openai", func(w http.ResponseWriter, r *http.Request) {
			if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), `"stream":true`) {
				t.Errorf("not asked to stream: %s", b)
			}
			io.WriteString(w, tc.body)
		})
		if shown != tc.shown || reply != tc.reply || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: shown %q reply %q err %v", name, shown, reply, err)
		}
	}
	calls := 0
	_, reply, err := stream(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), `"stream"`) {
			http.Error(w, `{"error":"stream is not supported for this model"}`, 400)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"Hello"}}]}`)
	})
	if reply != "Hello" || err != nil || calls != 2 {
		t.Errorf("a refused stream: %q %v after %d calls", reply, err, calls)
	}
	if _, _, err := stream(t, "openai", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad key", 401) }); err == nil || !strings.Contains(err.Error(), "bad key") {
		t.Errorf("401: %v", err)
	}
}

func TestStreamAnthropic(t *testing.T) {
	const head = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: ping\ndata: {\"type\":\"ping\"}\n\n" +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}` + "\n\n" +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}` + "\n\n"
	tail := func(delta string) string {
		return "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: " +
			`{"type":"message_delta","delta":` + delta + `,"usage":{"output_tokens":3}}` + "\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	for name, tc := range map[string]struct{ body, reply, err string }{
		"stream":         {head + tail(`{"stop_reason":"end_turn","stop_sequence":null}`), "Hello", ""},
		"declined":       {head + tail(`{"stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"cyber","explanation":"No."}}`), "No.", ""}, // replaces the text shown
		"declined, bare": {head + tail(`{"stop_reason":"refusal","stop_sequence":null,"stop_details":null}`), "The model declined to answer.", ""},
		"cut off":        {head, "Hello", "before the answer was complete"},
		"error half-way": {head + "event: error\ndata: " + `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}` + "\n\n", "Hello", "Overloaded"},
	} {
		shown, reply, err := stream(t, "anthropic", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, tc.body)
		})
		if shown != "Hel|lo|" || reply != tc.reply || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: shown %q reply %q err %v", name, shown, reply, err)
		}
	}
	_, reply, err := stream(t, "anthropic", func(w http.ResponseWriter, _ *http.Request) { // never streams
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	if reply != "hello" || err != nil {
		t.Errorf("a server that does not stream: %q %v", reply, err)
	}
}
