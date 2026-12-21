package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQueriesFoldersAndOwnership(t *testing.T) {
	root := filepath.Join(t.TempDir(), "queries")
	q := &Queries{Root: root}
	if err := q.MkFolder("reports/2026"); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(root, "reports", "2026")); err != nil || !st.IsDir() {
		t.Fatalf("folder not made: %v", err)
	}
	if err := q.MkFolder("reports/2026"); err != nil {
		t.Errorf("making a folder that exists is not an error: %v", err)
	}
	// a folder name can never leave the queries folder
	for _, bad := range []string{"..", "../outside", "/etc", "a/../../b", "."} {
		if err := q.MkFolder(bad); err == nil {
			t.Errorf("MkFolder(%q) was allowed", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "outside")); err == nil {
		t.Fatal("a folder was created outside the root")
	}
	shared := t.TempDir()
	q.AddDir(shared)
	for p, want := range map[string]bool{
		filepath.Join(root, "a.sql"): true, filepath.Join(root, "reports", "2026", "b.sql"): true, root: true,
		filepath.Join(shared, "team.sql"): true, filepath.Join(filepath.Dir(root), "other.sql"): false,
		root + "-evil/x.sql": false, "relative.sql": false, "": false, filepath.Join(root, "..", "x.sql"): false,
	} {
		if got := q.Owns(p); got != want {
			t.Errorf("Owns(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestPaneSizesPersistAndReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.PaneSizes()) != 0 {
		t.Error("a new state has no dragged sizes")
	}
	in := map[string]int{"sidebar": 30, "detail": 44}
	if err := s.SetPaneSizes(in); err != nil {
		t.Fatal(err)
	}
	in["sidebar"] = 999 // the caller's map is not kept
	got := s.PaneSizes()
	if got["sidebar"] != 30 || got["detail"] != 44 {
		t.Errorf("%v", got)
	}
	got["detail"] = 1 // nor is the returned one the state's own
	if s.PaneSizes()["detail"] != 44 {
		t.Error("PaneSizes handed out the state's own map")
	}
	again, err := LoadState(path)
	if err != nil || again.PaneSizes()["sidebar"] != 30 {
		t.Errorf("sizes survive a restart: %v %v", again.PaneSizes(), err)
	}
	if err := s.SetPaneSizes(nil); err != nil || len(s.PaneSizes()) != 0 {
		t.Errorf("an empty map resets every pane: %v %v", s.PaneSizes(), err)
	}
}
