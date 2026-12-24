package web

import (
	"errors"
	"manydb/internal/store"
	"net/http"
	"os"
	"regexp"
	"strings"
)

var chatIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (s *Server) chats() *store.Chats {
	s.chatOnce.Do(func() { s.chatStore = store.DefaultChats() })
	return s.chatStore
}

func (s *Server) chatList(ss *session, r *http.Request) (any, error) {
	var l []store.ChatSummary
	var err error
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		l = s.chats().Search(ss.name(), q)
	} else {
		l, err = s.chats().List(ss.name())
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"chats": nonNil(l)}, nil
}

func (s *Server) chatNew(ss *session, r *http.Request) (any, error) {
	name := ss.storesAs()
	ch := s.chats().New(name)
	if err := s.chats().Save(name, ch); err != nil {
		return nil, err
	}
	return ch, nil
}

func (s *Server) chatGet(ss *session, r *http.Request) (any, error) {
	id := r.PathValue("cid")
	if !chatIDRe.MatchString(id) {
		return nil, bad("bad chat id")
	}
	ch, err := s.chats().Load(ss.name(), id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &apiErr{Code: http.StatusNotFound, Msg: "no such chat"}
		}
		return nil, err
	}
	// a reopened chat gets the same blocks a fresh reply has, so Run knows which SQL only reads
	type msgOut struct {
		store.ChatMessage
		Blocks []sqlBlock `json:"blocks,omitempty"`
	}
	out := struct {
		*store.Chat
		Messages []msgOut `json:"Messages"`
	}{Chat: ch, Messages: []msgOut{}}
	for _, m := range ch.Messages {
		o := msgOut{ChatMessage: m}
		if m.Role == "assistant" {
			o.Blocks = sqlBlocks(ss.o.Sess.Caps().Dialect, m.Content)
		}
		out.Messages = append(out.Messages, o)
	}
	return out, nil
}

const maxChatBytes = 16 << 20

func (s *Server) chatPut(ss *session, r *http.Request) (any, error) {
	id := r.PathValue("cid")
	if !chatIDRe.MatchString(id) {
		return nil, bad("bad chat id")
	}
	var ch store.Chat
	if err := decode(r, &ch); err != nil {
		return nil, err
	}
	ch.ID = id // the URL names the chat, whatever the body says
	if len(ch.Messages) > 2000 {
		return nil, bad("a chat holds at most 2000 messages")
	}
	size := 0
	for _, m := range ch.Messages {
		if size += len(m.Content); size > maxChatBytes {
			return nil, bad("a chat holds at most %d MB of text", maxChatBytes>>20)
		}
	}
	if err := s.chats().Save(ss.storesAs(), &ch); err != nil {
		return nil, err
	}
	return ch, nil
}

func (s *Server) chatDelete(ss *session, r *http.Request) (any, error) {
	id := r.PathValue("cid")
	if !chatIDRe.MatchString(id) {
		return nil, bad("bad chat id")
	}
	return nil, s.chats().Delete(ss.storesAs(), id)
}
