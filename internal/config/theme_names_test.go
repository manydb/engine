package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every theme there is loads by its name, the built-in ones also as "Silver Dark" and "silver_dark" (the docs'
// spellings); an installed theme keeps its name even when it reads like a built-in one.
func TestEveryThemeNameLoads(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	os.MkdirAll(ThemesDir(), 0o755)
	for _, n := range []string{"mine", "Jade_Dark"} {
		if err := os.WriteFile(filepath.Join(ThemesDir(), n+".toml"), []byte("[theme.colors]\naccent = \"#010203\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"Silver Dark": "silver-dark", "silver_dark": "silver-dark", " AUTO ": "auto"}
	for _, n := range ThemeNames {
		title := strings.ReplaceAll(n, "-", " ")
		want[strings.ToUpper(title[:1])+title[1:]], want[strings.ReplaceAll(n, "-", "_")] = n, n
	}
	for _, n := range AllThemes() {
		want[n] = n
	}
	f := filepath.Join(t.TempDir(), "config.toml")
	for name, is := range want {
		os.WriteFile(f, []byte("[theme]\nname = \""+name+"\"\n"), 0o600)
		c, err := Load(f)
		if err != nil || c.Theme.Name != is {
			t.Errorf("theme.name = %q: %q, %v; want %q", name, c.Theme.Name, err, is)
		}
		if installed := name == "mine" || name == "Jade_Dark"; installed != (c.Theme.File != "") {
			t.Errorf("theme.name = %q: file %q", name, c.Theme.File)
		}
	}
}
