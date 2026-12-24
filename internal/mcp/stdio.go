package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// stdioTransport is the SDK's newline-delimited transport with a line filter in front. The SDK closes the session
// on the first line that is not a JSON-RPC message; here such a line gets a JSON-RPC error with id null and the
// session goes on. At end of input the session ends only once every request read so far has been answered.
// It also takes batches apart and puts their answers together: the SDK never answers a batch that holds a notification.
type stdioTransport struct {
	in  io.Reader
	out io.Writer
}

func (t stdioTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	pr, pw := io.Pipe()
	w := &answerWriter{w: t.out, pending: map[jsonrpc.ID]*batch{}, dropped: map[jsonrpc.ID]bool{}}
	w.done = sync.NewCond(&w.mu)
	go w.pump(t.in, pw)
	// pump has read the whole line already; the SDK's own limit of 16 MB would end the session, not only the call
	return (&sdk.IOTransport{Reader: pr, Writer: w, MaxLineLength: -1}).Connect(ctx)
}

// answerWriter serializes everything written to out and tracks the requests still waiting for an answer.
type answerWriter struct {
	w       io.Writer
	mu      sync.Mutex
	done    *sync.Cond
	pending map[jsonrpc.ID]*batch // nil for a request that came alone
	dropped map[jsonrpc.ID]bool   // cancelled requests of a batch: a late answer would not belong to anything
	version string                // the negotiated protocol version, from the answer to initialize
}

// batch is a list of requests, answered with one list once none of them is open.
type batch struct {
	ids     []jsonrpc.ID
	open    int
	answers map[jsonrpc.ID]json.RawMessage
}

// settle takes a request off the list of those waiting; answer is nil when it was cancelled. Its batch is written with
// the last one. a.mu is held.
func (a *answerWriter) settle(id jsonrpc.ID, answer []byte) error {
	b := a.pending[id]
	delete(a.pending, id)
	defer a.done.Broadcast()
	if b == nil {
		return nil
	}
	if answer != nil {
		b.answers[id] = bytes.Clone(answer)
	}
	if b.open--; b.open > 0 || len(b.answers) == 0 {
		return nil
	}
	list := make([]json.RawMessage, 0, len(b.answers))
	for _, id := range b.ids {
		if ans, ok := b.answers[id]; ok {
			list = append(list, ans)
		}
	}
	line, err := json.Marshal(list)
	if err == nil {
		_, err = a.w.Write(append(line, '\n'))
	}
	return err
}

func (a *answerWriter) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, derr := jsonrpc.DecodeMessage(bytes.TrimSpace(p))
	if derr == nil {
		if r, ok := m.(*jsonrpc.Response); ok && a.pending[r.ID] != nil {
			return len(p), a.settle(r.ID, bytes.TrimSpace(p))
		} else if ok && a.dropped[r.ID] {
			delete(a.dropped, r.ID)
			return len(p), nil
		}
	}
	n, err := a.w.Write(p)
	if derr == nil {
		if r, ok := m.(*jsonrpc.Response); ok {
			a.settle(r.ID, nil)
			var init struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if a.version == "" && json.Unmarshal(r.Result, &init) == nil {
				a.version = init.ProtocolVersion
			}
		}
	}
	return n, err
}

func (a *answerWriter) Close() error { return nil } // stdout stays open

// pump copies JSON-RPC lines from in to the SDK, answering the ones it would choke on.
func (a *answerWriter) pump(in io.Reader, pw *io.PipeWriter) {
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if s := bytes.TrimSpace(line); len(s) > 0 {
			msgs, code, msg := a.check(s)
			if code != 0 {
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": code, "message": msg}})
				a.Write(append(b, '\n'))
			}
			for _, m := range msgs {
				if _, werr := pw.Write(append(m, '\n')); werr != nil {
					return // the session is closed
				}
			}
		}
		if err != nil {
			a.mu.Lock()
			for len(a.pending) > 0 {
				a.done.Wait()
			}
			a.mu.Unlock()
			pw.CloseWithError(err)
			return
		}
	}
}

// check returns the messages of a line, or a JSON-RPC error code for one the SDK cannot take. It notes requests and cancels.
func (a *answerWriter) check(s []byte) (msgs []json.RawMessage, code int, msg string) {
	if !json.Valid(s) {
		return nil, jsonrpc.CodeParseError, "Parse error"
	}
	if s[0] == '[' {
		return a.checkBatch(s)
	}
	m, err := jsonrpc.DecodeMessage(s)
	if err != nil {
		return nil, jsonrpc.CodeInvalidRequest, "Invalid Request: " + err.Error()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.note(m, nil)
	return []json.RawMessage{s}, 0, ""
}

// note adds a request to those waiting, as a part of b unless that is nil, and takes a cancelled one out. a.mu is held.
func (a *answerWriter) note(m jsonrpc.Message, b *batch) {
	req, ok := m.(*jsonrpc.Request)
	if !ok {
		return
	}
	if req.ID.IsValid() {
		if _, waiting := a.pending[req.ID]; !waiting {
			a.pending[req.ID] = b
			delete(a.dropped, req.ID)
		}
	} else if req.Method == "notifications/cancelled" { // a cancelled request may never be answered
		var p struct {
			RequestID any `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			if id, err := jsonrpc.MakeID(p.RequestID); err == nil {
				if a.pending[id] != nil {
					a.dropped[id] = true
				}
				a.settle(id, nil)
			}
		}
	}
}

// noBatches is the first protocol version without JSON-RPC batches.
const noBatches = "2025-06-18"

// checkBatch refuses the batches of later versions and the malformed ones.
func (a *answerWriter) checkBatch(s []byte) ([]json.RawMessage, int, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.version >= noBatches {
		return nil, jsonrpc.CodeInvalidRequest, "Invalid Request: protocol version " + a.version + " has no batches, send one message per line"
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(s, &msgs); err != nil || len(msgs) == 0 {
		return nil, jsonrpc.CodeInvalidRequest, "Invalid Request: empty batch"
	}
	b, parsed := &batch{answers: map[jsonrpc.ID]json.RawMessage{}}, make([]jsonrpc.Message, len(msgs))
	for i, raw := range msgs {
		m, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return nil, jsonrpc.CodeInvalidRequest, "Invalid Request: " + err.Error()
		}
		if r, ok := m.(*jsonrpc.Request); ok && r.ID.IsValid() {
			if _, waiting := a.pending[r.ID]; waiting || slices.Contains(b.ids, r.ID) {
				return nil, jsonrpc.CodeInvalidRequest, "Invalid Request: two requests of the batch have the same id, or one that is still running has it"
			}
			b.ids = append(b.ids, r.ID)
		}
		parsed[i] = m
	}
	b.open = len(b.ids)
	for _, m := range parsed {
		a.note(m, b)
	}
	return msgs, 0, ""
}
