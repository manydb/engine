package board

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/share"
)

func TestSharedBoards(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	team := filepath.Join(t.TempDir(), "team")
	os.MkdirAll(team, 0o755)
	SetSharedDirs([]string{team})
	defer SetSharedDirs(nil)
	b := Board{Name: "Sales", Connection: "shop", Panels: []Panel{{Title: "n", Kind: "number", Query: "SELECT 1"}}}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	if err := Publish(team, b, false); err != nil {
		t.Fatal(err)
	}
	if err := Publish(team, b, false); !errors.Is(err, share.ErrExists) {
		t.Errorf("%v", err)
	}
	outside := filepath.Join(t.TempDir(), "x.toml")
	os.WriteFile(outside, []byte("password = 's3cret'"), 0o600)
	os.Symlink(outside, filepath.Join(team, "boards", "x.toml"))
	os.WriteFile(filepath.Join(team, "boards", "bad.toml"), []byte("not toml"), 0o644)
	l, err := List()
	if err != nil || len(l) != 3 {
		t.Fatalf("%+v %v", l, err)
	}
	if l[0].Shared || l[0].Name != "Sales" {
		t.Errorf("%+v", l[0])
	}
	s := l[1]
	if s.Err != nil {
		s = l[2]
	}
	if !s.Shared || s.Name != "team/Sales" || s.OwnName() != "Sales" || s.Connection != "shop" || len(s.Panels) != 1 {
		t.Errorf("%+v", s)
	}
	if err := s.Save(); !errors.Is(err, ErrShared) {
		t.Errorf("%v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(team, "boards", "Sales.toml")); strings.Contains(string(raw), "Shared") || strings.Contains(string(raw), "team/") {
		t.Errorf("%s", raw)
	}
}
