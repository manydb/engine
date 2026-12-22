package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/share"
)

func TestPublishIntoASharedFolder(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	team, out := t.TempDir(), t.TempDir()
	qs := &Queries{Root: t.TempDir()}
	qs.AddDir(team)
	q, err := qs.Publish(team, "reports", "by status", []string{"orders"}, "SELECT 1", false)
	if err != nil || !q.Shared || q.Name != "by status" || q.SQL != "SELECT 1" || len(q.Keywords) != 1 {
		t.Fatalf("%+v %v", q, err)
	}
	if _, err := qs.Publish(team, "reports", "by status", nil, "SELECT 2", false); !errors.Is(err, share.ErrExists) {
		t.Errorf("%v", err)
	}
	if q, err := qs.Publish(team, "", "reports/by status", nil, "SELECT 2", true); err != nil || q.SQL != "SELECT 2" || filepath.Base(q.Folder) != "reports" {
		t.Errorf("%+v %v", q, err)
	}
	// a notebook that starts with a name comment keeps it
	text := "-- name: Weekly\n-- the note\nSELECT 3"
	if q, err := qs.Publish(team, "notebooks", "weekly report", nil, text, false); err != nil || q.Name != "weekly report" || strings.TrimSpace(q.SQL) != text {
		t.Errorf("%+v %v", q, err)
	}
	for _, bad := range [][2]string{{"../up", "x"}, {"", "../x"}, {".git", "x"}, {"", "a\nb"}, {"", " "}} {
		if _, err := qs.Publish(team, bad[0], bad[1], nil, "SELECT 1", true); err == nil {
			t.Errorf("published as %q", bad)
		}
	}
	if _, err := qs.Publish(out, "", "x", nil, "SELECT 1", false); err == nil {
		t.Error("published into a folder that is not configured")
	}

	// a link a teammate pushed must not show a file from outside the folder
	secret := filepath.Join(out, "secret.sql")
	os.WriteFile(secret, []byte("s3cret"), 0o600)
	if err := os.Symlink(secret, filepath.Join(team, "link.sql")); err != nil {
		t.Skip(err)
	}
	l, err := qs.List()
	if err != nil || len(l) != 2 {
		t.Errorf("%+v %v", l, err)
	}
	if q, err := qs.Read(filepath.ToSlash(filepath.Join(team, "link.sql"))); err == nil {
		t.Errorf("read through the link: %+v", q)
	}
}
