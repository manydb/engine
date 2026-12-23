package ui

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// openIn writes raw to a new .sql file, opens it in a tab and types at its start.
func openIn(t *testing.T, raw string) (*harness, *queryTab, string) {
	t.Helper()
	h := newHarness(t, nil)
	h.connect()
	path := filepath.Join(t.TempDir(), "q.sql")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	h.pump(h.a.openSQLFile(path))
	q := h.queryTab()
	if q == nil || q.file != path {
		t.Fatal("the file is not open")
	}
	h.typeText("-")
	return h, q, path
}

func (h *harness) ex(q *queryTab, cmd string) { h.pump(q.vimEx(cmd, "")) }

func fileIs(t *testing.T, path, want string) {
	t.Helper()
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Fatalf("the file holds %q (%v), want %q", b, err, want)
	}
}

// #403: a file another program wrote since it was opened is not overwritten without a question.
func TestSaveAsksWhenTheFileChangedOnDisk(t *testing.T) {
	h, q, path := openIn(t, "select 1;\n")
	h.ex(q, "w")
	fileIs(t, path, "-select 1;\n") // what manydb wrote itself is no change
	h.typeText("-")
	h.ex(q, "w")
	fileIs(t, path, "--select 1;\n")

	os.WriteFile(path, []byte("select 'theirs';\n"), 0o600)
	h.typeText("-")
	h.ex(q, "w")
	h.want("changed on disk")
	h.press("esc")
	fileIs(t, path, "select 'theirs';\n")
	if !q.fileDirty() {
		t.Fatal("a refused save leaves the tab modified")
	}
	h.ex(q, "wq")
	h.want("changed on disk")
	h.press("y")
	fileIs(t, path, "---select 1;\n")
	if len(h.a.ws().tabs) != 0 {
		t.Fatal(":wq closes the tab once the file is written")
	}
}

func TestForcedSaveDoesNotAsk(t *testing.T) {
	h, q, path := openIn(t, "select 1;\n")
	os.WriteFile(path, []byte("theirs"), 0o600)
	h.ex(q, "w!")
	fileIs(t, path, "-select 1;\n")
	os.Remove(path)
	h.ex(q, "w") // deleted elsewhere: it is written again
	fileIs(t, path, "-select 1;\n")
}

// Save on closing and Save SQL to file ask the same question.
func TestCloseAndSaveAsAskWhenTheFileChanged(t *testing.T) {
	h, q, path := openIn(t, "select 1;")
	os.WriteFile(path, []byte("theirs"), 0o600)
	h.prefix("w")
	h.pickLabel("Save")
	h.want("changed on disk")
	h.press("esc")
	fileIs(t, path, "theirs")
	if len(h.a.ws().tabs) != 1 {
		t.Fatal("the tab was closed without its text being saved")
	}
	h.pump(q.saveAs())
	h.press("enter")
	h.want("⚠ Overwrite")
	h.press("y")
	h.want("changed on disk")
	h.press("y")
	fileIs(t, path, "-select 1;")
	if q.fileDirty() {
		t.Fatal("saved, but still marked as modified")
	}
}

// Two saves one after the other, the second asked for before the first is done, are no change by somebody else.
func TestTwoSavesInARow(t *testing.T) {
	h, q, path := openIn(t, "select 1;")
	first := h.later(q.vimEx("w", ""))
	h.typeText("-")
	second := h.later(q.vimEx("w", ""))
	first.land()
	second.land()
	h.wantNot("changed on disk")
	fileIs(t, path, "--select 1;")
}

func TestFileThatIsNotUTF8IsNotOpened(t *testing.T) {
	h := newHarness(t, nil)
	path := filepath.Join(t.TempDir(), "latin1.sql")
	raw := "select 'caf\xe9';"
	os.WriteFile(path, []byte(raw), 0o600)
	h.pump(h.a.openSQLFile(path)) // the viewer
	h.want("is not UTF-8 text")
	h.connect()
	h.pump(h.a.openSQLFile(path))
	h.want("is not UTF-8 text")
	if len(h.a.ws().tabs) != 0 {
		t.Fatal("it was opened")
	}
	fileIs(t, path, raw)
}

func TestSaveKeepsLinkAndMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a privilege and modes are not Unix ones")
	}
	h, q, path := openIn(t, "select 1;")
	os.Chmod(path, 0o664)
	link := filepath.Join(t.TempDir(), "link.sql")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	h.ex(q, "q!")
	h.pump(h.a.openSQLFile(link))
	h.typeText("-")
	h.ex(h.queryTab(), "w")
	fileIs(t, path, "-select 1;")
	if st, _ := os.Lstat(link); st.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o664 {
		t.Errorf("mode %v", st.Mode())
	}
}

func TestSaveKeepsLineEnds(t *testing.T) {
	h, q, path := openIn(t, "select 1;\r\nselect 2;\r\n")
	h.typeText("-")
	h.press("enter")
	h.ex(q, "w")
	fileIs(t, path, "--\r\nselect 1;\r\nselect 2;\r\n")
	copied := filepath.Join(t.TempDir(), "copy.sql")
	h.pump(q.saveAs())
	setField(t, h, "path", copied)
	h.press("enter")
	fileIs(t, copied, "--\r\nselect 1;\r\nselect 2;\r\n")
}

// #404: the byte order mark is not in the editor, and is there again in the saved file.
func TestSaveKeepsTheByteOrderMark(t *testing.T) {
	h, q, path := openIn(t, "\ufeffselect 1;\n")
	if q.ed.Text() != "-select 1;\n" {
		t.Fatalf("the editor holds %q", q.ed.Text())
	}
	h.ex(q, "w")
	fileIs(t, path, "\ufeff-select 1;\n")
}

func TestLikeFile(t *testing.T) {
	for _, c := range []struct{ raw, text, want string }{
		{"a\nb", "a\nc\nb", "a\nc\nb"},
		{"a\r\nb\r\n", "a\nx\ny\nb\n", "a\r\nx\r\ny\r\nb\r\n"},
		{"a\r\nb\nc\r\nd", "a\nb\nc\nd", "a\r\nb\nc\r\nd"}, // mixed ends, nothing changed
		{"a\r\nb\nc\r\nd\n", "a\nb\nC\nd\n", "a\r\nb\nC\r\nd\n"},
		{"a\nb\nc\r\nd", "a\nb\nd", "a\nb\nd"},
		{"a\r\nb", "a\nb\nc", "a\r\nb\r\nc"},
		{"a\r\nb", "", ""},
		{"\r\n", "x", "x"},
		{"a\rb\rc", "a\nB\nc", "a\rB\rc"},
		{"\ufeffa\r\nb", "a\nc\nb", "\ufeffa\r\nc\r\nb"},
		{"\ufeffa", "b", "\ufeffb"},
		{"x\r\nx\r\nx", "x\nx\nx\nx", "x\r\nx\r\nx\r\nx"},
	} {
		if got := likeFile(c.raw, c.text); got != c.want {
			t.Errorf("likeFile(%q, %q) = %q, want %q", c.raw, c.text, got, c.want)
		}
	}
}
