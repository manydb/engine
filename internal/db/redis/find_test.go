package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/db"
)

func TestFindPattern(t *testing.T) {
	for text, want := range map[string]string{
		"User:1":     `*[uU][sS][eE][rR]:1*`,
		"^user:":     `[uU][sS][eE][rR]:*`,
		":7$":        `*:7`,
		"^a$":        `[aA]`,
		"x[1]?":      `*[xX]\[1\]\?*`, // not a pattern without a *
		`1\2`:        `*1\\2*`,
		"é":          "*\xc3[\xa9\x89]*",
		"ı1":         "*ı1*", // its upper case is shorter: as typed
		"a-b c'\"":   `*[aA]-[bB] [cC]'"*`,
		`"\xff\x01"`: "*\xff\x01*", // a binary name as the sidebar shows it
		"":           "*",
		"^":          "*",
		"user:*:n?":  `[uU][sS][eE][rR]:*:[nN]?`,
		"^u1**2$":    `[uU]1*2`,
		`\*x*`:       `\*[xX]*`,
		`\**`:        `\**`,
		"[a-c]1*":    `[a-c]1*`,
		"[1*":        `\[1*`,
		`[\]x]*`:     `[\]x]*`,
	} {
		if got, _, err := findPattern(text); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", text, got, err, want)
		}
	}
	if _, _, err := findPattern("*a*b*c*d*e*"); err == nil {
		t.Error("a pattern with many * can hold up a server")
	}
	for text, name := range map[string]string{"é": "caf\u00c9", "^ab": "ABc", "bc$": "aBC", "x[1]": "X[1]:y"} {
		if _, ok, _ := findPattern(text); !ok(name) || ok("other") {
			t.Errorf("%q and %q", text, name)
		}
	}
	if _, ok, _ := findPattern("éa"); ok("\u00c9") {
		t.Error("only part of the text is there")
	}
}

func bulk(ss ...string) string {
	out := fmt.Sprintf("*%d\r\n", len(ss))
	for _, s := range ss {
		out += fmt.Sprintf("$%d\r\n%s\r\n", len(s), s)
	}
	return out
}

// findServer has page after page of keys with an a in the name, without an end.
func findServer(t *testing.T, scan func(n int32) string) (*session, *atomic.Int32) {
	var scans atomic.Int32
	s, err := driver{}.Open(context.Background(), fakeServer(t, func(cmd string) string {
		switch cmd {
		case "SCAN":
			return scan(scans.Add(1))
		case "KEYS":
			t.Error("KEYS holds up the whole server")
		case "TYPE":
			return "+string\r\n"
		case "PTTL":
			return ":-1\r\n"
		}
		return okReply(cmd)
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.(*session), &scans
}

// The caller's time can run out while the keys that were found are described (a slow server, a busy machine): what was
// described by then is the answer, and it says that it is not everything.
func TestFindObjectsAnswersWhenDescribingRunsOutOfTime(t *testing.T) {
	var scans atomic.Int32
	c, err := driver{}.Open(context.Background(), fakeServer(t, func(cmd string) string {
		switch cmd {
		case "SCAN":
			return "*2\r\n$1\r\n7\r\n" + bulk(fmt.Sprintf("a%d", scans.Add(1)))
		case "TYPE":
			time.Sleep(2 * time.Millisecond) // a few hundred keys take longer than the caller has left
			return "+string\r\n"
		case "PTTL":
			return ":-1\r\n"
		}
		return okReply(cmd)
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	old := findTime
	findTime = time.Hour
	defer func() { findTime = old }()
	short, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	f, err := c.(*session).FindObjects(short, "a", 1<<30)
	if err != nil || !f.Partial {
		t.Fatalf("partial %v, %d objects, %d scans: %v", f.Partial, len(f.Objects), scans.Load(), err)
	}
}

func TestFindObjectsStops(t *testing.T) {
	ctx := context.Background()
	s, scans := findServer(t, func(n int32) string {
		return "*2\r\n$1\r\n7\r\n" + bulk(fmt.Sprintf("a%d", n), "a1", "b") // a1 comes again, b does not match
	})
	f, err := s.FindObjects(ctx, "a", 5) // the whole name a exists, too
	if err != nil || len(f.Objects) != 5 || !f.More || f.Partial || f.Objects[0].Name != "a" || slices.ContainsFunc(f.Objects, func(o db.Object) bool { return o.Name == "b" }) {
		t.Errorf("%+v %v", f, err)
	}
	old := findTime
	findTime = 20 * time.Millisecond
	defer func() { findTime = old }()
	if f, err = s.FindObjects(ctx, "a", 1<<30); err != nil || f.More || !f.Partial || len(f.Objects) == 0 {
		t.Errorf("out of time: %d objects, more %v, partial %v, %v", len(f.Objects), f.More, f.Partial, err)
	}
	findTime = time.Hour
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if f, err = s.FindObjects(short, "a", 1<<30); err != nil || !f.Partial {
		t.Errorf("the caller's deadline: partial %v, %v", f.Partial, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(30*time.Millisecond, cancel)
	if _, err = s.FindObjects(cctx, "a", 1<<30); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	n := scans.Load()
	time.Sleep(30 * time.Millisecond)
	if scans.Load() > n+1 {
		t.Error("the search goes on after the cancel")
	}
}

func TestObjectsOfALimitedUser(t *testing.T) {
	s, err := driver{}.Open(context.Background(), fakeServer(t, func(cmd string) string {
		switch cmd {
		case "SCAN":
			return "*2\r\n$1\r\n0\r\n" + bulk("theirs")
		case "TYPE", "PTTL":
			return "-NOPERM No permissions to access a key\r\n"
		}
		return okReply(cmd)
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	objs, err := s.Objects(context.Background(), "")
	if err != nil || len(objs) != 1 || objs[0].Detail != "no access" {
		t.Errorf("%v %v", objs, err)
	}
}

// Against a real server: the filter finds what the list leaves out, whatever is in the name.
func TestFindObjectsIntegration(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	base := tmpKey(t, s, "Find")
	names := []string{base + ":x[1]*?", base + ":\\b", base + ":Ärger 😀", base + ":it's \"q\"", base + ":\xff\x00", base + ":1"}
	for _, n := range names {
		if err := s.c().Set(ctx, n, "v", 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	defer s.c().Del(ctx, names...)
	low := strings.ToLower(base)
	for text, want := range map[string][]string{
		low:                names,
		"^" + low + ":x[":  names[:1],
		low + ":\\b":       names[1:2],
		low + ":äRGER":     names[2:3],
		low + ":IT'S \"":   names[3:4],
		quoteArg(names[4]): names[4:5],
		low + ":1$":        names[5:],
		low + ":?":         nil, // a ? alone is only a ?
		low + ":*?":        names,
		low + ":[0-9]*":    names[5:],
		low + ":*\\*?":     names[:1],
	} {
		f, err := s.FindObjects(ctx, text, 100)
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		var got, exp []string
		for _, o := range f.Objects {
			got = append(got, o.Name)
		}
		for _, n := range want {
			exp = append(exp, keyName(n))
		}
		slices.Sort(got)
		slices.Sort(exp)
		if !slices.Equal(got, exp) {
			t.Errorf("%q: %q, want %q", text, got, exp)
		}
	}
	if n, err := s.ObjectTotal(ctx); err != nil || n < int64(len(names)) {
		t.Errorf("total %d %v", n, err)
	}
}
