package web

import (
	"context"
	"fmt"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBackupFileConfined(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, f := range []string{"/etc/passwd", "../x.sql", "a/b.sql", "/tmp/x.sql"} {
		if _, _, err := backupFile(f); err == nil {
			t.Fatalf("%q must be refused", f)
		}
	}
	p, ex, err := backupFile("x.sql")
	if err != nil || ex || filepath.Dir(p) != filepath.Join(config.DataDir(), "backups") {
		t.Fatalf("name inside the dir: %q %v %v", p, ex, err)
	}
	os.WriteFile(p, nil, 0o600)
	if _, ex, _ := backupFile("x.sql"); !ex {
		t.Fatal("an existing file must be reported")
	}
	os.Symlink("/etc/hosts", filepath.Join(filepath.Dir(p), "l.sql"))
	if _, _, err := backupFile("l.sql"); err == nil {
		t.Fatal("a symlink must be refused")
	}
}

func TestBackupDisplayRedactedAndRestoreGated(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newEnv(t, "alert1")
	id := e.open()
	if m := e.ok("POST", "/api/sessions/"+id+"/backup", map[string]any{"File": "x.sql"}); m["tool"].(map[string]any)["Found"] == true && m["display"] == "" {
		t.Fatalf("a found tool must give a command: %v", m)
	}
	bin := t.TempDir() // stub tools so the test does not depend on a database client install
	for _, n := range []string{"pg_dump", "pg_restore", "psql"} {
		os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\n"), 0o755)
	}
	t.Setenv("PATH", bin)
	b := e.ok("POST", "/api/sessions/"+id+"/backup", map[string]any{"File": "x.sql"})
	if d := b["display"].(string); !strings.Contains(d, "pg_dump") || strings.Contains(d, "pw") || b["tool"].(map[string]any)["Name"] != "pg_dump" {
		t.Fatalf("backup: %v", b)
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/backup", map[string]any{}, "tok"); code != 400 {
		t.Fatalf("file required: %d", code)
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/restore", map[string]any{"File": "x.sql"}, "tok"); code != 400 {
		t.Fatalf("restoring a missing file must be refused: %d", code)
	}
	touchBackup(t, "x.sql")
	r := e.ok("POST", "/api/sessions/"+id+"/restore", map[string]any{"File": "x.sql"})
	if r["gate"].(map[string]any)["confirm"] != true {
		t.Fatalf("restore must show the gate: %v", r)
	}
	code, _ := e.call("POST", "/api/sessions/"+id+"/restore", map[string]any{"File": "x.sql", "Run": true}, "tok")
	if code != 409 {
		t.Fatalf("an unconfirmed restore must not start: %d", code)
	}
}

func TestBackupRefusedOnReadOnlyConnection(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newEnv(t, "")
	e.ok("PUT", "/api/connections", []map[string]any{{"Name": "c1", "Driver": "postgres", "Host": "h", "Database": "app", "Password": "pw", "ReadOnly": true}})
	id := e.open()
	touchBackup(t, "x.sql")
	for _, op := range []string{"restore", "backup"} {
		if code, _ := e.call("POST", "/api/sessions/"+id+"/"+op, map[string]any{"File": "x.sql"}, "tok"); code != 400 {
			t.Errorf("%s on a read-only connection: %d", op, code)
		}
	}
}

func TestToolPathsAreChecked(t *testing.T) {
	e := newEnv(t, "")
	conn := func(tools map[string]string) []map[string]any {
		return []map[string]any{{"Name": "c1", "Driver": "postgres", "Host": "h", "Database": "app", "Password": "pw", "Tools": tools}}
	}
	e.ok("PUT", "/api/connections", conn(map[string]string{"pg_dump": "/opt/pg16/bin/pg_dump-16"}))
	for _, bad := range []map[string]string{{"pg_dump": "/bin/sh"}, {"pg_dump": "pg_dump"}, {"sh": "/bin/sh"}} {
		if code, _ := e.call("PUT", "/api/connections", conn(bad), "tok"); code != 400 {
			t.Errorf("%v: %d, want 400", bad, code)
		}
	}
}

func TestRestoreIntoNewDatabase(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newEnv(t, "alert1")
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: &adminFake{e.fake}}, nil
	}
	bin := t.TempDir()
	tool := filepath.Join(bin, "pg_restore-16")
	os.WriteFile(tool, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	e.ok("PUT", "/api/connections", []map[string]any{{"Name": "c1", "Driver": "postgres", "Host": "h", "Database": "app", "Password": "pw", "SafeMode": "alert1", "Tools": map[string]string{"pg_restore": tool}}})
	id := e.open()
	body := map[string]any{"File": "x.dump", "Format": "custom", "NewDatabase": "fresh"}
	touchBackup(t, "x.dump")
	r := e.ok("POST", "/api/sessions/"+id+"/restore", body)
	if d := r["display"].(string); !strings.Contains(d, tool) { // the target database travels in the environment, not in the shown command
		t.Fatalf("display = %q", d)
	}
	if len(r["create"].([]any)) != 1 || r["gate"].(map[string]any)["confirm"] != true {
		t.Fatalf("review = %v", r)
	}
	body["Run"] = true
	if code, _ := e.call("POST", "/api/sessions/"+id+"/restore", body, "tok"); code != 409 || len(e.fake.applied) != 0 {
		t.Fatalf("an unconfirmed restore must not create anything: %d %v", code, e.fake.applied)
	}
	body["Confirmed"] = true
	run := e.ok("POST", "/api/sessions/"+id+"/restore", body)
	e.poll(id, run["job"].(string)) // the job still writes its log under XDG_DATA_HOME: let it end before TempDir is removed
	if len(e.fake.applied) != 1 || e.fake.applied[0][0].Text != "CREATE DATABASE fresh" {
		t.Fatalf("applied = %v", e.fake.applied)
	}
	if o := e.s.o.State.BackupOptions("c1"); o["restore.format"] != "custom" || o["backup.file"] != "" || o["restore.file"] != "" {
		t.Fatalf("remembered options = %v", o)
	}
}

