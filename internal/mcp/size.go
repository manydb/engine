package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"manydb/internal/db"
	"manydb/internal/store"
)

// An answer has to fit in what a client can take and an agent can read. The audit log has the same two limits.
const (
	maxValue  = 64 << 10 // bytes shown of one value
	maxAnswer = 1 << 20  // bytes of the rows of one answer, all panels of a board together
	maxLogged = 2 << 10  // bytes of a statement and of an error in the activity log, which an open view reads again every 3 seconds
)

// sizedText is s within limit bytes, with its full length when it is cut.
func sizedText(s string, limit int) string {
	v, _ := sizedValue(s, limit)
	return v.(string)
}

// sizedError is err with a text of at most limit bytes: a server can quote a whole value in one.
func sizedError(err error, limit int) error {
	if err == nil || len(err.Error()) <= limit {
		return err
	}
	return shortError{sizedText(err.Error(), limit), err}
}

type shortError struct {
	text string
	error
}

func (e shortError) Error() string { return e.text }
func (e shortError) Unwrap() error { return e.error }

// sizedRows is jsonRows within the limits: a long value is cut and says its length, and the rows stop when room bytes
// are full. The first row always comes, with shorter values when it has to. notice says what was cut ("" = nothing), and how
// to read it in dialect.
func sizedRows(res *db.Result, room int, dialect string) (rows []any, notice string) {
	how := adviceFor(dialect)
	rows = []any{}
	left, cut := room, 0
	for i, r := range res.Rows {
		b, n, err := sizedRow(r, maxValue)
		if err == nil && i == 0 && len(b) > left {
			b, n, err = sizedRow(r, max(room/len(r), 100))
		}
		if err != nil { // the same error again when the whole answer is made
			return append(rows, jsonRows(res.Rows[i : i+1])[0]), ""
		}
		if i > 0 && len(b) > left {
			notice = fmt.Sprintf("only %d of the %d rows read are here, because an answer holds about %d KB of rows", i, len(res.Rows), room>>10)
			if how.rows != "" {
				notice += ": ask for the others " + how.rows
			}
			break
		}
		rows, left, cut = append(rows, b), left-len(b)-1, cut+n
	}
	if cut > 0 {
		s, one := fmt.Sprintf("%d long values are cut, each says its full length", cut), "one"
		if cut == 1 {
			s, one = "one long value is cut and says its full length", "it"
		}
		if how.value != "" {
			s += ": read " + one + " in parts " + how.value
		}
		notice = joinNotice(notice, s)
	}
	return rows, notice
}

func joinNotice(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}

func sizedRow(r []any, limit int) (_ json.RawMessage, cut int, err error) {
	out := make([]any, len(r))
	for i, v := range r {
		short, isCut := sizedValue(v, limit)
		if out[i] = short; isCut {
			cut++
		}
	}
	b, err := json.Marshal(out)
	return b, cut, err
}

// sizedValue is jsonValue, with a value of more than limit bytes cut to a text that ends in its full length.
func sizedValue(v any, limit int) (_ any, cut bool) {
	full, unit := 0, "bytes"
	v = db.Unicode(v)
	switch x := v.(type) {
	case string:
		if len(x) <= limit {
			return x, false
		}
		full, v = len(x), x
	case []byte: // two digits for each byte
		if len(x) <= limit/2 {
			return jsonValue(x), false
		}
		full, v = len(x), db.FormatValue(x[:limit/2])
	case []any, map[string]any:
		v = jsonValue(v)
		b, err := json.Marshal(v)
		if err != nil || len(b) <= limit {
			return v, false
		}
		full, unit, v = len(b), "bytes of JSON", string(b)
	default:
		return jsonValue(v), false
	}
	s := v.(string)
	if len(s) > limit {
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = strings.Clone(s[:limit]) // not a window that keeps the whole value in memory
	}
	return fmt.Sprintf("%s… [cut: %d %s in all]", s, full, unit), true
}

// sizedHistory is history entries within the limits: with many of them each statement gets a smaller share, and what does
// not fit at all is left out at the old end. notice says so.
func sizedHistory(es []store.HistoryEntry) (_ []store.HistoryEntry, notice string) {
	share := min(max(maxAnswer/max(len(es), 1)-300, maxLogged), maxValue) // 300 for the other fields
	left, cut := maxAnswer, 0
	for i := range es {
		if len(es[i].SQL) > share {
			es[i].SQL, cut = sizedText(es[i].SQL, share), cut+1
		}
		b, _ := json.Marshal(es[i])
		if left -= len(b) + 1; left < 0 && i > 0 {
			notice = fmt.Sprintf("only the newest %d of the %d entries read are here, because an answer holds about %d KB", i, len(es), maxAnswer>>10)
			es = es[:i]
			break
		}
	}
	if cut > 0 {
		notice = joinNotice(notice, "long statements are cut, each says its full length: a smaller limit leaves more room for each")
	}
	return es, notice
}
