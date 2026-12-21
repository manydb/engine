// Package export writes query results and whole tables as CSV, JSON, SQL INSERTs or XLSX.
package export

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"webtuidb/internal/config"
	"webtuidb/internal/db"
)

type Format string // "csv" | "json" | "sql" | "xlsx" | "parquet"

// Formats lists the export formats in the order the dialogs offer them.
var Formats = []string{"csv", "json", "sql", "xlsx", "parquet"}

// Binary reports a format that is a container of its own (and compressed inside): gzip on top is not offered.
func Binary(f Format) bool { return f == "xlsx" || f == "parquet" }

type Options struct {
	Format    Format
	CSV       config.CSV
	Columns   []string // subset to write; empty = all
	Gzip      bool     // wrap the writer in gzip (csv/json/sql only)
	Table     string   // for sql INSERTs / xlsx sheet name
	Schema    string   // sql only: qualifies Table
	Dialect   string   // for sql identifier quoting
	Structure bool     // sql only: prepend CREATE TABLE from the DDL passed in
	Drop      bool     // sql only: prepend DROP TABLE IF EXISTS
	DDL       string   // the CREATE TABLE text when Structure is set (caller fetches via Session.DDL)
	// RawFormulas turns off the CSV default of prefixing text cells that start with = + - @ tab or CR with ',
	// which stops a spreadsheet running them. Numbers are never prefixed.
	RawFormulas bool
	NoHeader    bool   // csv only: skip the header row
	NullAs      string // csv only: text written for NULL; "" falls back to CSV.NullAs, then an empty cell
}

const pageSize = 1000

// Ext returns the file extension for o ("csv", "csv.gz", "json", "sql", "xlsx").
func Ext(o Options) string {
	if o.Gzip && !Binary(o.Format) {
		return string(o.Format) + ".gz"
	}
	return string(o.Format)
}

// Write renders res (columns + rows) to w. For xlsx, Gzip is ignored.
func Write(w io.Writer, res *db.Result, o Options) error {
	s, err := open(w, o)
	if err != nil {
		return err
	}
	defer s.abort()
	if err := s.add(res); err != nil {
		return err
	}
	return s.finish()
}

// Table streams a whole table page by page through sess.Rows; progress may be nil.
func Table(ctx context.Context, sess db.Session, ref db.ObjRef, filters db.FilterSet, o Options, w io.Writer, progress func(int64)) error {
	if o.Table == "" {
		o.Table = ref.Name
	}
	o.Schema = ref.Schema
	s, err := open(w, o)
	if err != nil {
		return err
	}
	defer s.abort()
	cols, err := sess.Columns(ctx, ref) // OFFSET paging needs a stable order
	if err != nil {
		return err
	}
	var sort []db.Sort
	for _, c := range cols {
		if c.PK {
			sort = append(sort, db.Sort{Column: c.Name})
		}
		if e, ok := s.e.(*sqlEnc); ok && o.Dialect == "postgres" && (c.Extra == "serial" || strings.HasSuffix(c.Extra, "AS IDENTITY")) {
			e.seq = append(e.seq, c.Name)
		}
	}
	if len(sort) == 0 {
		for _, c := range cols {
			sort = append(sort, db.Sort{Column: c.Name})
		}
	}
	// A table with one integer key is walked by key (each page starts after the last key read) instead of by
	// OFFSET, which re-reads every earlier row on each page: a million rows took 1000 ever-slower pages.
	seekCol := ""
	if len(sort) == 1 && db.CanSeek(sess.Caps().Dialect) {
		seekCol = sort[0].Column
	}
	var n int64
	var seek *db.Seek
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q := db.RowQuery{ObjRef: ref, Filters: filters, Sort: sort, Columns: o.Columns, Limit: pageSize, Offset: int(n)}
		if seek != nil {
			q.Offset, q.Seek = 0, seek
		}
		res, err := sess.Rows(ctx, q)
		if err != nil {
			return err
		}
		last, ok := lastKey(res, seekCol)
		if seek != nil && len(res.Rows) > 0 {
			if first, _ := keyAt(res, seekCol, 0); first <= seek.After { // the engine ignored Seek: go on by OFFSET
				seek, seekCol = nil, ""
				continue
			}
		}
		if err := s.add(res); err != nil {
			return err
		}
		n += int64(len(res.Rows))
		if progress != nil {
			progress(n)
		}
		if len(res.Rows) < pageSize {
			return s.finish()
		}
		if seek = nil; ok { // a key that is not an integer (masked, text, NULL) falls back to OFFSET for the next page
			seek = &db.Seek{Column: seekCol, After: last}
		}
	}
}

