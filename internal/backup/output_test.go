//go:build !windows

package backup

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #896: the exit code decides whether a run worked, whatever the tool printed and whatever it left behind.
func TestRunGoesByTheExitCode(t *testing.T) {
	const much = `yes 'CREATE TABLE some_table_of_the_dump' | head -n 1300000; yes 'NOTICE: again' | head -n 3600000 >&2; `
	for _, c := range []struct {
		name, script string
		ok           bool
	}{
		{"100 MB, code 0", much + "echo last; exit 0", true},
		{"100 MB, code 1", much + "echo last; exit 1", false},
		{"a child keeps the output open, code 0", "sleep 20 & echo last; exit 0", true},
		{"a child keeps the output open, code 3", "sleep 20 & echo last; exit 3", false},
	} {
		var out Output
		start := time.Now()
		err := Run(context.Background(), commandSh(c.script), out.Add)
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), "exit status") {
			t.Errorf("%s: %v", c.name, err)
		}
		l := out.Lines()
		if l[len(l)-1] != "last" || len(l) > KeepFirst+KeepLast+1 {
			t.Errorf("%s: %d lines kept, the last is %q", c.name, len(l), l[len(l)-1])
		}
		if strings.HasPrefix(c.script, "sleep") && time.Since(start) > 10*time.Second {
			t.Errorf("%s: waited for the child, %v", c.name, time.Since(start))
		}
	}
}

// A cancel that comes when the tool has already ended with code 0 does not make a complete restore a stopped one.
func TestRunDoneBeforeTheCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := commandSh("sleep 20 & echo last; exit 0")
	if err := Ended(ctx, cmd, true, Run(ctx, cmd, func(string) { time.AfterFunc(700*time.Millisecond, cancel) })); err != nil {
		t.Fatal(err)
	}
}

// A line of megabytes must not hide the lines after it: mongorestore says in the last one what did not go in.
func TestRunReadsPastALongLine(t *testing.T) {
	cmd := attach(commandSh(`head -c 3000000 /dev/zero | tr '\0' x; echo; echo '1	3 document(s) restored successfully. 2 document(s) failed to restore.'`), &job{read: mongoCounts})
	var out Output
	if err := Run(context.Background(), cmd, out.Add); !errors.Is(err, ErrPartly) {
		t.Fatalf("got %v", err)
	}
	if l := out.Lines(); len(l) != 2 || len(l[0]) > maxLine+10 || !strings.HasSuffix(l[0], "x…") {
		t.Fatalf("%d lines, the first of %d bytes", len(l), len(l[0]))
	}
}

func TestDumpOfManyMegabytesIsWhole(t *testing.T) {
	file := filepath.Join(t.TempDir(), "b.sql.gz")
	if err := Run(context.Background(), dump(commandSh("yes 'INSERT INTO t VALUES (1)' | head -c 50000000; yes warning | head -c 5000000 >&2"), file, true, true, nil), new(Output).Add); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, zr); n != 50000000 || err != nil {
		t.Fatalf("%d bytes, %v", n, err)
	}
}

func TestOutputKeepsTheFirstAndTheLastLines(t *testing.T) {
	var o Output
	add := func(from, to int) {
		for i := from; i < to; i++ {
			o.Add(fmt.Sprint(i))
		}
	}
	add(0, KeepFirst+KeepLast)
	if l := o.Lines(); len(l) != KeepFirst+KeepLast || l[KeepFirst] != fmt.Sprint(KeepFirst) {
		t.Fatalf("%d lines", len(l))
	}
	add(KeepFirst+KeepLast, KeepFirst+KeepLast+7)
	l := o.Lines()
	if len(l) != KeepFirst+KeepLast+1 || l[KeepFirst-1] != fmt.Sprint(KeepFirst-1) || l[KeepFirst] != "… 7 lines left out …" || l[KeepFirst+1] != fmt.Sprint(KeepFirst+7) || l[len(l)-1] != fmt.Sprint(KeepFirst+KeepLast+6) {
		t.Fatalf("%d lines: %q", len(l), l[KeepFirst-1:KeepFirst+3])
	}
	var got []string
	eachLine(strings.NewReader("a\r\n\nb\nend"), func(s string) { got = append(got, s) })
	if strings.Join(got, "|") != "a||b|end" {
		t.Fatalf("%q", got)
	}
}
