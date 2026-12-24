package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A number that an earlier version accepted and wrote must not stop the start: it is brought into its range, the user
// is told, and the file stays as it is until the settings are saved.
func TestLoadFitsNumbersOutOfRange(t *testing.T) {
	get := func(c Config, key string) string {
		for _, f := range Schema(c) {
			if f.Key == key {
				return f.Value
			}
		}
		return "?"
	}
	for _, c := range []struct{ key, val, want string }{
		{"general.row_limit", "0", "300"},
		{"general.row_limit", "-5", "300"},
		{"general.row_limit", "5000000000", "1000000000"},
		{"general.query_timeout_secs", "-5", "0"},
		{"general.query_timeout_secs", "99999999", "2147483"},
		{"security.lock_after_mins", "-1", "0"},
		{"security.lock_after_mins", "9999999", "35791"},
		{"editor.indent_width", "-1", "4"},
		{"editor.indent_width", "40", "16"},
		{"web.font_size", "-3", "0"},
		{"web.font_size", "5", "6"},
		{"web.font_size", "200", "72"},
	} {
		p := filepath.Join(t.TempDir(), "config.toml")
		sec, name, _ := strings.Cut(c.key, ".")
		text := "# mine\n[" + sec + "]\n" + name + " = " + c.val + "\n"
		os.WriteFile(p, []byte(text), 0o600)
		cfg, err := Load(p)
		if err != nil || get(cfg, c.key) != c.want {
			t.Errorf("%s = %s: got %s, %v; want %s", c.key, c.val, get(cfg, c.key), err, c.want)
			continue
		}
		if w := strings.Join(cfg.Warnings, "|"); !strings.HasPrefix(w, p+": line 3: "+c.key+" = "+c.val+" is out of range") || !strings.HasSuffix(w, ": using "+c.want) || len(cfg.Warnings) != 1 {
			t.Errorf("%s = %s: warning %q", c.key, c.val, w)
		}
		if b, _ := os.ReadFile(p); string(b) != text {
			t.Errorf("%s: loading changed the file: %q", c.key, b)
		}
		if err := ApplyValues(p, map[string]string{c.key: c.val}); err == nil {
			t.Errorf("%s = %s: saving it must stay refused", c.key, c.val)
		}
		if b, _ := os.ReadFile(p); string(b) != text {
			t.Errorf("%s: a refused save changed the file: %q", c.key, b)
		}
		if err := ApplyValues(p, map[string]string{"table.auto_pretty_json": "true"}); err != nil {
			t.Errorf("%s = %s: another setting cannot be saved: %v", c.key, c.val, err)
		}
		if cfg, err := Load(p); err != nil || len(cfg.Warnings) != 0 || get(cfg, c.key) != c.want {
			t.Errorf("%s after a save: %s, %q, %v", c.key, get(cfg, c.key), cfg.Warnings, err)
		}
	}
}

// Every other error of the file names the file and the line.
func TestLoadErrorsNameFileAndLine(t *testing.T) {
	for _, c := range []struct {
		text string
		line string
	}{
		{"[general]\nprefx = 'C-a'\n", "line 2: unknown setting"},
		{"[general]\nprefix = 'C-nope'\n", "line 2: prefix"},
		{"# note\n[table]\nfilter_state = 'open'\n", "line 3: table.filter_state"},
		{"general.default_safe_mode = 'x'\n", "line 1: general.default_safe_mode"},
		{"[csv]\nquote = '\"'\ndelimiter = ';;'\n", "line 3: csv.delimiter"},
		{"[web]\ntls_key = 'x'\n", "line 2: web.tls_cert"},
		{"[ai.providers.local]\nprovider = 'ollama'\n", "line 1: ai.providers.local"},
		{"[[mcp.token]]\nname = 'a'\nscope = 'full'\n[[mcp.token]]\nname = 'a'\nscope = 'full'\n", "line 5: mcp.token"},
		{"[[tag]]\nname = 'a'\n[[tag]]\ncolor = 'red'\n", "line 3: [[tag]] needs a name"},
		{"[[tag]]\nname = 'a'\n[[tag]]\nname = 'a'\n", "line 4: duplicate [[tag]]"},
		{"[keys]\ncommmit = 'x'\n", "line 2: [keys] unknown action"},
		{"[keys]\nhelp = 'F1'\ncommit = 'Esc'\n", "line 3: [keys] commit"},
		{"[theme]\nname = '''\nweb.font_size = 1\n'''\n", "line 2: theme.name"},
		{"[general]\nrow_limit = 'x'\n", "line 2"},
	} {
		p := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(p, []byte(c.text), 0o600)
		if _, err := Load(p); err == nil || !strings.HasPrefix(err.Error(), p+": ") || !strings.Contains(err.Error(), c.line) {
			t.Errorf("%q: got %v, want %q", c.text, err, c.line)
		}
	}
}
