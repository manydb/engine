package guard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strings"
)

// A page of the audit log viewers and of the web API ends at whichever comes first.
const (
	PageSize = 2000    // entries (the web app asks for the same number)
	PageText = 1 << 20 // bytes of statements and errors: an import logs entries of many KB, and drawing them takes the time
)

var (
	// ErrMoved says that the log is no longer the file that Query.Before was read from.
	ErrMoved = errors.New("the audit log was rotated or replaced since it was opened: open it again")
	// ErrBefore says that Query.Before is not a value that ReadPage returned.
	ErrBefore = errors.New("not a place in the audit log")
)

const (
	readBlock = 64 << 10 // the log is read from its end in blocks of this size
	markBytes = 256      // how much of a line identifies it; an entry starts with its time in nanoseconds
)

// Query picks entries of the log. The zero value is all of them.
type Query struct {
	Connection string // only this connection's; "" = all
	Filter     string // a case-insensitive substring of the connection, statement, user or error; "" = all
	Limit      int    // the newest that match; <= 0 = all
	Text       int    // at most this many bytes of statements and errors, but always one entry; <= 0 = any size
	Before     string // the older value of the page before this one; "" = from the end of the log
}

// ReadPage returns the newest entries of the log that match q, oldest first, and what to pass as Before for the
// entries older than those ("" when the start of the log was reached; older entries need not match q). The file is
// read from its end and only as far as the page needs. Lines that are not entries, such as a last line that is
// still being written, are skipped.
func ReadPage(path string, q Query) (es []Entry, older string, err error) {
	if path == "" {
		path = DefaultPath()
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		if q.Before != "" {
			return nil, "", ErrMoved
		}
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	return readPage(f, st.Size(), q)
}

// readPage is ReadPage on the first end bytes of f: what is appended to the log meanwhile is not part of the page.
func readPage(f io.ReaderAt, end int64, q Query) (es []Entry, older string, err error) {
	if q.Before != "" {
		if end, err = findMark(f, q.Before, end); err != nil {
			return nil, "", err
		}
	}
	filter := strings.ToLower(q.Filter)
	text, first := 0, "" // first: the place of the oldest entry in es
	err = linesBackwards(f, end, func(line []byte, at int64) bool {
		var e Entry
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &e) != nil || e.Time.IsZero() {
			return true
		}
		if q.Connection != "" && e.Connection != q.Connection {
			return true
		}
		if filter != "" && !strings.Contains(strings.ToLower(e.Connection+"\n"+e.Statement+"\n"+e.User+"\n"+e.Error), filter) {
			return true
		}
		text += len(e.Statement) + len(e.Error)
		if q.Text > 0 && text > q.Text && len(es) > 0 { // this one starts the next page
			older = first
			return false
		}
		es = append(es, e)
		full := q.Limit > 0 && len(es) == q.Limit
		if at > 0 && (full || q.Text > 0) {
			first = mark(line, at)
		}
		if full {
			older = first
		}
		return !full
	})
	if err != nil {
		return nil, "", err
	}
	slices.Reverse(es)
	return es, older, nil
}

// linesBackwards calls fn with every line of f before the offset end, the last one first, and with the offset the
// line starts at, until fn returns false. A line is only valid during the call.
func linesBackwards(f io.ReaderAt, end int64, fn func(line []byte, at int64) bool) error {
	var buf []byte
	block, rest := int64(readBlock), 0 // rest: the length of the unfinished line at the start of buf
	for pos := end; pos > 0; {
		n := int(min(block, pos))
		if len(buf) < n+rest {
			buf = append(make([]byte, 0, n+rest), buf[:rest]...)[:n+rest]
		}
		copy(buf[n:], buf[:rest])
		pos -= int64(n)
		if _, err := io.ReadFull(io.NewSectionReader(f, pos, int64(n)), buf[:n]); err != nil {
			return err
		}
		chunk := buf[:n+rest]
		for {
			i := bytes.LastIndexByte(chunk[:min(n, len(chunk))], '\n') // the unfinished line has none
			if i < 0 {
				break
			}
			if !fn(chunk[i+1:], pos+int64(i)+1) {
				return nil
			}
			chunk = chunk[:i]
		}
		if rest = len(chunk); rest > n {
			block *= 2 // a line much longer than a block is not copied again for each of its blocks
		} else {
			block = readBlock
		}
	}
	if end > 0 {
		fn(buf[:rest], 0)
	}
	return nil
}

// mark names the line at an offset, so that a later read can tell whether the file still has it there.
func mark(line []byte, at int64) string {
	return fmt.Sprintf("%d-%08x", at, crc32.ChecksumIEEE(line[:min(len(line), markBytes)]))
}

// findMark returns the offset of the line that m names in a file of the given size.
func findMark(f io.ReaderAt, m string, size int64) (int64, error) {
	var at int64
	var sum uint32
	if _, err := fmt.Sscanf(m, "%d-%08x", &at, &sum); err != nil || at <= 0 {
		return 0, ErrBefore
	}
	if at >= size {
		return 0, ErrMoved
	}
	b := make([]byte, min(markBytes, size-at))
	if _, err := io.ReadFull(io.NewSectionReader(f, at, int64(len(b))), b); err != nil {
		return 0, err
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	if mark(line, at) != m {
		return 0, ErrMoved
	}
	return at, nil
}
