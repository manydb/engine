// Package websrc finds the web app's source for the tests that compare the two UIs. The web app lives in its
// own repository (github.com/manydb/web); the parity tests read its TypeScript to check that every action,
// menu and setting the terminal UI has is there too.
package websrc

import (
	"os"
	"path/filepath"
	"testing"
)

// Dir returns the root of a checkout of the web repository (the folder that holds src/). MANYDB_WEB_SRC names
// it; without that, a checkout called "web" next to this repository is used. repoRoot is this repository's root
// as seen from the test's folder. With neither, the test is skipped: a build from the engine repository alone
// still passes, and CI sets MANYDB_WEB_SRC so the comparison always runs there.
func Dir(t testing.TB, repoRoot string) string {
	t.Helper()
	if d := os.Getenv("MANYDB_WEB_SRC"); d != "" {
		if _, err := os.Stat(filepath.Join(d, "src", "routes", "Workspace.tsx")); err != nil {
			t.Fatalf("MANYDB_WEB_SRC=%s is not a checkout of the web repository: %v", d, err)
		}
		return d
	}
	d := filepath.Join(repoRoot, "..", "web")
	if _, err := os.Stat(filepath.Join(d, "src", "routes", "Workspace.tsx")); err != nil {
		t.Skip("web sources not found: clone github.com/manydb/web next to this repository, or set MANYDB_WEB_SRC")
	}
	return d
}
