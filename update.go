package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"manydb/internal/relsign"
)

const maxArchive = 200 << 20 // a release archive is ~30 MB; anything far bigger is not ours

// updater replaces the running binary with the latest GitHub release when that is newer. Both UIs run it in the
// background at start ([general] auto_update); the new version is used from the next start.
type updater struct {
	client  *http.Client
	api     string // the latest-release endpoint
	current string // this build's version
	exe     string // the binary to replace
	goos    string
	goarch  string
	keys    []ed25519.PublicKey // release keys this build trusts; with none, only the checksum is checked
	keysErr error
}

func newUpdater() *updater {
	exe, _ := os.Executable()
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	keys, err := relsign.Keys()
	return &updater{client: &http.Client{Timeout: 2 * time.Minute}, api: latestAPIURL, current: versionString(), exe: exe, goos: runtime.GOOS, goarch: runtime.GOARCH, keys: keys, keysErr: err}
}

// managed: a package manager owns this binary and updates it itself.
func managed(exe string) bool {
	for _, s := range []string{"/Cellar/", "/homebrew/", "/linuxbrew/", "/nix/store/", "/snap/"} {
		if strings.Contains(filepath.ToSlash(exe), s) {
			return true
		}
	}
	return false
}

// run checks and, when a newer release exists, installs it. It returns one line for the user ("" when there is
// nothing to say: up to date, a development build, offline). It never blocks the UI: callers run it in a goroutine.
func (u *updater) run() string {
	if _, ok := versionNums(u.current); !ok || u.exe == "" {
		return "" // a development build has nothing to compare
	}
	dir := filepath.Dir(u.exe)
	cleanup(dir, u.exe)
	rel, err := u.latest()
	if err != nil || !newer(rel.Tag, u.current) {
		return "" // offline or up to date: say nothing, try again next start
	}
	if managed(u.exe) {
		return fmt.Sprintf("manydb %s is available; update it with your package manager", rel.Tag)
	}
	if err := u.install(rel); err != nil {
		return fmt.Sprintf("manydb %s is available but could not be installed (%v); see %s", rel.Tag, err, releasesURL)
	}
	return fmt.Sprintf("manydb %s is installed; restart to use it", rel.Tag)
}

type release struct {
	Tag    string `json:"tag_name"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func (u *updater) latest() (release, error) {
	var rel release
	req, _ := http.NewRequest(http.MethodGet, u.api, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	c := *u.client
	c.Timeout = updateTimeout
	resp, err := c.Do(req)
	if err != nil {
		return rel, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return rel, errors.New(resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil || rel.Tag == "" {
		return rel, errors.New("unexpected release data")
	}
	return rel, nil
}

func (u *updater) asset(rel release, name string) string {
	for _, a := range rel.Assets {
		if a.Name == name {
			return a.URL
		}
	}
	return ""
}

func (u *updater) get(url string, limit int64) ([]byte, error) {
	resp, err := u.client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("download: too large")
	}
	return b, err
}

// install downloads this platform's archive (goreleaser's manydb_<version>_<os>_<arch>.tar.gz or .zip), checks the
// signature of the release's checksums.txt and the archive against it, and swaps the binary in with a rename, so a
// failure leaves the old one. The archive's name carries the version, so an old signed release cannot pass as a new one.
func (u *updater) install(rel release) error {
	ext := ".tar.gz"
	if u.goos == "windows" {
		ext = ".zip"
	}
	name := fmt.Sprintf("manydb_%s_%s_%s%s", strings.TrimPrefix(rel.Tag, "v"), u.goos, u.goarch, ext)
	archURL, sumURL := u.asset(rel, name), u.asset(rel, "checksums.txt")
	if archURL == "" || sumURL == "" {
		return fmt.Errorf("no %s in the release", name)
	}
	dir := filepath.Dir(u.exe)
	probe, err := os.CreateTemp(dir, ".manydb-update-*") // a folder we cannot write: fail before downloading
	if err != nil {
		return fmt.Errorf("cannot write %s", dir)
	}
	probe.Close()
	tmp := probe.Name()
	defer os.Remove(tmp)

	sums, err := u.get(sumURL, 1<<20)
	if err != nil {
		return err
	}
	if err := u.verify(rel, sums); err != nil {
		return err
	}
	want := ""
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && f[1] == name {
			want = f[0]
		}
	}
	if want == "" {
		return fmt.Errorf("%s is not in checksums.txt", name)
	}
	arch, err := u.get(archURL, maxArchive)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(arch); hex.EncodeToString(sum[:]) != want {
		return errors.New("the download does not match its checksum")
	}
	bin, err := extract(arch, ext, filepath.Base(u.exe))
	if err != nil {
		return err
	}
	mode := os.FileMode(0o755)
	if st, err := os.Stat(u.exe); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.WriteFile(tmp, bin, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil { // WriteFile keeps the probe's 0600
		return err
	}
	if u.goos == "windows" { // a running .exe cannot be replaced, but it can be renamed out of the way
		old := u.exe + ".old"
		os.Remove(old)
		if err := os.Rename(u.exe, old); err != nil {
			return err
		}
		if err := os.Rename(tmp, u.exe); err != nil {
			os.Rename(old, u.exe)
			return err
		}
		return nil
	}
	return os.Rename(tmp, u.exe)
}

// verify checks checksums.txt against its signature. A build that trusts a key refuses an unsigned release.
func (u *updater) verify(rel release, sums []byte) error {
	if u.keysErr != nil {
		return u.keysErr
	}
	if len(u.keys) == 0 {
		return nil
	}
	sigURL := u.asset(rel, relsign.SigName)
	if sigURL == "" {
		return errors.New("the release is not signed")
	}
	sig, err := u.get(sigURL, 4<<10)
	if err != nil {
		return err
	}
	return relsign.Verify(u.keys, sums, sig)
}

// extract returns the manydb binary from a release archive.
func extract(arch []byte, ext, exeName string) ([]byte, error) {
	want := map[string]bool{"manydb": true, "manydb.exe": true, exeName: true}
	if ext == ".zip" {
		zr, err := zip.NewReader(bytes.NewReader(arch), int64(len(arch)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if want[filepath.Base(f.Name)] && !f.FileInfo().IsDir() {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, maxArchive))
			}
		}
		return nil, errors.New("no manydb binary in the archive")
	}
	gz, err := gzip.NewReader(bytes.NewReader(arch))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, errors.New("no manydb binary in the archive")
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg && want[filepath.Base(h.Name)] {
			return io.ReadAll(io.LimitReader(tr, maxArchive))
		}
	}
}

// cleanup removes what an earlier update left: the old Windows binary, and downloads cut off when manydb quit.
func cleanup(dir, exe string) {
	os.Remove(exe + ".old")
	left, _ := filepath.Glob(filepath.Join(dir, ".manydb-update-*"))
	for _, p := range left {
		if st, err := os.Stat(p); err == nil && time.Since(st.ModTime()) > 10*time.Minute {
			os.Remove(p)
		}
	}
}
