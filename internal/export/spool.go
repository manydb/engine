package export

import (
	"bufio"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"manydb/internal/db"
)

func init() {
	gob.Register(time.Time{}) // the document stores have them in UTC, which gob keeps
	gob.Register(json.Number(""))
}

// spool keeps the rows of a document store in a temporary file until all are read: any document can bring a field that
// none before it had, and a file with columns names them before its first row.
type spool struct {
	f    *os.File
	buf  *bufio.Writer
	enc  *gob.Encoder
	cols []db.ResultColumn // of every batch so far, in the order they came
	at   map[string]int
}

// spooled is one row: the values that are not NULL and the columns they are in.
type spooled struct {
	At   []int
	Vals []any
}

// newSpool makes its file next to w, where the export needs the room anyway, or in the temporary folder.
func newSpool(w io.Writer) (*spool, error) {
	dir := ""
	if f, ok := w.(*os.File); ok {
		dir = filepath.Dir(f.Name())
	}
	f, err := os.CreateTemp(dir, ".manydb-*")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name()) // so that nothing stays behind if the program is killed; Windows refuses, and close does it
	buf := bufio.NewWriterSize(f, 64<<10)
	return &spool{f: f, buf: buf, enc: gob.NewEncoder(buf), at: map[string]int{}}, nil
}

func (s *spool) close() {
	s.f.Close()
	os.Remove(s.f.Name())
}

func (s *spool) add(res *db.Result) error {
	at := make([]int, len(res.Columns))
	for i, c := range res.Columns {
		k, ok := s.at[c.Name]
		if !ok {
			k = len(s.cols)
			s.at[c.Name], s.cols = k, append(s.cols, c)
		}
		at[i] = k
	}
	rows := make([]spooled, len(res.Rows))
	for k, r := range res.Rows {
		for i, v := range r {
			if v != nil && i < len(at) {
				rows[k].At, rows[k].Vals = append(rows[k].At, at[i]), append(rows[k].Vals, v)
			}
		}
	}
	return s.enc.Encode(rows)
}

// reader reads the file from its start, once all is written.
func (s *spool) reader() (*gob.Decoder, error) {
	if err := s.buf.Flush(); err != nil {
		return nil, err
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return gob.NewDecoder(bufio.NewReaderSize(s.f, 64<<10)), nil
}

// replay hands out the rows with the columns of all of them.
func (s *spool) replay(ctx context.Context, each func(*db.Result) error) error {
	dec, err := s.reader()
	if err != nil {
		return err
	}
	for first := true; ; first = false {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows []spooled
		if err := dec.Decode(&rows); errors.Is(err, io.EOF) && !first {
			return nil
		} else if err != nil {
			return err
		}
		res := &db.Result{Columns: s.cols, Rows: make([][]any, len(rows)), HasRows: true}
		for k, r := range rows {
			res.Rows[k] = make([]any, len(s.cols))
			for i, at := range r.At {
				res.Rows[k][at] = r.Vals[i]
			}
		}
		if err := each(res); err != nil {
			return err
		}
	}
}