// lastKey is the value of the key column in the page's last row, when it is an integer.
func lastKey(res *db.Result, col string) (int64, bool) {
	if col == "" || len(res.Rows) == 0 {
		return 0, false
	}
	return keyAt(res, col, len(res.Rows)-1)
}

func keyAt(res *db.Result, col string, row int) (int64, bool) {
	at := -1
	for i, c := range res.Columns {
		if c.Name == col {
			at = i
			break
		}
	}
	if at < 0 || at >= len(res.Rows[row]) {
		return 0, false
	}
	switch v := res.Rows[row][at].(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int16:
		return int64(v), true
	case int8:
		return int64(v), true
	case uint64: // ClickHouse UInt64 keys
		if v <= math.MaxInt64 {
			return int64(v), true
		}
	case uint:
		if uint64(v) <= math.MaxInt64 {
			return int64(v), true
		}
	case uint32:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint8:
		return int64(v), true
	}
	return 0, false
}

type enc interface {
	head(cols []string) error
	row(vals []any) error
	close() error
}

type stream struct {
	e       enc
	o       Options
	names   []string // output columns, fixed by the first page; later pages are matched by name
	started bool
	done    bool // finish ran, so abort has nothing to release
	gz      *gzip.Writer
}

func open(w io.Writer, o Options) (*stream, error) {
	s := &stream{o: o}
	if o.Gzip && !Binary(o.Format) {
		s.gz = gzip.NewWriter(w)
		w = s.gz
	}
	switch o.Format {
	case "csv":
		null := o.NullAs
		if null == "" {
			null = o.CSV.NullAs
		}
		s.e = &csvEnc{w: w, c: o.CSV, safe: !o.RawFormulas, noHead: o.NoHeader, null: null}
	case "json":
		s.e = &jsonEnc{w: w}
	case "sql":
		d, ok := db.DialectFor(o.Dialect)
		if !ok {
			d = db.PG
		}
		s.e = &sqlEnc{w: w, d: d, o: o}
	case "xlsx":
		s.e = &xlsxEnc{w: w, f: excelize.NewFile(), name: o.Table}
	case "parquet":
		s.e = &parquetEnc{w: w}
	default:
		return nil, fmt.Errorf("unknown export format %q", o.Format)
	}
	return s, nil
}

func (s *stream) add(res *db.Result) error {
	at := map[string]int{}
	for i, c := range res.Columns {
		at[c.Name] = i
	}
	if !s.started {
		s.started = true
		if len(s.o.Columns) == 0 {
			for _, c := range res.Columns {
				s.names = append(s.names, c.Name)
			}
		}
		for _, want := range s.o.Columns {
			if _, ok := at[want]; !ok {
				return fmt.Errorf("no column %q", want)
			}
			s.names = append(s.names, want)
		}
		if err := s.e.head(s.names); err != nil {
			return err
		}
		if je, ok := s.e.(*jsonEnc); ok {
			je.raw = make([]bool, len(s.names))
			for i, n := range s.names {
				je.raw[i] = strings.Contains(strings.ToLower(res.Columns[at[n]].Type), "json")
			}
		}
	}
	for _, r := range res.Rows {
		vals := make([]any, len(s.names))
		for i, n := range s.names {
			if j, ok := at[n]; ok && j < len(r) {
				vals[i] = r[j]
			}
		}
		if err := s.e.row(vals); err != nil {
			return err
		}
	}
	return nil
}

// abort releases the gzip writer when an export fails part-way. The output is then incomplete (no gzip
// trailer, no closing "]"), so the caller must discard it; every caller writes a temp file and removes it on error.
func (s *stream) abort() {
	if d, ok := s.e.(interface{ discard() }); ok { // an export that failed or was cancelled part way
		d.discard()
	}
	if s.gz != nil && !s.done {
		s.gz.Close()
	}
}

