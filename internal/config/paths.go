package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// xdg returns an XDG base dir only when it is absolute (the spec says to ignore relative ones).
func xdg(name string) string {
	if x := os.Getenv(name); filepath.IsAbs(x) {
		return x
	}
	return ""
}

// base resolves an XDG base directory, falling back to home-relative parts when the variable is unset.
func base(env string, fallback ...string) string {
	if x := xdg(env); x != "" {
		return x
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(append([]string{h}, fallback...)...)
}

// ConfigDir is ~/.config/manydb (or $XDG_CONFIG_HOME/manydb). With no usable home it is relative;
// callers must check filepath.IsAbs (main does) rather than trust a CWD-relative file.
func ConfigDir() string {
	return filepath.Join(base("XDG_CONFIG_HOME", ".config"), "manydb")
}

// DataDir is ~/.local/share/manydb (or $XDG_DATA_HOME/manydb): history, saved queries, state.
func DataDir() string {
	return filepath.Join(base("XDG_DATA_HOME", ".local", "share"), "manydb")
}

// legacyNames are the names this program had before, newest first.
var legacyNames = []string{"webtuidb", "tuidb"}

// MigrateLegacy moves the directories of an earlier name (webtuidb, and tuidb before it) to their
// manydb names, so existing connections, history, saved queries and UI state survive the rename. It
// runs once at startup: nothing happens when there is no legacy directory or when the new one already
// exists (the new directory wins, and the legacy one is left untouched). With both legacy names on
// disk the newer one is moved. A failed move is an error rather than a silent fresh start, because
// starting empty would look like the user's data disappeared.
func MigrateLegacy() error {
	roots := []struct{ base, new string }{
		{base("XDG_CONFIG_HOME", ".config"), ConfigDir()},
		{base("XDG_DATA_HOME", ".local", "share"), DataDir()},
	}
	for _, r := range roots {
		for _, name := range legacyNames {
			old := filepath.Join(r.base, name)
			if _, err := os.Stat(r.new); err == nil {
				break
			}
			if _, err := os.Stat(old); err != nil {
				continue
			}
			if err := os.Rename(old, r.new); err != nil {
				// Another instance may have moved it between the stats above.
				if _, statErr := os.Stat(r.new); statErr == nil {
					break
				}
				return fmt.Errorf("move %s to %s: %w", old, r.new, err)
			}
		}
	}
	return nil
}

// AdoptLegacyEnv copies each WEBTUIDB_* environment variable to its MANYDB_* name when the new name
// is not set, so scripts and shell profiles written for the earlier name keep working.
func AdoptLegacyEnv() {
	const old, cur = "WEBTUIDB_", "MANYDB_"
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, old) {
			continue
		}
		if n := cur + strings.TrimPrefix(k, old); os.Getenv(n) == "" {
			os.Setenv(n, v)
		}
	}
}
