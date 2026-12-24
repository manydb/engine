// json_view.go: Showing JSON and cell text in details and the grid.

package ui

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"manydb/internal/db"
)

// autoPrettyJSON is [table] auto_pretty_json (set by NewApp).
var autoPrettyJSON bool

// spacedJSON re-spaces compact JSON for a one-line cell: {"a":1,"b":[1,2]} -> {"a": 1, "b": [1, 2]}.
func spacedJSON(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if len(t) < 2 || (t[0] != '{' && t[0] != '[') || !json.Valid([]byte(t)) {
		return "", false
	}
	var sb strings.Builder
	in, esc := false, false
	for i := 0; i < len(t); i++ {
		c := t[i]
		sb.WriteByte(c)
		switch {
		case esc:
			esc = false
		case in && c == '\\':
			esc = true
		case c == '"':
			in = !in
		case !in && (c == ',' || c == ':') && i+1 < len(t) && t[i+1] != ' ':
			sb.WriteByte(' ')
		}
	}
	return sb.String(), true
}

// gridCellText is cellText, with JSON cells re-spaced when they fit the column (auto_pretty_json).
func gridCellText(v any, w int) string {
	v = db.Unicode(v)
	if b, ok := v.([]byte); ok && len(b) > maxCellBytes/2 { // two hex digits a byte
		return cellText(b[:maxCellBytes/2])
	}
	s, ok := v.(string)
	if ok && len(s) > maxCellBytes { // a 1 MB value is not worked through again on every frame
		n := maxCellBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		return markOrder(cellText(s[:n]))
	}
	return markOrder(jsonCellText(v, s, ok, w))
}

const maxCellBytes = 4000 // far more than a column shows

// markOrder shows the characters that reorder text as <U+202E>: drawn as they are, they would turn the rest of the row around too.
func markOrder(s string) string {
	order := func(r rune) bool { return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 }
	if strings.IndexFunc(s, order) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if order(r) {
			fmt.Fprintf(&b, "<U+%04X>", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func jsonCellText(v any, s string, ok bool, w int) string {
	if !autoPrettyJSON || !ok {
		return cellText(v)
	}
	if p, ok := spacedJSON(s); ok && width(p) <= w {
		return p
	}
	return cellText(v)
}

// detailText is cellText for the row-detail pane: JSON cells are indented over several lines (auto_pretty_json).
func detailText(v any) string {
	if s, ok := v.(string); ok && autoPrettyJSON {
		if p := prettyValue(s); p != s {
			return marks(p)
		}
	}
	return cellText(v)
}
