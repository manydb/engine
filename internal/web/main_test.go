package web

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain gives the tests a data and a config folder of their own: saving the list of connections moves what is stored
// under a name, also in config.toml, and the default chat store is in the user's.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "manydb-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_DATA_HOME", dir)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
