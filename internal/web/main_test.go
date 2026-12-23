package web

import (
	"os"
	"testing"
)

// TestMain gives the tests a data folder of their own: saving the list of connections moves what is stored under a
// name, and the default chat store is in the user's.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "manydb-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_DATA_HOME", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
