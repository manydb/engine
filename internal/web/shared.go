package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"manydb/internal/board"
	"manydb/internal/share"
)

// sharedFolders lists the shared folders with their state, read on this machine only.
func (s *Server) sharedFolders(r *http.Request) (any, error) {
	out := []share.Status{}
	for _, f := range share.Folders(s.o.Queries.SharedDirs()) {
		out = append(out, share.Look(r.Context(), f))
	}
	return out, nil
}

// sharedFolder accepts only a configured folder: the page must not name others on the server.
func (s *Server) sharedFolder(path string) (share.Folder, error) {
	fs := share.Folders(s.o.Queries.SharedDirs())
	i := slices.IndexFunc(fs, func(f share.Folder) bool { return f.Path == path })
	if i < 0 {
		return share.Folder{}, bad("%q is not one of the shared folders", path)
	}
	return fs[i], nil
}

// sharedPublish writes a saved query ({query: its path}), a notebook ({text}) or a board ({board: its name}) into a
// shared folder as {folder, name}; an existing file is a 409 {exists:true} unless overwrite is set.
func (s *Server) sharedPublish(r *http.Request) (any, error) {
	var req struct {
		Path, Folder, Name string
		Query, Board, Text string
		Overwrite          bool
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	f, err := s.sharedFolder(req.Path)
	if err != nil {
		return nil, err
	}
	req.Name = strings.TrimSpace(req.Name)
	folder := strings.Trim(req.Folder, "/ ")
	switch {
	case req.Query != "":
		q, err := s.o.Queries.Read(req.Query)
		if err != nil || q.Shared || !strings.HasSuffix(req.Query, ".sql") {
			return nil, bad("%q is not one of your saved queries", req.Query)
		}
		_, err = s.o.Queries.Publish(f.Path, folder, req.Name, q.Keywords, q.SQL, req.Overwrite)
		return nil, publishErr(err)
	case req.Board != "":
		b, err := findBoard(req.Board)
		if err != nil {
			return nil, err
		}
		if b.Shared {
			return nil, bad("%s is in a shared folder already", b.Name)
		}
		b.Name = req.Name
		return nil, publishErr(board.Publish(f.Path, b, req.Overwrite))
	case strings.TrimSpace(req.Text) != "":
		_, err := s.o.Queries.Publish(f.Path, folder, req.Name, nil, req.Text, req.Overwrite)
		return nil, publishErr(err)
	}
	return nil, bad("nothing to publish: name a query or a board, or send a text")
}

func publishErr(err error) error {
	if errors.Is(err, share.ErrExists) {
		return &apiErr{Code: http.StatusConflict, Msg: err.Error(), Extra: map[string]any{"exists": true}}
	}
	if err != nil {
		return bad("%v", err)
	}
	return nil
}

type sharedReq struct{ Path, Message, Token string }

func (s *Server) sharedReq(r *http.Request) (sharedReq, share.Folder, error) {
	var req sharedReq
	if err := decode(r, &req); err != nil {
		return req, share.Folder{}, err
	}
	f, err := s.sharedFolder(req.Path)
	return req, f, err
}

func (s *Server) sharedPull(r *http.Request) (any, error) {
	_, f, err := s.sharedReq(r)
	if err != nil {
		return nil, err
	}
	changed, err := share.Pull(context.WithoutCancel(r.Context()), f) // a closed page must not kill git halfway; every git command has its own time limit
	if err != nil {
		return nil, bad("%v", err)
	}
	return map[string]any{"changed": changed}, nil
}

// sharedPreview answers what a push would commit and send; its token is what sharedPush wants back.
func (s *Server) sharedPreview(r *http.Request) (any, error) {
	_, f, err := s.sharedReq(r)
	if err != nil {
		return nil, err
	}
	p, err := share.PreviewPush(r.Context(), f)
	if err != nil {
		return nil, bad("%v", err)
	}
	return p, nil
}

func (s *Server) sharedPush(r *http.Request) (any, error) {
	req, f, err := s.sharedReq(r)
	if err != nil {
		return nil, err
	}
	said, err := share.Push(context.WithoutCancel(r.Context()), f, req.Message, req.Token) // as in sharedPull
	if err != nil {
		return nil, bad("%v", err)
	}
	return map[string]any{"message": said}, nil
}
