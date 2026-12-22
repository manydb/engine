package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A slow upload is not a stalled one: the server's ReadTimeout must not end it while data keeps arriving.
func TestSlowUploadIsNotCutOff(t *testing.T) {
	old := uploadStall
	uploadStall = 600 * time.Millisecond
	defer func() { uploadStall = old }()
	e := newEnv(t, "")
	id := e.open()
	srv := httptest.NewUnstartedServer(e.s.Handler())
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()
	send := func(chunks int, pause time.Duration) (int, string) {
		body, ct := multipartBody([2]string{"options", `{"source":"csv","header":true,"ref":{"Name":"t"},"confirmed":true}`}, [2]string{"file", "id\n" + strings.Repeat("1\n", 1000)})
		all, _ := io.ReadAll(body)
		pr, pw := io.Pipe()
		go func() {
			for i := range chunks {
				pw.Write(all[i*len(all)/chunks : (i+1)*len(all)/chunks])
				time.Sleep(pause)
			}
			pw.Close()
		}()
		req, _ := http.NewRequest("POST", srv.URL+"/api/sessions/"+id+"/import", pr)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", ct)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	if code, b := send(10, 100*time.Millisecond); code != 200 { // a second in all
		t.Errorf("slow upload: %d %s", code, b)
	}
	if code, b := send(3, 1500*time.Millisecond); code == 200 {
		t.Errorf("a stalled upload was accepted: %s", b)
	}
}

func TestUploadLeavesNoFileBehind(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("Windows keeps an open file")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	body, ct := multipartBody([2]string{"options", `{"source":"csv"}`}, [2]string{"file", "id\n1\n"})
	r := httptest.NewRequest("POST", "/", body)
	r.Header.Set("Content-Type", ct)
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, http.ResponseWriter(httptest.NewRecorder())))
	_, in, cleanup, err := importInput(r, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if l, _ := filepath.Glob(filepath.Join(dir, "*")); len(l) != 0 { // the import is running: a server killed now leaves nothing
		t.Errorf("left in the temp folder: %v", l)
	}
	if b, _ := io.ReadAll(in); string(b) != "id\n1\n" {
		t.Errorf("read %q", b)
	}
}
