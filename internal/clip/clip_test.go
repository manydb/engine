package clip

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type buf struct{ bytes.Buffer }

func (*buf) Close() error { return nil }

func TestWrite(t *testing.T) {
	var b buf
	tty = func() (io.WriteCloser, error) { return &b, nil }
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("MANYDB_OSC52", "")
	if err := Write("hi"); !errors.Is(err, ErrNotTerminal) || b.Len() != 0 {
		t.Fatalf("local session wrote %q, err %v", b.String(), err)
	}
	t.Setenv("SSH_CONNECTION", "1.2.3.4 1 5.6.7.8 22")
	if err := Write("hi"); err != nil || b.String() != "\x1b]52;c;aGk=\x07" {
		t.Fatalf("got %q, err %v", b.String(), err)
	}
}

func TestSystemTool(t *testing.T) { // T-P2-12
	onPath := func(have ...string) func(string) (string, error) {
		return func(n string) (string, error) {
			for _, h := range have {
				if h == n {
					return "/usr/bin/" + n, nil
				}
			}
			return "", errors.New("not found")
		}
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	x11 := env(map[string]string{"DISPLAY": ":0"})
	for _, c := range []struct {
		goos string
		env  func(string) string
		look func(string) (string, error)
		want string
	}{
		{"darwin", x11, onPath("pbcopy"), "pbcopy"},
		{"windows", x11, onPath("clip"), "clip"},
		{"linux", env(map[string]string{"WAYLAND_DISPLAY": "wayland-0", "DISPLAY": ":0"}), onPath("wl-copy", "xclip"), "wl-copy"},
		{"linux", x11, onPath("wl-copy", "xsel"), "xsel --clipboard --input"},
		{"linux", x11, onPath("xclip", "xsel"), "xclip -selection clipboard"},
		{"linux", env(nil), onPath("xclip"), ""}, // no display: nothing to copy to
		{"darwin", x11, onPath(), ""},
	} {
		if got := strings.Join(systemTool(c.goos, c.env, c.look), " "); got != c.want {
			t.Errorf("%s: got %q, want %q", c.goos, got, c.want)
		}
	}
	if System("x") != ErrNoTool {
		t.Error("tests must never write the real clipboard")
	}
}

func TestPasteTool(t *testing.T) {
	for _, c := range []struct{ goos, wayland, display, have, want string }{
		{"darwin", "", "", "pbpaste", "pbpaste"},
		{"darwin", "", "", "", ""},
		{"linux", "wayland-0", ":0", "wl-paste xclip", "wl-paste --no-newline --type text"},
		{"linux", "wayland-0", ":0", "xclip", "xclip -selection clipboard -o"},
		{"linux", "", ":0", "wl-paste xsel", "xsel --clipboard --output"},
		{"linux", "", "", "xclip", ""},
	} {
		env := func(k string) string { return map[string]string{"WAYLAND_DISPLAY": c.wayland, "DISPLAY": c.display}[k] }
		look := func(n string) (string, error) {
			if slices.Contains(strings.Fields(c.have), n) {
				return n, nil
			}
			return "", errors.New("not found")
		}
		if got := strings.Join(pasteTool(c.goos, env, look), " "); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
	if _, err := Read(); err != ErrNoTool {
		t.Error("tests must never read the real clipboard")
	}
}

func TestReadWith(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh")
	}
	if s, err := readWith([]string{"sh", "-c", `printf 'a\tb\n'`}, 5*time.Second); s != "a\tb\n" || err != nil {
		t.Errorf("%q, %v", s, err)
	}
	began := time.Now()
	if _, err := readWith([]string{"sh", "-c", "sleep 5; echo"}, 50*time.Millisecond); err == nil || time.Since(began) > 3*time.Second {
		t.Errorf("a tool that hangs: %v after %v", err, time.Since(began))
	}
}
