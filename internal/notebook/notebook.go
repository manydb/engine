// Package notebook turns a SQL file into a report. The file is the notebook: the comment above a statement is its
// note (Markdown), the statement is the cell, and a "-- barchart x: a, y: b" comment (linechart, piechart) asks
// for a chart of its result. Running a notebook executes the cells in order and renders notes, statements,
// result tables and charts as one Markdown or HTML document that can be shared.
//
// A notebook only reads: a cell that would change data is not run, and the report says so. Writes go through
// the editor, where safe mode asks first.
package notebook

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"manydb/internal/db"
)

// Cell is one statement with the note that precedes it.
type Cell struct {
	Note  string // the comment block above the statement, without the comment markers ("" = none)
	SQL   string // the statement, without its leading comments
	Chart *db.ChartSpec
}

// Output is what running a cell produced.
type Output struct {
	Result   *db.Result
	Err      string
	Skipped  string // why the cell was not run ("" = it ran)
	Duration time.Duration
}

// Options bound a run.
type Options struct {
	MaxRows int           // rows kept per cell (default 200); a longer result is cut and marked
	Timeout time.Duration // per cell (default 60 s)
}

var (
	lineComment = regexp.MustCompile(`^\s*(?:--|#|//)\s?(.*)$`)
	chartLine   = regexp.MustCompile(`(?i)^\s*--\s*(bar|line|pie)chart\b`)
	labelLine   = regexp.MustCompile(`(?i)^\s*(?:--|#)\s*(?:name|label|tab)\s*:`)
)

// Parse splits text into cells with the dialect's own statement rules. Text after the last statement that is
// only comments becomes a final cell with a note and no SQL.
func Parse(dialect, text string) []Cell {
	var cells []Cell
	end := 0
	for _, st := range db.Split(dialect, text) {
		c := split(st.Text)
		if spec, ok := db.ParseChart(st.Text); ok {
			c.Chart = &spec
		}
		cells = append(cells, c)
		end = st.End
	}
	if end < len(text) {
		if tail := split(strings.TrimLeft(text[end:], "; \t\r\n")); tail.Note != "" && strings.TrimSpace(tail.SQL) == "" {
			cells = append(cells, Cell{Note: tail.Note})
		}
	}
	return cells
}

// split separates the leading comment lines of a statement from its code. A "-- name:" label line becomes a
// heading, chart directives are dropped from the note (they are instructions, not prose), and a /* block */ is
// taken as it is.
func split(stmt string) Cell {
	lines := strings.Split(stmt, "\n")
	var note []string
	i := 0
	for ; i < len(lines); i++ {
		l := lines[i]
		t := strings.TrimSpace(l)
		switch {
		case t == "":
			if len(note) > 0 {
				note = append(note, "")
			}
		case strings.HasPrefix(t, "/*"):
			block := t
			for !strings.Contains(block, "*/") && i+1 < len(lines) {
				i++
				block += "\n" + lines[i]
			}
			if !strings.Contains(block, "*/") || strings.TrimSpace(block[strings.Index(block, "*/")+2:]) != "" {
				// an unterminated comment, or code after it on the same line: the rest is the statement
				return Cell{Note: strings.TrimSpace(strings.Join(note, "\n")), SQL: strings.TrimSpace(strings.Join(append([]string{block}, lines[i+1:]...), "\n"))}
			}
			body := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(block), "/*"), "*/"))
			for _, bl := range strings.Split(body, "\n") {
				note = append(note, strings.TrimPrefix(strings.TrimSpace(bl), "* "))
			}
		case chartLine.MatchString(l):
		case labelLine.MatchString(l):
			note = append(note, "### "+strings.TrimSpace(l[strings.Index(l, ":")+1:]))
		case lineComment.MatchString(l) && (strings.HasPrefix(t, "--") || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//")):
			note = append(note, lineComment.FindStringSubmatch(l)[1])
		default:
			return Cell{Note: strings.TrimSpace(strings.Join(note, "\n")), SQL: strings.TrimSpace(strings.Join(lines[i:], "\n"))}
		}
	}
	return Cell{Note: strings.TrimSpace(strings.Join(note, "\n"))}
}

// Run executes the cells in order on sess. A cell that fails does not stop the ones after it; a cancelled context
// does (the remaining cells are marked as not run).
func Run(ctx context.Context, sess db.Session, cells []Cell, o Options) []Output {
	if o.MaxRows <= 0 {
		o.MaxRows = 200
	}
	if o.Timeout <= 0 {
		o.Timeout = 60 * time.Second
	}
	dialect := sess.Caps().Lexer()
	out := make([]Output, len(cells))
	for i, c := range cells {
		switch {
		case strings.TrimSpace(c.SQL) == "":
			continue
		case ctx.Err() != nil:
			out[i].Skipped = "not run: the notebook was cancelled"
			continue
		case !db.IsReadOnly(dialect, c.SQL):
			out[i].Skipped = "not run: this statement changes data, and a notebook only reads. Run it in the SQL editor."
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, o.Timeout)
		start := time.Now()
		res, err := sess.Exec(cctx, c.SQL, o.MaxRows)
		cancel()
		out[i].Duration = time.Since(start)
		if err != nil {
			out[i].Err = err.Error()
			continue
		}
		out[i].Result = res
	}
	return out
}

// Meta is the report's heading.
type Meta struct {
	Title      string
	Connection string
	Database   string
	Server     string
	When       time.Time
}

func (m Meta) line() string {
	parts := []string{}
	if m.Connection != "" {
		parts = append(parts, m.Connection)
	}
	if m.Database != "" {
		parts = append(parts, m.Database)
	}
	if m.Server != "" {
		parts = append(parts, m.Server)
	}
	if !m.When.IsZero() {
		parts = append(parts, m.When.Format("2006-01-02 15:04 MST"))
	}
	return strings.Join(parts, " · ")
}

func cellText(v any) string {
	if db.IsNull(v) {
		return "NULL"
	}
	if b, ok := v.([]byte); ok {
		return fmt.Sprintf("(%d bytes)", len(b))
	}
	return db.FormatValue(db.Unicode(v))
}

func took(o Output) string {
	n := 0
	if o.Result != nil {
		n = len(o.Result.Rows)
	}
	s := fmt.Sprintf("%d row", n)
	if n != 1 {
		s += "s"
	}
	if o.Result != nil && o.Result.Truncated {
		s = fmt.Sprintf("first %d rows", n)
	}
	return s + fmt.Sprintf(" · %s", o.Duration.Round(time.Millisecond))
}