// #690: a dump that has its own USE is refused at the review and at the run, before the new database is made.
func TestRestoreOfAFileThatChoosesItsDatabase(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "mysql"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	t.Setenv("PATH", bin)
	e := newEnv(t, "alert1")
	id := e.open()
	e.s.sessions[id].conn.Driver = "mysql"
	touchBackup(t, "x.sql")
	os.WriteFile(filepath.Join(config.DataDir(), "backups", "x.sql"), []byte("CREATE DATABASE `other`;\nUSE `other`;\n"), 0o600)
	for _, body := range []map[string]any{{"File": "x.sql"}, {"File": "x.sql", "NewDatabase": "fresh"}, {"File": "x.sql", "NewDatabase": "fresh", "Run": true, "Confirmed": true}} {
		code, r := e.call("POST", "/api/sessions/"+id+"/restore", body, "tok")
		if code != 400 || !strings.Contains(fmt.Sprint(r["error"]), "x.sql chooses its own database: it would write to other") || len(e.fake.applied) != 0 {
			t.Errorf("%v: %d %v, applied %v", body, code, r, e.fake.applied)
		}
	}
}

// MongoDB makes a database with its first document, so no statement goes before the restore.
func TestRestoreIntoNewMongoDatabase(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "mongorestore"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	t.Setenv("PATH", bin)
	e := newEnv(t, "alert1")
	id := e.open()
	e.s.sessions[id].conn.Driver = "mongodb"
	touchBackup(t, "x.archive")
	body := map[string]any{"File": "x.archive", "NewDatabase": "App"} // the fake server has app
	if code, r := e.call("POST", "/api/sessions/"+id+"/restore", body, "tok"); code != 400 || !strings.Contains(fmt.Sprint(r["error"]), "already there") {
		t.Fatalf("a taken name: %d %v", code, r)
	}
	body["NewDatabase"] = "fresh"
	r := e.ok("POST", "/api/sessions/"+id+"/restore", body)
	if d := r["display"].(string); !strings.Contains(d, "--nsTo=fresh.$coll$") || r["create"] != nil || r["gate"].(map[string]any)["confirm"] != true {
		t.Fatalf("review = %v", r)
	}
	body["Run"], body["Confirmed"] = true, true
	j := e.poll(id, e.ok("POST", "/api/sessions/"+id+"/restore", body)["job"].(string))
	if len(e.fake.applied) != 0 || !strings.Contains(fmt.Sprint(j["error"]), "the new database fresh may be there") {
		t.Fatalf("applied = %v, job = %v", e.fake.applied, j)
	}
}

// sqlBackupSess is the fake session of an engine whose server runs the backup (db.SQLBackup).
type sqlBackupSess struct{ *fakeSess }