func (s *stream) finish() error {
	s.done = true
	if !s.started {
		if err := s.add(&db.Result{}); err != nil {
			return err
		}
	}
	if err := s.e.close(); err != nil {
		return err
	}
	if s.gz != nil {
		return s.gz.Close()
	}
	return nil
}

// ---- csv ----

type csvEnc struct {
	w    io.Writer
	c    config.CSV
	safe bool // prefix formula-looking text with '

	noHead bool
	null   string
}

// Neutralize defuses a spreadsheet formula for callers outside this package (the clipboard CSV).
func Neutralize(s string) string { return neutralize(s) }

// neutralize defuses a spreadsheet formula: Excel/LibreOffice evaluate a cell starting with = + - @ tab or CR.
// A value that parses as a number is left alone whatever its Go type: a numeric/decimal column arrives as a
// string, and "'-12.34" would stop being a number.
func neutralize(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		if _, err := strconv.ParseFloat(v, 64); err == nil {
			return v
		}
		return "'" + v
	}
	return v
}

// NeutralizeValue formats one cell value the way the CSV export does and defuses a formula in it. Numbers,
// whatever their Go type (including numeric text), stay numbers. A []byte is a binary column and is hexed.
func NeutralizeValue(v any) string {
	return neutralize(db.FormatValue(v))
}

// CSVField quotes v for c: QuoteMode "always" quotes every non-empty field (an empty one stays empty, which
// the importer reads as NULL), anything else only fields holding the delimiter, quote, CR or LF.
func CSVField(c config.CSV, v string) string {
	d, q := orDef(c.Delimiter, ","), orDef(c.Quote, `"`)
	if (c.QuoteMode == "always" && v != "") || strings.ContainsAny(v, d+q+"\r\n") {
		return q + strings.ReplaceAll(v, q, q+q) + q
	}
	return v
}

// CheckCSV returns a warning when the settings cannot round-trip, or "".
func CheckCSV(c config.CSV) string {
	if orDef(c.Delimiter, ",") == "," && c.Decimal == "," {
		return `delimiter and decimal separator are both ",": decimal numbers will be quoted or split`
	}
	return ""
}

func (e *csvEnc) field(s string) string { return CSVField(e.c, s) }

func (e *csvEnc) write(cells []string) error {
	for i, c := range cells {
		cells[i] = e.field(c)
	}
	if len(cells) == 1 && cells[0] == "" { // a blank line would be skipped on re-import
		q := orDef(e.c.Quote, `"`)
		cells[0] = q + q
	}
	_, err := io.WriteString(e.w, strings.Join(cells, orDef(e.c.Delimiter, ","))+orDef(e.c.LineBreak, "\n"))
	return err
}

func (e *csvEnc) head(cols []string) error {
	if e.noHead {
		return nil
	}
	cells := append([]string(nil), cols...)
	if e.safe {
		for i, c := range cells {
			cells[i] = neutralize(c)
		}
	}
	return e.write(cells)
}

func (e *csvEnc) row(vals []any) error {
	cells := make([]string, len(vals))
	for i, v := range vals {
		if v == nil || db.IsNull(v) { // an empty cell is NULL (the importer's EmptyIsNull reads it back) unless null_as is set
			cells[i] = e.null
			continue
		}
		if e.safe {
			cells[i] = NeutralizeValue(v)
		} else {
			cells[i] = db.FormatValue(v)
		}
		if _, ok := v.(float64); ok && e.c.Decimal != "" {
			cells[i] = strings.Replace(cells[i], ".", e.c.Decimal, 1)
		}
	}
	return e.write(cells)
}

func (e *csvEnc) close() error { return nil }

func orDef(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// ---- json ----

type jsonEnc struct {
	w    io.Writer
	cols []string
	raw  []bool // json/jsonb columns: their text is written as nested JSON, not as a string
	n    int
}

func (e *jsonEnc) head(cols []string) error {
	e.cols = cols
	_, err := io.WriteString(e.w, "[")
	return err
}

func (e *jsonEnc) row(vals []any) error {
	var b strings.Builder
	if e.n > 0 {
		b.WriteString(",")
	}
	b.WriteString("\n  {")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		k, _ := json.Marshal(e.cols[i])
		b.Write(k)
		b.WriteString(": ")
		if s, ok := v.(string); ok && i < len(e.raw) && e.raw[i] {
			var c bytes.Buffer
			if json.Compact(&c, []byte(s)) == nil {
				b.Write(c.Bytes())
				continue
			}
		}
		j, err := jsonMarshal(jsonValue(v))
		if err != nil {
			return err
		}
		b.Write(j)
	}
	b.WriteString("}")
	e.n++
	_, err := io.WriteString(e.w, b.String())
	return err
}

