package web

import (
	"bytes"
	"encoding/base64"
	"manydb/internal/config"
	"net/http"
	"slices"
)

// exportConns takes {Passphrase, Passwords, Group} as a POST body, never the URL, so the passphrase stays out of
// access logs and history. Source connections are not exported (they live in their own files). Passwords are only
// included under a passphrase.
func (s *Server) exportConns(r *http.Request) (any, error) {
	var req struct {
		Passphrase string
		Passwords  bool
		Group      string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	pass, withPw, group := req.Passphrase, req.Passwords, req.Group
	if withPw && pass == "" {
		return nil, bad("passwords can only be exported under a passphrase")
	}
	s.connMu.Lock()
	cs, _ := config.Exportable(s.o.Conns, group) // the page says how many it leaves out: it has the list
	s.connMu.Unlock()
	var b bytes.Buffer
	if err := config.ExportConnections(&b, cs, pass, withPw); err != nil {
		return nil, err
	}
	return &download{name: "connections.wtdb", data: b.Bytes()}, nil
}

// importConns adds the connections of an exported file to connections.toml. The file is
// `contentBase64` (an encrypted file is binary) or `content` (plain TOML text), plus `passphrase`.
// A name that already exists is never overwritten: the new connection is renamed, as in the terminal.
func (s *Server) importConns(r *http.Request) (any, error) {
	var req struct {
		Content, ContentBase64, Passphrase string
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	data := []byte(req.Content)
	if req.ContentBase64 != "" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(req.ContentBase64); err != nil {
			return nil, bad("contentBase64: %v", err)
		}
	}
	in, dropped, err := config.ImportConnectionsOpts(bytes.NewReader(data), req.Passphrase, false) // never keep commands from a file: the server would run them
	if err != nil {
		return nil, bad("%v", err)
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if err := s.reloadConns(); err != nil { // the list in memory would replace a file that was just edited by hand
		return nil, &apiErr{Code: http.StatusConflict, Msg: "connections.toml does not parse, so nothing can be saved until it is fixed: " + err.Error()}
	}
	addedConns, renamed := config.Imported(s.o.Conns, in)
	added := []string{}
	for _, c := range addedConns {
		added = append(added, c.Name)
	}
	if len(added) > 0 {
		if s.o.ConnPath != "" {
			own, _ := config.Exportable(s.o.Conns, "")
			if err := config.SaveConnections(s.o.ConnPath, append(own, addedConns...)); err != nil {
				return nil, err
			}
			s.stamp = s.connStamp()
		}
		before := s.o.Conns
		s.o.Conns = append(slices.Clone(before), addedConns...)
		if err := s.listChanged(before, s.o.Conns); err != nil {
			return nil, err
		}
	}
	if dropped == nil {
		dropped = []string{}
	}
	if renamed == nil {
		renamed = []string{}
	}
	return map[string]any{"added": added, "renamed": renamed, "dropped": dropped}, nil
}