func (sqlBackupSess) BackupLocationHint() string { return "nodelocal://1/dir" }
func (sqlBackupSess) PlanBackup(d, loc string) ([]db.Statement, error) {
	return []db.Statement{{Text: "BACKUP DATABASE " + d + " INTO '" + loc + "'"}}, nil
}
func (sqlBackupSess) PlanRestore(d, loc, into string) ([]db.Statement, error) {
	return []db.Statement{{Text: "RESTORE DATABASE " + d + " FROM LATEST IN '" + loc + "' AS " + into}}, nil
}

func TestSQLBackupRunsOnTheServer(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newEnv(t, "alert1")
	e.s.o.Connect = func(ctx context.Context, c config.Connection) (*ui.Opened, error) {
		return &ui.Opened{Sess: sqlBackupSess{e.fake}, Password: c.Password}, nil
	}
	id := e.open()
	if o := e.ok("GET", "/api/sessions/"+id+"/backup/options", nil); o["server"].(map[string]any)["hint"] != "nodelocal://1/dir" {
		t.Fatalf("options must say where a location goes: %v", o)
	}
	// a location is not a local file: it is not confined to the backups folder
	rev := e.ok("POST", "/api/sessions/"+id+"/backup", map[string]any{"File": "nodelocal://1/b"})
	if rev["display"] != "BACKUP DATABASE app INTO 'nodelocal://1/b';" || rev["server"] != true {
		t.Fatalf("review %v", rev)
	}
	if code, _ := e.call("POST", "/api/sessions/"+id+"/restore", map[string]any{"File": "nodelocal://1/b", "NewDatabase": "copy", "Run": true}, "tok"); code != 409 {
		t.Fatalf("an unconfirmed restore must be gated: %d", code)
	}
	run := e.ok("POST", "/api/sessions/"+id+"/restore", map[string]any{"File": "nodelocal://1/b", "NewDatabase": "copy", "Run": true, "Confirmed": true})
	jid := run["job"].(string)
	for range 100 {
		if j := e.ok("GET", "/api/sessions/"+id+"/jobs/"+jid, nil); j["done"] == true {
			if j["error"] != "" && j["error"] != nil {
				t.Fatalf("job %v", j)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.Contains(e.fake.execs, "RESTORE DATABASE app FROM LATEST IN 'nodelocal://1/b' AS copy") {
		t.Fatalf("not run: %v", e.fake.execs)
	}
}

func TestBackupThroughATunnelIsRefused(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no tool either: the reason that cannot be fixed by installing one is given
	e := newEnv(t, "")
	id := e.open()
	e.s.sessions[id].conn.SSH = &config.SSH{Host: "bastion"}
	touchBackup(t, "x.sql")
	for _, what := range []string{"backup", "restore"} {
		code, r := e.call("POST", "/api/sessions/"+id+"/"+what, map[string]any{"File": "x.sql"}, "tok")
		if msg, _ := r["error"].(string); code != 400 || !strings.Contains(msg, "SSH tunnel") {
			t.Fatalf("%s: %d %v", what, code, r)
		}
	}
}

// Fails under -race when the connection is copied without the session's lock.
func TestColorWhileABackupIsPlanned(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newEnv(t, "")
	id := e.open()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			e.call("POST", "/api/sessions/"+id+"/color", map[string]any{"color": "#112233"}, "tok")
		}
	}()
	for range 20 {
		e.call("POST", "/api/sessions/"+id+"/backup", map[string]any{"File": "x.sql"}, "tok")
	}
	<-done
}

// #896: a restore that prints more than is kept, in the browser as in the terminal: done, with its first and its last lines.
func TestRestoreWithALotOfOutput(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "psql"), []byte("#!/bin/sh\nseq 1 20000\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := newEnv(t, "")
	id := e.open()
	touchBackup(t, "x.sql")
	run := e.ok("POST", "/api/sessions/"+id+"/restore", map[string]any{"File": "x.sql", "Run": true, "Confirmed": true})
	var lines []string
	es := events(t, e.raw("GET", "/api/sessions/"+id+"/jobs/"+run["job"].(string)+"/events", nil, nil).Body)
	for _, ev := range es {
		if ev.Name == "line" {
			lines = append(lines, ev.Data["line"].(string))
		}
	}
	if last := es[len(es)-1]; last.Name != "done" || last.Data["error"] != "" {
		t.Fatalf("ended with %+v", last)
	}
	if len(lines) != 5001 || lines[3999] != "4000" || lines[4000] != "… 15000 lines left out …" || lines[4001] != "19001" || lines[5000] != "20000" {
		t.Fatalf("%d lines", len(lines))
	}
}