func (e *jsonEnc) close() error {
	_, err := io.WriteString(e.w, "\n]\n")
	return err
}

func jsonMarshal(v any) ([]byte, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimRight(b.String(), "\n")), nil
}

func jsonValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string, bool, int64, uint64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return x
	}
	if db.IsNull(v) {
		return nil
	}
	return db.FormatValue(v)
}

// ---- sql ----

type sqlEnc struct {
	w   io.Writer
	d   db.Dialect
	o   Options
	ins string
	seq []string // postgres, set by Table: serial/identity columns whose sequence is moved past the data
}

func (e *sqlEnc) head(cols []string) error {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = e.d.Quote(c)
	}
	t := e.d.QualifiedName(db.ObjRef{Schema: e.o.Schema, Name: e.o.Table})
	e.ins = fmt.Sprintf("INSERT INTO %s (%s) VALUES (", t, strings.Join(q, ", "))
	if e.o.Drop {
		if _, err := fmt.Fprintf(e.w, "DROP TABLE IF EXISTS %s;\n", t); err != nil {
			return err
		}
	}
	if e.o.Structure {
		ddl := strings.TrimSpace(e.o.DDL)
		if _, err := fmt.Fprintf(e.w, "%s;\n", strings.TrimSuffix(ddl, ";")); err != nil {
			return err
		}
	}
	return nil
}

func (e *sqlEnc) row(vals []any) error {
	lits := make([]string, len(vals))
	for i, v := range vals {
		lits[i] = e.lit(v)
	}
	_, err := io.WriteString(e.w, e.ins+strings.Join(lits, ", ")+");\n")
	return err
}

// lit is Dialect.Literal (display-only) fixed up for binary, special floats and zoned times.
func (e *sqlEnc) lit(v any) string {
	switch x := v.(type) {
	case []byte:
		if e.d.BackslashEscapes {
			return fmt.Sprintf("X'%x'", x)
		}
		return fmt.Sprintf("'\\x%x'", x)
	case float64:
		switch {
		case math.IsNaN(x):
			return "'NaN'"
		case math.IsInf(x, 1):
			return "'Infinity'"
		case math.IsInf(x, -1):
			return "'-Infinity'"
		}
	case time.Time:
		return "'" + x.Format(time.RFC3339Nano) + "'"
	}
	return e.d.Literal(v)
}

// close moves each serial/identity sequence past the inserted ids (like pg_dump), so the next insert works.
func (e *sqlEnc) close() error {
	t := e.d.QualifiedName(db.ObjRef{Schema: e.o.Schema, Name: e.o.Table})
	lit := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	for _, c := range e.seq {
		q := e.d.Quote(c)
		if _, err := fmt.Fprintf(e.w, "SELECT setval(pg_get_serial_sequence(%s, %s), coalesce(max(%s), 1), max(%s) IS NOT NULL) FROM %s;\n",
			lit(t), lit(c), q, q, t); err != nil {
			return err
		}
	}
	return nil
}

// ---- xlsx ----

// xlsxEnc writes through excelize's stream writer, which spills rows to a temp file as it goes. Setting cells on
// the in-memory sheet instead cost about 4 GB for a million rows.
type xlsxEnc struct {
	w     io.Writer
	f     *excelize.File
	sw    *excelize.StreamWriter
	name  string
	sheet string
	n     int
}

func (e *xlsxEnc) put(vals []any) error {
	e.n++
	if e.n > excelize.TotalRows {
		return fmt.Errorf("an Excel sheet holds at most %d rows: export this table as CSV or Parquet, or filter it first", excelize.TotalRows)
	}
	cell, err := excelize.CoordinatesToCellName(1, e.n)
	if err != nil {
		return err
	}
	return e.sw.SetRow(cell, vals)
}

