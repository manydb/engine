package backup

import (
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// KeepFirst and KeepLast are how many lines of a run an Output keeps, and maxLine how much of one line.
const (
	KeepFirst = 4000
	KeepLast  = 1000
	maxLine   = 4 << 10
)

// Output is what a run printed, for both UIs: the first and the last lines, with a line between them that says how many were
// left out. Add never waits for whoever shows it, so a slow screen cannot hold up the tool. The zero value is ready.
type Output struct {
	mu    sync.Mutex
	first []string
	last  []string // a ring once it is full: next is the oldest line
	next  int
	n     int
}

func (o *Output) Add(line string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.n++
	switch {
	case len(o.first) < KeepFirst:
		o.first = append(o.first, line)
	case len(o.last) < KeepLast:
		o.last = append(o.last, line)
	default:
		o.last[o.next] = line
		o.next = (o.next + 1) % KeepLast
	}
}

// Count is the number of lines added so far.
func (o *Output) Count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n
}

// Lines is a copy of what is kept.
func (o *Output) Lines() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := append(make([]string, 0, len(o.first)+len(o.last)+1), o.first...)
	if left := o.n - len(o.first) - len(o.last); left > 0 {
		out = append(out, "… "+strconv.Itoa(left)+" lines left out …")
	}
	return append(append(out, o.last[o.next:]...), o.last[:o.next]...)
}

// eachLine sends every line of r to out, a very long one cut.
func eachLine(r io.Reader, out func(string)) {
	b := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	started, cut := false, false
	for {
		part, err := b.ReadSlice('\n')
		if len(part) > 0 {
			started = true
			room := maxLine + 2 - len(line) // the line end is no part of it
			line, cut = append(line, part[:min(room, len(part))]...), cut || len(part) > room
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if started {
			s := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
			if cut {
				s += "…"
			}
			out(s)
		}
		if err != nil {
			return
		}
		line, started, cut = line[:0], false, false
	}
}

// drain reads r to its end in the background. The function it returns waits for that end after the tool has exited. What the
// tool wrote is in the pipe by then; a child it left behind may hold the pipe open for good, so a second without a byte is
// the end too, and so are ten seconds of a child that goes on writing.
func drain(r *os.File, out func(string)) (wait func()) {
	var got atomic.Int64
	end := make(chan struct{})
	go func() {
		defer close(end)
		eachLine(readerFunc(func(p []byte) (int, error) {
			n, err := r.Read(p)
			got.Add(int64(n))
			return n, err
		}), out)
	}()
	return func() {
		defer func() { r.Close(); <-end }()
		for i, last := 0, got.Load(); i < 10; i++ {
			select {
			case <-end:
				return
			case <-time.After(time.Second):
			}
			n := got.Load()
			if n == last {
				return
			}
			last = n
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
