package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/relsign"
)

// fakeRelease serves GitHub's latest-release JSON, the archive and checksums.txt for v9.9.9; sum overrides the
// checksum when not empty.
func fakeRelease(t *testing.T, bin, sum string) *httptest.Server {
	return fakeSignedRelease(t, bin, sum, nil)
}

// fakeSignedRelease also publishes checksums.txt.sig, holding what sign returns for checksums.txt.
func fakeSignedRelease(t *testing.T, bin, sum string, sign func(sums []byte) string) *httptest.Server {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	tw.Write([]byte("hi"))
	tw.WriteHeader(&tar.Header{Name: "manydb", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg})
	tw.Write([]byte(bin))
	tw.Close()
	gz.Close()
	arch := buf.Bytes()
	if sum == "" {
		s := sha256.Sum256(arch)
		sum = hex.EncodeToString(s[:])
	}
	name := "manydb_9.9.9_linux_amd64.tar.gz"
	sums := fmt.Sprintf("%s  %s\n", sum, name)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			sig := ""
			if sign != nil {
				sig = fmt.Sprintf(`,{"name":"checksums.txt.sig","browser_download_url":"%s/sig"}`, srv.URL)
			}
			fmt.Fprintf(w, `{"tag_name":"v9.9.9","assets":[{"name":%q,"browser_download_url":"%s/a"},{"name":"checksums.txt","browser_download_url":"%s/sums"}%s]}`, name, srv.URL, srv.URL, sig)
		case "/a":
			w.Write(arch)
		case "/sums":
			w.Write([]byte(sums))
		case "/sig":
			w.Write([]byte(sign([]byte(sums))))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testUpdater(srv *httptest.Server, exe, current string) *updater {
	return &updater{client: srv.Client(), api: srv.URL + "/latest", current: current, exe: exe, goos: "linux", goarch: "amd64"}
}

func TestAutoUpdateInstallsNewerRelease(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "manydb")
	os.WriteFile(exe, []byte("old"), 0o755)
	srv := fakeRelease(t, "new", "")

	if msg := testUpdater(srv, exe, "1.0.0").run(); !strings.Contains(msg, "v9.9.9 is installed") {
		t.Fatalf("message = %q", msg)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("binary = %q, want the release's", b)
	}
	if st, _ := os.Stat(exe); st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("mode = %v, the new binary must stay executable", st.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".manydb-update-*")); len(left) > 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	if msg := testUpdater(srv, exe, "9.9.9").run(); msg != "" {
		t.Fatalf("up to date, message = %q", msg)
	}
	if msg := testUpdater(srv, exe, "dev").run(); msg != "" {
		t.Fatalf("development build, message = %q", msg)
	}
}

func TestAutoUpdateRefusesBadChecksum(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "manydb")
	os.WriteFile(exe, []byte("old"), 0o755)
	srv := fakeRelease(t, "evil", strings.Repeat("0", 64))

	if msg := testUpdater(srv, exe, "1.0.0").run(); !strings.Contains(msg, "could not be installed") || !strings.Contains(msg, "checksum") {
		t.Fatalf("message = %q", msg)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatalf("binary = %q, a bad download must leave the old one", b)
	}
}

func TestAutoUpdateLeavesManagedInstalls(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Cellar", "manydb", "1.0.0", "bin")
	os.MkdirAll(dir, 0o755)
	exe := filepath.Join(dir, "manydb")
	os.WriteFile(exe, []byte("old"), 0o755)
	msg := testUpdater(fakeRelease(t, "new", ""), exe, "1.0.0").run()
	if b, _ := os.ReadFile(exe); string(b) != "old" || !strings.Contains(msg, "package manager") {
		t.Fatalf("binary = %q, message = %q", b, msg)
	}
}

func TestAutoUpdateChecksTheSignature(t *testing.T) {
	pub, priv, err := relsign.Generate()
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := relsign.ParseKeys(pub)
	otherPub, otherPriv, _ := relsign.Generate()
	otherKeys, _ := relsign.ParseKeys(otherPub)
	good := func(sums []byte) string { s, _ := relsign.Sign(priv, keys, sums); return s }
	for _, c := range []struct {
		name string
		sign func([]byte) string
		want string
		bin  string
	}{
		{"signed", good, "v9.9.9 is installed", "new"},
		{"unsigned", nil, "not signed", "old"},
		{"another key", func(sums []byte) string { s, _ := relsign.Sign(otherPriv, otherKeys, sums); return s }, "signature is not valid", "old"},
		{"other checksums", func([]byte) string { return good([]byte("x")) }, "signature is not valid", "old"},
		{"garbage", func([]byte) string { return "<html>" }, "signature is not valid", "old"},
	} {
		t.Run(c.name, func(t *testing.T) {
			exe := filepath.Join(t.TempDir(), "manydb")
			os.WriteFile(exe, []byte("old"), 0o755)
			u := testUpdater(fakeSignedRelease(t, "new", "", c.sign), exe, "1.0.0")
			u.keys = keys
			if msg := u.run(); !strings.Contains(msg, c.want) {
				t.Errorf("message = %q, want %q", msg, c.want)
			}
			if b, _ := os.ReadFile(exe); string(b) != c.bin {
				t.Errorf("binary = %q, want %q", b, c.bin)
			}
		})
	}
}
