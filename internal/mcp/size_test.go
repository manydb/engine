package mcp

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"manydb/internal/db"
)

func sized(t *testing.T, res *db.Result) (out struct {
	Rows      [][]any
	Truncated bool
	Notice    string
}, size int) {
	t.Helper()
	b, err := json.Marshal(answer(res, ""))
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
	a := answer(&db.Result{HasRows: true, Columns: cols(6), Rows: small}, "").(map[string]any)
	b1, _ := json.Marshal(a["rows"])
	b2, _ := json.Marshal(jsonRows(small))
	if string(b1) != string(b2) || a["truncated"] != false || a["notice"] != nil {
		t.Errorf("%.200s\n%.200s\n%v %v", b1, b2, a["truncated"], a["notice"])
	}
	if a := answer(&db.Result{Message: mb}, "rolled back").(map[string]any); len(a["message"].(string)) > maxValue+100 || a["truncated"] != true || a["notice"] != "rolled back" {
		t.Errorf("message of %d bytes, %v %v", len(a["message"].(string)), a["truncated"], a["notice"])
	}
}
