package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/db"
)

func sized(t *testing.T, res *db.Result) (out struct {
	Rows      [][]any
	Truncated bool
	Notice    string
}, size int) {
	t.Helper()
	b, err := json.Marshal(answer(res, "", "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out, len(b)
}

func TestAnswersHaveALimitedSize(t *testing.T) {
	cols := func(n int) []db.ResultColumn { return make([]db.ResultColumn, n) }
	mb := strings.Repeat("é", 1<<19)
	res := &db.Result{HasRows: true, Columns: cols(2)}
	for i := range 300 {
		res.Rows = append(res.Rows, []any{int64(i), mb})
	}
	got, size := sized(t, res)
	if size > maxAnswer+4096 || len(got.Rows) < 10 || !got.Truncated {
		t.Errorf("%d bytes, %d rows, truncated %v", size, len(got.Rows), got.Truncated)
	}
	if want := fmt.Sprintf("only %d of the 300 rows read are here", len(got.Rows)); !strings.HasPrefix(got.Notice, want) || !strings.Contains(got.Notice, "long values are cut") {
		t.Errorf("notice %q, want %q", got.Notice, want)
	}
	if v := got.Rows[3][1].(string); !strings.HasSuffix(v, "… [cut: 1048576 bytes in all]") || len(v) > maxValue+100 || !utf8.ValidString(v) || got.Rows[3][0] != 3.0 {
		t.Errorf("value of %d bytes ends in %q", len(v), v[len(v)-40:])
	}

	// one row that is too large for itself still comes
	wide := make([]any, 300)
	for i := range wide {
		wide[i] = mb
	}
	wide[0], wide[1] = int64(7), nil
	if got, size = sized(t, &db.Result{HasRows: true, Columns: cols(300), Rows: [][]any{wide, wide}}); size > 2*maxAnswer || len(got.Rows) != 1 || got.Rows[0][0] != 7.0 || got.Rows[0][1] != nil {
		t.Errorf("wide row: %d bytes, %d rows", size, len(got.Rows))
	}

	for _, c := range []struct {
		v    any
		want string
	}{
		{make([]byte, 1<<20), "0… [cut: 1048576 bytes in all]"},
		{map[string]any{"a": mb}, " bytes of JSON in all]"},
	} {
		if got, size = sized(t, &db.Result{HasRows: true, Columns: cols(1), Rows: [][]any{{c.v}}}); size > maxValue+1024 || !strings.HasSuffix(got.Rows[0][0].(string), c.want) ||
			!got.Truncated || !strings.HasPrefix(got.Notice, "one long value is cut") {
			t.Errorf("%T: %d bytes, truncated %v, notice %q", c.v, size, got.Truncated, got.Notice)
		}
	}

	// what fits is as it was
	small := [][]any{{int64(1), strings.Repeat("x", maxValue), []byte("ab"), math.NaN(), []any{math.Inf(1)}, nil}}
	a := answer(&db.Result{HasRows: true, Columns: cols(6), Rows: small}, "", "postgres").(map[string]any)
	b1, _ := json.Marshal(a["rows"])
	b2, _ := json.Marshal(jsonRows(small))
	if string(b1) != string(b2) || a["truncated"] != false || a["notice"] != nil {
		t.Errorf("%.200s\n%.200s\n%v %v", b1, b2, a["truncated"], a["notice"])
	}
	if a := answer(&db.Result{Message: mb}, "rolled back", "postgres").(map[string]any); len(a["message"].(string)) > maxValue+100 || a["truncated"] != true || a["notice"] != "rolled back; the message is cut and says its full length" {
		t.Errorf("message of %d bytes, %v %v", len(a["message"].(string)), a["truncated"], a["notice"])
	}
}

// engine#1089: the encoder put U+FFFD in the place of a byte that is not UTF-8.
func TestAnswersKeepBytes(t *testing.T) {
	long := strings.Repeat("a", maxValue) + "\xff"
	got, _ := sized(t, &db.Result{HasRows: true, Columns: make([]db.ResultColumn, 4), Rows: [][]any{{"a\xffb", "é", []any{"\xfe"}, long}}})
	r := got.Rows[0]
	if r[0] != `\x61ff62` || r[1] != "é" || fmt.Sprint(r[2]) != `[\xfe]` || !strings.HasPrefix(r[3].(string), `\x6161`) || !strings.HasSuffix(r[3].(string), fmt.Sprintf("… [cut: %d bytes in all]", len(long))) {
		t.Errorf("%.300q", fmt.Sprint(r))
	}
}

// quoteSess is a server whose error quotes the value, as a failed cast does.
type quoteSess struct{ *fakeSess }

func (q quoteSess) Pin(context.Context) (db.Session, error) { return q, nil }
func (q quoteSess) Exec(_ context.Context, stmt string, _ int) (*db.Result, error) {
	if strings.Contains(stmt, "::int") {
		return nil, errors.New("invalid input for 'secret " + strings.Repeat("é", maxValue) + "': \"" + strings.Repeat("x", 2*maxValue) + "\"")
	}
	return &db.Result{}, nil
}

func TestErrorsHaveALimitedSize(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := board.Save(board.Board{Name: "b", Connection: "c", Panels: []board.Panel{{Title: "p", Kind: "table", Query: "SELECT body::int FROM d"}}}); err != nil {
		t.Fatal(err)
	}
	s := New(config.Config{}, []config.Connection{{Name: "c", Driver: "fake"}})
	s.connect = func(context.Context, config.Connection) (db.Session, func(), error) {
		return quoteSess{&fakeSess{}}, func() {}, nil
	}
	s.Boards = true
	call(t, s, nil, "open_connection", map[string]any{"connection": "c"})
	out, bad := call(t, s, nil, "execute_read_query", map[string]any{"connection": "c", "sql": "SELECT body::int FROM d -- " + strings.Repeat("y", maxValue)})
	if !bad || len(out) > maxValue+100 || !strings.HasPrefix(out, "invalid input for") || !strings.HasSuffix(out, " bytes in all]") || !utf8.ValidString(out) {
		t.Errorf("error of %d bytes: %.40s … %s", len(out), out, out[max(len(out)-40, 0):])
	}
	e := s.Log()[1]
	if len(e.SQL) > maxLogged+100 || len(e.Err) > maxLogged+100 || !strings.HasPrefix(e.SQL, "SELECT body::int") || !strings.Contains(e.SQL, "bytes in all]") || strings.Contains(e.Err, "secret") {
		t.Errorf("logged %d and %d bytes: %.80s", len(e.SQL), len(e.Err), e.Err)
	}
	if out, bad := call(t, s, nil, "run_board", map[string]any{"name": "b"}); bad || len(out) > maxValue+1024 || !strings.Contains(out, " bytes in all]") {
		t.Errorf("board of %d bytes", len(out))
	}

	base := errors.New(strings.Repeat("z", maxValue+1))
	if short := sizedError(fmt.Errorf("q: %w", base), maxValue); !errors.Is(short, base) || len(short.Error()) > maxValue+100 {
		t.Error("the error lost its kind or its limit")
	}
	if sizedError(nil, 1) != nil {
		t.Error("no error became one")
	}
}
