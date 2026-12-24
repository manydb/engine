package web

import (
	"bytes"
	"fmt"
	"manydb/internal/config"
	"manydb/internal/keymap"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// themePreview is GET /theme?name=: a theme as the browser applies it, for the live preview in settings.
func (s *Server) themePreview(r *http.Request) (any, error) {
	name := r.URL.Query().Get("name")
	if !slices.Contains(config.AllThemes(), name) {
		return nil, &apiErr{Code: http.StatusNotFound, Msg: fmt.Sprintf("no theme named %q", name)}
	}
	return webTheme(config.PreviewTheme(s.cfg().Theme, name)), nil
}

func (s *Server) settingsSchema(r *http.Request) (any, error) {
	return map[string]any{"fields": schemaFields(s.cfg()), "path": s.configPath()}, nil
}

// schemaField is a settings field plus whether the browser may write it.
type schemaField struct {
	config.Field
	ReadOnly bool `json:"readOnly,omitempty"`
}

// schemaFields marks the path settings read-only, so one of them cannot fail a whole save.
func schemaFields(c config.Config) []schemaField {
	fs := config.Schema(c)
	out := make([]schemaField, len(fs))
	for i, f := range fs {
		out[i] = schemaField{Field: f, ReadOnly: slices.Contains(pathSettings, f.Key)}
	}
	return out
}

// pathSettings are the settings the browser may not change: they point the server at files or folders, or, for the
// audit log, would let a session end its own record.
var pathSettings = []string{"general.migrations_dir", "queries.shared_dirs", "theme.file", "web.tls_cert", "web.tls_key", "mcp.tls_cert", "mcp.tls_key", "security.audit", "security.audit_file"}

// startupSettings are the settings the server goes on reading from the config it started with (s.o.Cfg), by key or whole section ("mcp.").
// The answer to a save names the ones among the saved, and the page asks for a restart for those only.
var startupSettings = []string{"mcp.", "ai.", "queries.", "web.password", "web.tls_cert", "web.tls_key", "security.audit", "security.audit_file",
	"general.auto_update", "general.keep_alive", "general.default_safe_mode", "general.log_original_values", "general.recent_files", "general.connection_sort",
	"editor.return_on_error", "editor.query_params", "editor.param_format", "editor.indent", "editor.indent_width", "editor.indent_type", "editor.uppercase_keywords"}

// needRestart lists the saved settings that wait for a restart, sorted.
func needRestart(values map[string]string) []string {
	out := []string{}
	for k := range values {
		if slices.ContainsFunc(startupSettings, func(s string) bool { return k == s || strings.HasSuffix(s, ".") && strings.HasPrefix(k, s) }) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

const commentsWarning = "comments in config.toml were not kept"

// putSettings writes {values: {"section.key": "text"}} to config.toml after validating it, comments are not kept.
func (s *Server) putSettings(r *http.Request) (any, error) {
	var in struct{ Values map[string]string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if len(in.Values) == 0 {
		return nil, bad("no values to save")
	}
	for _, k := range pathSettings { // only config.toml itself may set these
		if _, ok := in.Values[k]; ok {
			return nil, bad("%s can only be edited in config.toml, not from the browser", k)
		}
	}
	had := config.HasComments(s.configPath())
	if err := config.ApplyValues(s.configPath(), in.Values); err != nil {
		return nil, bad("%v", err)
	}
	if err := s.reloadCfg(); err != nil {
		return nil, bad("saved, but the config does not load: %v", err)
	}
	keys := needRestart(in.Values)
	out := map[string]any{"fields": schemaFields(s.cfg()), "restart": len(keys) > 0, "restartKeys": keys}
	if had {
		out["warning"] = commentsWarning
	}
	return out, nil
}

// putKeys writes {keys: {"commit": ["x"]}} to [keys]; a keymap conflict is a 409 with the message and nothing is written.
func (s *Server) putKeys(r *http.Request) (any, error) {
	var in struct{ Keys map[string][]string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	cur := s.cfg()
	// The browser sends only the actions it edited; merge them into the overrides already in [keys] so the other
	// bindings survive. An empty list resets that action to its default.
	merged := map[string][]string{}
	for a, specs := range cur.KeyOverrides {
		merged[a] = specs
	}
	for a, specs := range in.Keys {
		if len(specs) == 0 {
			delete(merged, a)
		} else {
			merged[a] = specs
		}
	}
	// dry run: the same "takes the key from" check as the terminal UI's key form
	old, _, _ := cur.KeymapChecked(pluginBindings())
	next := cur
	next.KeyOverrides = merged
	nm, _, err := next.KeymapChecked(pluginBindings())
	if err != nil {
		return nil, &apiErr{Code: http.StatusConflict, Msg: err.Error()}
	}
	if old != nil {
		var changed []string // the actions this save edits; losing one of those is the point of the edit
		for a, specs := range in.Keys {
			if !slices.Equal(specs, cur.KeyOverrides[a]) {
				changed = append(changed, a)
			}
		}
		if len(changed) == 0 {
			changed = []string{""}
		}
		var terr error
		for _, e := range changed {
			if terr = keymap.TakenFrom(old, nm, e); terr == nil {
				break
			}
		}
		if terr != nil {
			return nil, &apiErr{Code: http.StatusConflict, Msg: terr.Error()}
		}
	}
	had := config.HasComments(s.configPath())
	if err := config.WriteKeys(s.configPath(), merged, pluginBindings()...); err != nil {
		return nil, &apiErr{Code: http.StatusConflict, Msg: err.Error()}
	}
	if err := s.reloadCfg(); err != nil {
		return nil, bad("saved, but the config does not load: %v", err)
	}
	if had {
		return map[string]any{"warning": commentsWarning}, nil
	}
	return nil, nil
}

// settings returns the resolved configuration as TOML, with every secret blanked, and the file it came from.
// shortcut: read only. Editing config.toml from a browser would need a validated writer; the terminal UI opens it in $EDITOR.
func (s *Server) settings(r *http.Request) (any, error) {
	c := s.o.Cfg
	blank := func(v *string) {
		if *v != "" {
			*v = "(hidden)"
		}
	}
	noUser := func(v *string) { // a base URL may carry user:pass@
		if u, err := url.Parse(*v); err == nil && u.User != nil {
			u.User = nil
			*v = u.String()
		}
	}
	blank(&c.AI.APIKey)
	blank(&c.AI.APIKeyCmd) // a command may embed the key itself
	noUser(&c.AI.BaseURL)
	blank(&c.Web.Password)
	blank(&c.Security.Passcode) // the bcrypt hash of the lock passcode
	c.Web.TLSCert, c.Web.TLSKey, c.MCP.TLSCert, c.MCP.TLSKey = "", "", "", ""
	ps := map[string]config.AIProvider{}
	for k, p := range c.AI.Providers {
		blank(&p.APIKey)
		blank(&p.APIKeyCmd)
		noUser(&p.BaseURL)
		ps[k] = p
	}
	c.AI.Providers = ps
	c.MCP.Tokens = append([]config.MCPToken(nil), c.MCP.Tokens...)
	for i := range c.MCP.Tokens {
		t := &c.MCP.Tokens[i]
		blank(&t.Value)
		t.Name, t.Scope, t.Connections = "token", "", nil
	}
	c.AlertTargets = append([]config.AlertTarget(nil), c.AlertTargets...)
	for i := range c.AlertTargets { // a webhook URL is a secret of its own
		t := &c.AlertTargets[i]
		blank(&t.URL)
		blank(&t.URLCmd)
		blank(&t.Password)
		blank(&t.PasswordCmd)
	}
	c.Schedules = append([]config.Schedule(nil), c.Schedules...)
	for i := range c.Schedules {
		blank(&c.Schedules[i].Notify) // a script often has the webhook URL in it
	}
	c.Keys = nil // raw TOML primitives; the key bindings are on the help screen
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(c); err != nil {
		return nil, err
	}
	return map[string]any{"path": s.configPath(), "text": b.String(), "readOnly": true}, nil
}