func (e *xlsxEnc) head(cols []string) error {
	e.sheet = "Sheet1"
	if e.name != "" { // Excel caps sheet names at 31 chars
		e.sheet = strings.Map(func(r rune) rune {
			if strings.ContainsRune(`:\/?*[]`, r) {
				return '_'
			}
			return r
		}, e.name)
		if r := []rune(e.sheet); len(r) > 31 {
			e.sheet = string(r[:31])
		}
		if err := e.f.SetSheetName("Sheet1", e.sheet); err != nil {
			return err
		}
	}
	sw, err := e.f.NewStreamWriter(e.sheet)
	if err != nil {
		return err
	}
	e.sw = sw
	h := make([]any, len(cols))
	for i, c := range cols {
		h[i] = c
	}
	return e.put(h)
}

func (e *xlsxEnc) row(vals []any) error {
	out := make([]any, len(vals))
	for i, v := range vals {
		switch x := v.(type) {
		case nil:
		case int64, uint64, float64, bool, string:
			out[i] = x
		default:
			if !db.IsNull(v) {
				out[i] = db.FormatValue(v)
			}
		}
	}
	return e.put(out)
}

func (e *xlsxEnc) close() error {
	defer e.discard()
	if e.sw != nil {
		if err := e.sw.Flush(); err != nil {
			return err
		}
	}
	return e.f.Write(e.w)
}

// discard removes the stream writer's temp file; it is safe to call twice.
func (e *xlsxEnc) discard() {
	if e.f != nil {
		e.f.Close()
		e.f = nil
	}
}

var fileTokens = regexp.MustCompile(`\{[a-z]+\}`)

var reservedName = regexp.MustCompile(`(?i)^(CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])$`)

// Filename expands pattern ({connection} {database} {table} {tag} {date}=YYYY-MM-DD {time}=HHMMSS) with vars
// (date and time default to now) and makes the result safe as a file name. Unknown tokens stay literal.
func Filename(pattern string, vars map[string]string) string {
	now := time.Now()
	get := func(k string) (string, bool) {
		if v, ok := vars[k]; ok {
			return v, true
		}
		switch k {
		case "connection", "database", "table", "tag": // known, just not set: empty
			return "", true
		case "date":
			return now.Format("2006-01-02"), true
		case "time":
			return now.Format("150405"), true
		}
		return "", false
	}
	clean := func(v string) string { // no path separators or control chars, in values and in the pattern's own text
		return strings.Map(func(r rune) rune {
			if r < 32 || strings.ContainsRune(`/\:*?"<>|`, r) {
				return '_'
			}
			return r
		}, v)
	}
	// An empty token goes with one adjacent separator, so "{tag}-{table}" is "t", not "-t". A "." is kept: it is
	// the extension's, and a leading one gets the "export" stem below.
	const seps = "-_ "
	var sb strings.Builder
	last, dropSep := 0, false
	lit := func(t string) {
		if dropSep && t != "" && strings.ContainsRune(seps, rune(t[0])) {
			t = t[1:]
		}
		if t != "" {
			dropSep = false
		}
		sb.WriteString(clean(t))
	}
	for _, loc := range fileTokens.FindAllStringIndex(pattern, -1) {
		lit(pattern[last:loc[0]])
		last = loc[1]
		tok := pattern[loc[0]:loc[1]]
		v, ok := get(tok[1 : len(tok)-1])
		switch {
		case !ok:
			sb.WriteString(clean(tok))
			dropSep = false
		case v == "":
			if cur := sb.String(); cur != "" && strings.ContainsRune(seps, rune(cur[len(cur)-1])) {
				sb.Reset()
				sb.WriteString(cur[:len(cur)-1])
			} else {
				dropSep = true
			}
		default:
			sb.WriteString(clean(v))
			dropSep = false
		}
	}
	lit(pattern[last:])
	out := strings.TrimRight(sb.String(), " .")
	if out == "" || strings.Trim(out, ".") == "" {
		return "export"
	}
	if strings.HasPrefix(out, "..") { // path-like leftovers of the pattern
		out = strings.TrimLeft(out, ".")
	} else if out[0] == '.' { // an empty stem before the extension: ".csv" would be a hidden file
		out = "export" + out
	}
	if reservedName.MatchString(strings.SplitN(out, ".", 2)[0]) { // Windows cannot create CON, NUL, COM1, ...
		out = "_" + out
	}
	return out
}
