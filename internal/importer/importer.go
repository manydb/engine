// Package importer loads CSV, JSON or SQL files into a table.
package importer

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/transform"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

type Source string // "csv" | "json" | "sql" | "parquet"

// Sources lists the import formats in the order the dialogs offer them.
var Sources = []string{"csv", "json", "sql", "parquet"}

type Options struct {
	Source      Source
	CSV         config.CSV
	Header      bool              // csv: first row is the header
	Mapping     map[string]string // file column -> table column; unlisted = same name, "" value = skip column
	CreateTable bool              // create the table first; all columns TEXT
	Table       db.ObjRef
	Batch       int    // rows per Apply, default 500
	EmptyIsNull bool   // an empty cell (or JSON "") becomes NULL, the way the CSV export writes it
	OnConflict  string // "" or "stop" (plain insert, first error stops); "update" and "replace" upsert (PostgreSQL, MySQL)
	// Driver is the connection's driver name. Redshift, Greenplum and Vertica share the postgres dialect but have
	// no ON CONFLICT, so an upsert is only offered for config.Postgres and config.Cockroach (and MySQL-family dialects); "" = unknown,
	// judged by the dialect alone.
	Driver string
	// NullAs is the cell text that becomes NULL, checked before EmptyIsNull; "" falls back to CSV.NullAs for csv.
	NullAs string
	// KeepFormulaQuote keeps the apostrophe the CSV export puts before a cell that starts with = + - @ tab or CR.
	// By default one leading ' is stripped when the rest starts with one of those (and is not a number), so an
	// export read back is lossless.
	KeepFormulaQuote bool
	// Encoding of the input file: "" or utf-8 = as is; latin1, windows-1252, utf-16le, utf-16be, ... (IANA names).
	Encoding string
	// Quote is the CSV quote character, default CSV.Quote, else '"'.
	// shortcut: ASCII only, done by swapping it with '"' around encoding/csv; add a hand parser for more.
	Quote rune
	// Documents: the target is a document engine (see KeepsFields), so the objects of a JSON file may have different keys.
	Documents bool
	// ColumnTypes sets the type of a created column by table column name (file column name also works); default TEXT.
	ColumnTypes map[string]string

	// Delimiters: PreviewContext writes here what it finds out about the delimiter of a csv file, also when it fails.
	Delimiters *Delimiters

	// Note, when set, is told once what the import did with the file that the user should know, for the summary.
	Note func(string)

	pq   *[]pqCol // parquet, set by Run: the columns of the file
	line *int     // csv, set by Run: the line on which the last row read starts
}

// KeepsFields says whether every field of the file goes in under its own name, also one the table does not show yet: on the
// document engines (db.DocumentJSON). Elasticsearch needs a JSON file for that: the text of a CSV cell does not say what
// type a field gets that its mapping does not have.
func KeepsFields(dialect string, source Source) bool {
	return db.DocumentJSON(dialect) && (source == "json" || dialect != "elasticsearch")
}

type Progress struct {
	// Rows is the number of rows sent to the database. Apply reports no affected count, so with ON CONFLICT DO
	// NOTHING it can exceed the rows really inserted: callers say "processed", not "inserted".
	Rows, Batches int64
	Err           error
}

// errEmpty: importing it would report success for nothing.
var errEmpty, errNoStatements = errors.New("the file is empty"), errors.New("the file holds no statements")

// stopped is the error of an import that was cancelled: the database's own words for it ("canceling statement due to
// user request") read like a failure.
type stopped struct{}

func (stopped) Error() string { return "stopped" }
func (stopped) Unwrap() error { return context.Canceled }

// open returns the file's columns and a pull function over its rows (io.EOF at the end).
func open(r io.Reader, o Options) ([]string, func() ([]any, error), error) {
	switch o.Source {
	case "csv":
		return openCSV(r, o)
	case "json":
		return openJSON(r)
	case "parquet":
		cols, next, err := openParquet(r, o.pq)
		return cols, next, err
	}
	return nil, nil, fmt.Errorf("unknown import source %q", o.Source)
}

func openCSV(r io.Reader, o Options) ([]string, func() ([]any, error), error) {
	br := bufio.NewReaderSize(r, sniffed)
	if b, _ := br.Peek(3); string(b) == "\ufeff" {
		br.Discard(3)
	}
	delim := ','
	if o.CSV.Delimiter != "" {
		d := []rune(o.CSV.Delimiter)
		if len(d) != 1 {
			return nil, nil, fmt.Errorf("csv delimiter %q must be exactly one character", o.CSV.Delimiter)
		}
		delim = d[0]
	}
	q := o.Quote
	if q == 0 {
		if cq := []rune(o.CSV.Quote); len(cq) == 1 {
			q = cq[0]
		} else if len(cq) > 1 {
			return nil, nil, fmt.Errorf("csv quote %q must be exactly one character", o.CSV.Quote)
		}
	}
	if q == 0 {
		q = '"'
	}
	if q >= 0x7f || q == delim || q == '\n' || q == '\r' {
		return nil, nil, fmt.Errorf("csv quote %q must be a printable ASCII character that is not the delimiter or a line break", q)
	}
	if o.Delimiters != nil {
		head, err := br.Peek(sniffed)
		o.Delimiters.Used = string(delim)
		if d := likelyDelimiter(string(head), delim, q, err == nil); d != 0 {
			o.Delimiters.Likely = string(d)
		}
	}
	var cr *csv.Reader
	back := func(f []string) {}
	if q != '"' {
		cr = csv.NewReader(transform.NewReader(transform.NewReader(br, swapQuote{byte(q)}), &keepCRLF{}))
		sw := strings.NewReplacer(`"`, string(q), string(q), `"`)
		back = func(f []string) {
			for i := range f {
				f[i] = sw.Replace(f[i])
			}
		}
	} else {
		cr = csv.NewReader(transform.NewReader(br, &keepCRLF{}))
	}
	cr.Comma = delim
	cr.FieldsPerRecord = -1
	// Strict quotes: a stray quote must fail with its line, not swallow the rest of the file into one field.
	// shortcut: LineBreak settings are ignored (encoding/csv fixes them), add a hand parser if someone needs another
	read := func() ([]string, error) {
		rec, err := cr.Read()
		back(rec)
		return rec, err
	}
	rec, err := read()
	if err == io.EOF {
		return nil, func() ([]any, error) { return nil, io.EOF }, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var cols []string
	pending := rec
	if o.Header {
		cols, pending = rec, nil
		for i, c := range cols {
			if strings.TrimSpace(c) == "" {
				return nil, nil, fmt.Errorf("column %d has no name; give it a name in the file", i+1)
			}
			if !o.KeepFormulaQuote {
				cols[i] = unquoteFormula(c)
			}
		}
	} else {
		for i := range rec {
			cols = append(cols, fmt.Sprintf("column%d", i+1))
		}
	}
	return cols, func() ([]any, error) {
		rec := pending
		pending = nil
		if rec == nil {
			if rec, err = read(); err != nil {
				return nil, err
			}
		}
		if len(rec) != len(cols) {
			line, _ := cr.FieldPos(0)
			return nil, fmt.Errorf("line %d has %d fields, expected %d", line, len(rec), len(cols))
		}
		if o.line != nil {
			*o.line, _ = cr.FieldPos(0)
		}
		out := make([]any, len(cols))
		for i := range out {
			out[i] = rec[i]
		}
		return out, nil
	}, nil
}

// object decodes one JSON object keeping key order.
func object(dec *json.Decoder) (keys []string, vals []any, err error) {
	if t, err := dec.Token(); err != nil {
		return nil, nil, err
	} else if t != json.Delim('{') {
		return nil, nil, fmt.Errorf("expected a JSON object, got %v", t)
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, nil, err
		}
		v, err := value(raw)
		if err != nil {
			return nil, nil, err
		}
		keys = append(keys, k.(string))
		vals = append(vals, v)
	}
	_, err = dec.Token()
	return keys, vals, err
}

// value decodes a string, number, boolean or null. A nested object or list stays as the file writes it, less the blanks
// between its parts: decoded and encoded again, its keys would change their order.
func value(raw json.RawMessage) (v any, err error) {
	switch raw[0] {
	case '{', '[':
		var b bytes.Buffer
		err = json.Compact(&b, raw)
		return json.RawMessage(b.Bytes()), err
	case '"', 't', 'f', 'n':
		if b, was, ok := export.JSONBytes(raw); ok {
			return mixed{b, was}, nil
		}
		err = json.Unmarshal(raw, &v)
		return v, err
	}
	return json.Number(raw), nil
}

var errNoColumns = errors.New("no columns to import")

var errCutJSON = errors.New("the JSON file ends before its closing ]: it is not complete")

func openJSON(r io.Reader) ([]string, func() ([]any, error), error) {
	br := bufio.NewReader(r)
	var first byte
	for {
		b, err := br.ReadByte()
		if err == io.EOF {
			return nil, func() ([]any, error) { return nil, io.EOF }, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if !strings.ContainsRune(" \t\r\n", rune(b)) {
			first = b
			br.UnreadByte()
			break
		}
	}
	dec := json.NewDecoder(br)
	dec.UseNumber()
	array := first == '['
	if array {
		dec.Token()
	}
	nextObj := func() ([]string, []any, error) {
		if array && !dec.More() {
			if _, err := dec.Token(); err == io.EOF {
				return nil, nil, errCutJSON
			}
			return nil, nil, io.EOF
		}
		return object(dec)
	}
	cols, firstVals, err := nextObj()
	if err == io.EOF {
		return nil, func() ([]any, error) { return nil, io.EOF }, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return cols, func() ([]any, error) {
		keys, vals := cols, firstVals
		if firstVals != nil {
			firstVals = nil
		} else if keys, vals, err = nextObj(); err != nil {
			return nil, err
		}
		out := make([]any, len(cols)) // missing keys are NULL
		for i, k := range keys {
			j := slices.Index(cols, k)
			if j < 0 {
				return nil, fmt.Errorf("unexpected key %q (not in the first object)", k)
			}
			out[j] = vals[i]
		}
		return out, nil
	}, nil
}

// openDocs reads a JSON file object by object, each with its own keys and its values as they are written (key order in a
// nested document counts on MongoDB).
func openDocs(r io.Reader) func() (keys []string, vals []json.RawMessage, err error) {
	dec := json.NewDecoder(r)
	started, array := false, false
	return func() ([]string, []json.RawMessage, error) {
		t, err := dec.Token()
		if !started && err == nil && t == json.Delim('[') {
			array = true
			if !dec.More() {
				return nil, nil, io.EOF
			}
			t, err = dec.Token()
		}
		started = true
		if array && err == io.EOF {
			return nil, nil, errCutJSON
		}
		if err != nil {
			return nil, nil, err
		}
		if array && t == json.Delim(']') {
			return nil, nil, io.EOF
		}
		if t != json.Delim('{') {
			return nil, nil, fmt.Errorf("expected a JSON object, got %v", t)
		}
		var keys []string
		var vals []json.RawMessage
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return nil, nil, err
			}
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				return nil, nil, err
			}
			keys, vals = append(keys, k.(string)), append(vals, v)
		}
		_, err = dec.Token()
		return keys, vals, err
	}
}

// docCell is cell for a value of a document file.
func docCell(raw json.RawMessage, o Options) any {
	if string(raw) == "null" {
		return db.Null
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && (o.NullAs != "" && s == o.NullAs || o.EmptyIsNull && s == "") {
		return db.Null
	}
	return db.JSONValue(raw)
}

// previewDocs is the preview of a document file: the columns are the keys of the rows shown.
func previewDocs(r io.Reader, o Options, n int) (cols []string, rows [][]string, err error) {
	next := openDocs(r)
	for len(rows) < n {
		keys, vals, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		row := make([]string, len(cols))
		for i := range row {
			row[i] = "NULL"
		}
		for i, k := range keys {
			at := slices.Index(cols, k)
			if at < 0 {
				at = len(cols)
				cols, row = append(cols, k), append(row, "")
				for j := range rows {
					rows[j] = append(rows[j], "NULL")
				}
			}
			row[at] = "NULL"
			if c := docCell(vals[i], o); !db.IsNull(c) {
				var v any
				dec := json.NewDecoder(bytes.NewReader(vals[i]))
				dec.UseNumber()
				if err := dec.Decode(&v); err != nil {
					return nil, nil, err
				}
				if row[at] = string(vals[i]); !strings.ContainsAny(row[at][:1], "{[") {
					row[at] = text(v)
				}
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, nil, errEmpty
	}
	return cols, rows, nil
}

func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case instant:
		return x.String()
	case mixed:
		if v := db.Unicode(x.value()); v != nil {
			if b, ok := v.([]byte); ok {
				return db.FormatValue(b)
			}
			return text(v)
		}
	case bool, float64:
		return fmt.Sprint(x)
	case json.RawMessage:
		return string(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Preview parses up to n rows without touching the database. For sql the rows are the statements.
func Preview(r io.Reader, o Options, n int) (cols []string, rows [][]string, err error) {
	return PreviewContext(context.Background(), r, o, n)
}

// PreviewContext is Preview that stops when ctx is cancelled. An sql preview reads only as much of r as it needs
// for n statements.
func PreviewContext(ctx context.Context, r io.Reader, o Options, n int) (cols []string, rows [][]string, err error) {
	if r, err = input(r, o); err != nil {
		return nil, nil, err
	}
	o = defaults(o)
	if o.Source == "sql" {
		// shortcut: previews split as postgres, the real dialect is only known in Run
		stop := errors.New("enough")
		err := streamSQL(ctx, r, "postgres", func(text string) error {
			if len(rows) >= n {
				return stop
			}
			if t, err := db.WithoutPsql(text); err == nil { // an error is for Run: the file may be for another engine
				if text = t; text == "" {
					return nil
				}
			}
			rows = append(rows, []string{text})
			if len(rows) >= n {
				return stop
			}
			return nil
		})
		if err != nil && err != stop {
			return nil, nil, err
		}
		if len(rows) == 0 {
			return nil, nil, errNoStatements
		}
		return []string{"statement"}, rows, nil
	}
	if o.Documents && o.Source == "json" {
		return previewDocs(r, o, n)
	}
	cols, next, err := open(r, o)
	if err != nil {
		return nil, nil, err
	}
	if len(cols) == 0 {
		return nil, nil, errEmpty
	}
	for len(rows) < n {
		rec, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		row := make([]string, len(rec))
		for i, v := range rec {
			// the same transform as the import, so the preview shows what the table will get
			if c := cell(v, o); db.IsNull(c) {
				row[i] = "NULL"
			} else {
				row[i] = text(c)
			}
		}
		rows = append(rows, row)
	}
	return cols, rows, nil
}

// unquoteFormula undoes the export's formula guard: one leading ' before = + - @ tab or CR. A number after the
// apostrophe is kept as is, because the export never guards numbers, so that ' belonged to the data.
func unquoteFormula(s string) string {
	if len(s) > 1 && s[0] == '\'' && strings.ContainsRune("=+-@\t\r", rune(s[1])) {
		if _, err := strconv.ParseFloat(s[1:], 64); err != nil {
			return s[1:]
		}
	}
	return s
}

// defaults fills the options both Preview and Run derive from the config.
func defaults(o Options) Options {
	if o.NullAs == "" && o.Source == "csv" {
		o.NullAs = o.CSV.NullAs
	}
	return o
}

// binaryTypes and decimalTypes are parts of the type names whose values a text file spells differently from the
// way the server reads them; textTypes those of the types that hold any text.
var (
	binaryTypes  = export.BinaryTypes
	textTypes    = []string{"char", "text", "clob", "string"}
	decimalTypes = []string{"numeric", "decimal", "number", "money", "float", "double", "real"}
)

func hasAny(typ string, parts []string) bool {
	typ, _, _ = strings.Cut(strings.ToLower(typ), " collate ") // MySQL's type carries the collation
	return slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(typ, p) })
}

// fit turns a cell's text into what a column of type typ takes: the \x hex the exports write for binary data becomes
// bytes, a number written with [csv] decimal gets its point back, MySQL's BIT gets a number and true in a text column is
// that word. Text that is neither stays as it is, so a file written with another separator still loads.
func fit(v any, typ, dialect string, o Options) any {
	if b, ok := v.(bool); ok && hasAny(typ, textTypes) { // a bound true is written as 1 or t
		return strconv.FormatBool(b)
	}
	if t, ok := v.(instant); ok {
		return t.forColumn(typ, dialect)
	}
	if m, ok := v.(mixed); ok {
		return m.forColumn(typ, dialect)
	}
	s, ok := v.(string)
	if !ok {
		return v
	}
	if o.Source == "csv" && hasAny(typ, binaryTypes) {
		if t, ok := export.MarkedText(s); ok { // a text that reads like binary data
			return mixed{b: []byte(t), was: export.MixedText}.forColumn(typ, dialect)
		}
	}
	if b, err := db.EditedValue(s, nil, typ, dialect); err == nil && dialect == "mysql" { // a geometry, as \x or as POINT(1 2)
		if b, ok := b.([]byte); ok {
			return b
		}
	}
	if h, ok := strings.CutPrefix(s, `\x`); ok && dialect != "postgres" && hasAny(typ, binaryTypes) { // PostgreSQL reads \x itself
		if b, err := hex.DecodeString(h); err == nil {
			return b
		}
		return v
	}
	if dialect == "mysql" && strings.HasPrefix(strings.ToLower(typ), "bit") { // MySQL would store the digits' character codes
		if n, err := strconv.ParseUint(s, 10, 64); err == nil {
			return n
		}
		return v
	}
	if d := o.CSV.Decimal; o.Source == "csv" && d != "" && d != "." && strings.Count(s, d) == 1 && !strings.Contains(s, ".") && (hasAny(typ, decimalTypes) || jsonColumn(typ, dialect)) {
		n := strings.Replace(s, d, ".", 1)
		if _, err := strconv.ParseFloat(n, 64); err == nil || errors.Is(err, strconv.ErrRange) {
			return n
		}
	}
	return v
}

// jsonColumn: a column of this type holds any JSON value (ClickHouse's takes objects only). Not json[], whose text is an array's.
func jsonColumn(typ, dialect string) bool {
	return dialect != "clickhouse" && (strings.EqualFold(typ, "json") || strings.EqualFold(typ, "jsonb"))
}

// asJSON is c, the cell of the JSON file's value v, as the text of that value: the string "123" is not the number 123, and
// MySQL and SQLite take a bound true for 1. MariaDB's JSON is text to its server, and an export writes that text as a
// string: with text set, one that is JSON goes in as it is.
func asJSON(v, c any, text bool) any {
	switch x := v.(type) {
	case string:
		if s, ok := c.(string); ok && !(text && json.Valid([]byte(s))) {
			var b strings.Builder
			e := json.NewEncoder(&b)
			e.SetEscapeHTML(false)
			e.Encode(s) // a string cannot fail
			return strings.TrimSuffix(b.String(), "\n")
		}
	case bool:
		return strconv.FormatBool(x)
	}
	return c
}

// cell is the value handed to Plan.
func cell(v any, o Options) any {
	switch x := v.(type) {
	case nil:
		return db.Null
	case string:
		if o.NullAs != "" && x == o.NullAs {
			return db.Null
		}
		if o.EmptyIsNull && x == "" {
			return db.Null
		}
		if o.Source == "csv" && !o.KeepFormulaQuote {
			return unquoteFormula(x)
		}
		return x
	case bool:
		return x
	case []byte, instant: // a Parquet binary column: bound as bytes, not as text; a time waits for fit
		return x
	case mixed: // so does this one
		if x.was == export.MixedText && db.IsNull(cell(string(x.b), o)) {
			return db.Null
		}
		return x
	}
	return text(v)
}

// Run imports everything from r into sess, stopping at the first error.
func Run(ctx context.Context, sess db.Session, r io.Reader, o Options, progress func(Progress)) (err error) {
	var p Progress
	defer func() {
		if err != nil && progress != nil {
			p.Err = err
			progress(p)
		}
	}()
	if r, err = input(r, o); err != nil {
		return err
	}
	dialect := sess.Caps().Dialect
	o = defaults(o)
	// ON CONFLICT is PostgreSQL's and CockroachDB's: Redshift, Greenplum and Vertica report the same dialect without it
	pgConflict := dialect == "postgres" && (o.Driver == "" || o.Driver == config.Postgres || o.Driver == config.Cockroach)
	switch o.OnConflict {
	case "", "stop":
	case "update", "replace":
		if o.Source == "sql" || !pgConflict && dialect != "mysql" {
			return fmt.Errorf("on conflict %q: not supported for %s", o.OnConflict, dialect)
		}
		if o.CreateTable { // a new table has no key to conflict on, and it would be left behind empty
			return fmt.Errorf("on conflict %q cannot be combined with creating the table: a new table has no primary key", o.OnConflict)
		}
	default:
		return fmt.Errorf("on conflict %q: not supported for %s", o.OnConflict, dialect)
	}
	batch := o.Batch
	if batch <= 0 {
		batch = 500
		switch {
		case dialect == "partiql": // a batch is one transaction, and DynamoDB takes at most 100 statements in it
			batch = 100
		case dialect == "clickhouse" && o.Source != "sql": // a batch is one INSERT, which writes a data part however few rows it has
			batch = 10_000
		case dialect == "duckdb" && o.Source != "sql": // a batch is a run of the tool, which opens the file
			batch = 10_000
		}
	}
	var ap db.Session = sess // the session the batches run on: a pinned one inside the transaction
	inTx := false
	keptZero := "" // what Note says of a 0 in the AUTO_INCREMENT column
	step := func(stmts []db.Statement, rows int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ap.Apply(ctx, stmts); err != nil {
			if rows > 0 {
				if at := failedRow(stmts, err); at > 0 {
					err = fmt.Errorf("row %d: %w (%s)", p.Rows+at, err, keptZero)
				} else {
					err = fmt.Errorf("rows %d-%d: %w", p.Rows+1, p.Rows+int64(rows), err)
				}
				if p.Rows > 0 && !inTx {
					err = fmt.Errorf("%w (processed %d rows; rows before the failure were committed)", err, p.Rows)
				}
			}
			return err
		}
		p.Rows += int64(rows)
		p.Batches++
		if progress != nil {
			progress(p)
		}
		return nil
	}

	if o.Source == "sql" {
		var sc *db.Script // what of the file stays; nil = the engine applies each batch on its own
		// a dump's settings (SET foreign_key_checks = 0) and its own BEGIN must hold for all of its batches and for no other tab
		if pn, ok := sess.(db.Pinner); ok && slices.Contains([]string{"mysql", "postgres", "sqlite", "mssql"}, dialect) {
			sc = &db.Script{}
			pin, err := pn.Pin(db.ForScript(ctx, sc))
			if err != nil {
				return err
			}
			defer pin.Close()
			ap = pin
		}
		var stmts []db.Statement
		sent := int64(0)
		send := func() error {
			n := len(stmts)
			batch := stmts
			stmts = nil
			if sc == nil || n == 0 {
				if n == 0 {
					return nil
				}
				return step(batch, n)
			}
			if err := ap.Apply(ctx, batch); err != nil {
				return fmt.Errorf("rows %d-%d: %w", sent+1, sent+int64(n), err)
			}
			sent += int64(n)
			p.Rows = sc.Kept + sc.Since
			p.Batches++
			if progress != nil {
				progress(p)
			}
			return nil
		}
		err := streamSQL(ctx, r, dialect, func(text string) error {
			if dialect == "postgres" {
				t, err := db.WithoutPsql(text)
				if err != nil {
					if serr := send(); serr != nil { // what is before it runs first: a COPY … FROM stdin has the better message
						return serr
					}
					return err
				}
				if text = t; text == "" {
					return nil
				}
			}
			if stmts = append(stmts, db.Statement{Text: text}); len(stmts) == batch {
				return send()
			}
			return nil
		})
		if err == nil {
			err = send()
		}
		if err == nil && p.Batches == 0 {
			return errNoStatements
		}
		if err != nil && ctx.Err() != nil && !db.OutcomeUnknown(err) {
			err = stopped{}
		}
		if sc == nil {
			if err == (stopped{}) && p.Rows > 0 {
				err = fmt.Errorf("%w (%s)", err, kept(p.Rows, "that"))
			}
			return err
		}
		if err == nil && sc.Open {
			err = errors.New("the file ends inside its own transaction, without a COMMIT")
		}
		if err != nil {
			p.Rows = sc.Kept
			switch {
			case sc.Open:
				err = fmt.Errorf("%w (its transaction was rolled back; %s)", err, kept(sc.Kept, "it"))
			case sc.Kept > 0:
				err = fmt.Errorf("%w (%s)", err, kept(sc.Kept, map[bool]string{false: "the failure", true: "that"}[ctx.Err() != nil]))
			}
		}
		return err
	}

	if o.CreateTable && dialect == "mongo" { // the first insert creates the collection
		have, err := sess.Objects(ctx, "")
		if err != nil {
			return err
		}
		if slices.ContainsFunc(have, func(b db.Object) bool { return b.Name == o.Table.Name }) {
			return fmt.Errorf("collection %q already exists: import into it, or give another name", o.Table.Name)
		}
		o.CreateTable = false
	}
	if o.CreateTable && dialect == "partiql" {
		return errors.New("DynamoDB needs the key attributes and their types to create a table: create it first, then import into it")
	}
	if o.CreateTable && dialect == "elasticsearch" {
		return errors.New("Elasticsearch needs the mapping to create an index: create it first (PUT /name in the editor), then import into it")
	}
	if dialect == "mongo" { // Plan reads a value as the type its field has, and may know the collection from before, or not at all
		if _, err := sess.Columns(ctx, o.Table); err != nil {
			return err
		}
	}
	if o.Source == "json" && db.DocumentJSON(dialect) {
		err := importDocs(r, o, batch, func(changes []db.Change) error {
			stmts, err := planDocs(sess, changes, p.Rows, func(i int) string { return fmt.Sprintf("row %d", p.Rows+int64(i)+1) })
			if err != nil {
				return err
			}
			return step(stmts, len(changes))
		})
		if err != nil && ctx.Err() != nil && !db.OutcomeUnknown(err) {
			err = fmt.Errorf("%w (%d rows were processed before that and stay)", stopped{}, p.Rows)
		}
		return err
	}

	docs := (o.Source == "csv" || o.Source == "parquet") && db.DocumentJSON(dialect)
	line, lines := 0, []int(nil) // of the rows in changes
	o.line = &line
	var pq []pqCol
	o.pq = &pq
	cols, next, err := open(r, o)
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return errEmpty
	}
	target := make([]string, len(cols)) // "" = skipped
	var def []db.Column
	for i, c := range cols {
		target[i] = c
		if m, ok := o.Mapping[c]; ok {
			target[i] = m
		}
		if target[i] != "" {
			typ := textType(dialect)
			if t := o.ColumnTypes[target[i]]; t != "" {
				typ = t
			} else if t := o.ColumnTypes[c]; t != "" {
				typ = t
			}
			def = append(def, db.Column{Name: target[i], Type: typ, Nullable: true})
		}
	}
	if len(def) == 0 {
		return errNoColumns
	}
	if err := uniqueTargets(cols, target, def, dialect, o.CreateTable); err != nil {
		return err
	}
	types := make([]string, len(cols)) // of the target columns
	jsonText := make([]bool, len(cols))
	keepIdentity := false
	var existing []db.Column
	var existingErr error
	var fixed []string // columns an upsert must not set
	if o.CreateTable {
		j := 0
		for i, t := range target {
			if t != "" {
				types[i], jsonText[i] = def[j].Type, o.Driver == config.MariaDB
				j++
			}
		}
	} else if _, sql := db.DialectFor(dialect); sql {
		// without the catalog (some PostgreSQL relatives lack part of it) the values go in as the file has them
		existing, existingErr = sess.Columns(ctx, o.Table)
		left := 0
		for i, t := range target {
			c, ok := column(existing, t)
			switch {
			case t == "":
				continue
			case ok && (c.Generated() || dialect == "mssql" && (c.Type == "timestamp" || c.Type == "rowversion")):
				target[i] = "" // the server computes it: a value would be refused
				continue
			case ok:
				types[i], jsonText[i] = c.Type, c.JSONText
				if c.AlwaysIdentity() {
					keepIdentity = true
					fixed = append(fixed, t)
				}
				if c.AutoIncrement() { // a 0 of the file is a 0 (see db.KeepZero); NULL asks for the next number
					keepIdentity = true
					keptZero = "0 in column " + c.Name + " is kept as 0"
				}
			}
			left++
		}
		if left == 0 {
			return fmt.Errorf("no columns to import: the server computes every one of them itself")
		}
	}
	created := false
	create := func() error {
		stmts, err := sess.PlanTable(nil, &db.TableDef{Schema: o.Table.Schema, Name: o.Table.Name, Columns: def})
		if err != nil {
			return err
		}
		if err := step(stmts, 0); err != nil {
			return err
		}
		created = true
		p.Batches = 0 // creating the table is not a data batch
		return nil
	}
	// MySQL commits DDL implicitly and its pinned session refuses it, so the CREATE runs on the plain session
	// before the transaction opens; PostgreSQL's CREATE goes inside the transaction and rolls back with the data
	mysqlish := dialect == "mysql" || o.Driver == config.MySQL || o.Driver == config.MariaDB
	if o.CreateTable && mysqlish {
		if err := create(); err != nil {
			return err
		}
	}
	// the transaction opens before the CREATE, so a failure in the data takes the new table with it
	begin := map[string]string{"postgres": "BEGIN", "mysql": "BEGIN", "sqlite": "BEGIN", "oracle": "BEGIN", "mssql": "BEGIN TRANSACTION"}[dialect]
	if mysqlish {
		begin = "BEGIN"
	}
	if begin != "" && sess.Caps().Transactions {
		if pn, ok := sess.(db.Pinner); ok {
			pin, perr := pn.Pin(ctx)
			if perr != nil {
				return perr
			}
			if _, berr := pin.Exec(ctx, begin, 0); berr != nil {
				pin.Close()
				return fmt.Errorf("begin: %w", berr)
			}
			ap, inTx, ctx = pin, true, db.OwnTx(ctx)
			defer func() { // one transaction for the whole file: all rows or none
				defer pin.Close()
				if err != nil {
					if ctx.Err() != nil {
						err = stopped{}
					}
					p.Rows = 0 // what the progress counted is gone
					pin.Exec(context.Background(), "ROLLBACK", 0)
					if created && (o.Driver == config.MySQL || o.Driver == config.MariaDB) {
						// MySQL commits CREATE TABLE implicitly, so the rollback does not take the table with it
						err = fmt.Errorf("%w (rolled back; the new table stays, MySQL commits CREATE TABLE)", err)
					} else if created && dialect == "oracle" {
						err = fmt.Errorf("%w (rolled back; the new table stays, Oracle commits CREATE TABLE)", err)
					} else {
						err = fmt.Errorf("%w (rolled back, no rows were imported)", err)
					}
				} else if _, cerr := pin.Exec(context.Background(), "COMMIT", 0); cerr != nil {
					err = fmt.Errorf("commit: %w", cerr)
					if !db.OutcomeUnknown(cerr) { // a deferred constraint
						err = fmt.Errorf("%w (rolled back, no rows were imported)", err)
					}
				}
			}()
		}
	}

	if !inTx {
		defer func() {
			if err != nil && ctx.Err() != nil && !db.OutcomeUnknown(err) {
				err = fmt.Errorf("%w (%d rows were processed before that and stay)", stopped{}, p.Rows)
			}
		}()
	}

	if o.CreateTable && !mysqlish {
		if err := create(); err != nil {
			return err
		}
	}

	if inTx {
		ap = manyRows(ap, o)
	}

	var pk, setCols []string
	for _, c := range target {
		if c != "" {
			setCols = append(setCols, c)
		}
	}
	if o.OnConflict == "update" || o.OnConflict == "replace" {
		if dialect == "postgres" || mysqlish { // ON CONFLICT needs the key columns as its target; ON DUPLICATE KEY needs them to fire
			if existingErr != nil {
				return existingErr
			}
			var key []string
			for _, c := range existing {
				if c.PK {
					key = append(key, c.Name)
				}
			}
			if len(key) == 0 && !mysqlish {
				return fmt.Errorf("on conflict %q: %s has no primary key", o.OnConflict, o.Table.Name)
			}
			// the conflict only fires for a row that carries the whole key; otherwise every row just inserts
			for _, k := range key {
				if !slices.Contains(setCols, k) {
					return fmt.Errorf("on conflict %q: primary key column %q is not among the imported columns, so no row could ever conflict", o.OnConflict, k)
				}
			}
			if !mysqlish {
				pk = key
			}
			setCols = slices.DeleteFunc(setCols, func(c string) bool { return slices.Contains(fixed, c) })
		}
	}

	var changes []db.Change
	size, noted := 0, false
	flush := func() error {
		if len(changes) == 0 {
			return nil
		}
		var stmts []db.Statement
		var err error
		if docs {
			stmts, err = planDocs(sess, changes, p.Rows, func(i int) string {
				if o.Source == "parquet" { // it has no lines
					return fmt.Sprintf("row %d", p.Rows+int64(i)+1)
				}
				return fmt.Sprintf("line %d", lines[i])
			})
		} else {
			stmts, err = ap.Plan(changes) // on the import's connection: a new table is not visible, or locked, elsewhere
		}
		if err != nil {
			return err
		}
		if !noted && o.Note != nil && slices.ContainsFunc(stmts, isKeepZero) {
			noted = true
			o.Note(keptZero)
		}
		stmts = upsert(stmts, o.OnConflict, dialect, pk, setCols)
		n := len(changes)
		changes, lines, size = nil, nil, 0
		return step(stmts, n)
	}
	for {
		rec, err := next()
		if err == io.EOF {
			return flush()
		}
		if err != nil {
			return err
		}
		c := db.Change{Kind: db.Insert, ObjRef: o.Table, KeepIdentity: keepIdentity}
		for i, v := range rec {
			if target[i] != "" {
				val := cell(v, o)
				// nothing between the commas, or a NULL in a Parquet file: the export writes that for a field the document does not have
				if docs && (o.Source == "csv" && val == "" || v == nil && !o.EmptyIsNull) {
					continue
				}
				if docs && o.Source == "parquet" && !db.IsNull(val) && (dialect == "mongo" || dialect == "partiql") { // the file says what each value is
					c.Set = append(c.Set, db.KeyVal{Col: target[i], Val: pq[i].inDocument(v, dialect, target[i] == "_id")})
					if s, ok := v.(string); ok {
						size += len(target[i]) + len(s)
					}
					continue
				}
				if s, ok := val.(string); ok && docs && dialect == "mongo" && target[i] == "_id" {
					if q, ok := db.QuotedID(s); ok {
						val = q
					}
				}
				m, bin := val.(mixed)
				if bin && o.Source == "json" {
					v = m.inJSON(types[i], dialect)
					val = v
					_, bin = v.(mixed)
				}
				if o.Source == "json" && jsonColumn(types[i], dialect) && !bin {
					val = asJSON(v, val, jsonText[i])
				} else {
					val = fit(val, types[i], dialect, o)
				}
				c.Set = append(c.Set, db.KeyVal{Col: target[i], Val: val})
				if s, ok := v.(string); ok && (dialect == "partiql" || dialect == "clickhouse" || dialect == "duckdb") {
					size += len(target[i]) + len(s)
				} else if m, ok := v.(mixed); ok {
					size += len(target[i]) + len(m.b)
				}
			}
		}
		changes, lines = append(changes, c), append(lines, line)
		if len(changes) == batch || size >= maxBatchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
}

func isKeepZero(st db.Statement) bool { return st.Text == db.KeepZero }

// failedRow is which row of the batch stmts ended with err, counted from 1, when lines around a 0 (db.KeepZero) make the number of
// the statement another one. 0 = there are none, or the driver does not say where it stopped.
func failedRow(stmts []db.Statement, err error) (n int64) {
	done := len(db.Done(err))
	if done == 0 || done >= len(stmts) || !slices.ContainsFunc(stmts[:done], isKeepZero) {
		return 0
	}
	for _, st := range stmts[:done+1] {
		if st.Row != nil {
			n++
		}
	}
	return n
}

// planDocs plans a batch for a document engine. A row that cannot be stored stops the import; the error names it with at,
// because the engine refuses the whole request without saying which of its rows was wrong. done rows are stored already.
func planDocs(sess db.Session, changes []db.Change, done int64, at func(i int) string) ([]db.Statement, error) {
	stmts, err := sess.Plan(changes)
	if err == nil {
		return stmts, nil
	}
	for i := range changes {
		if _, bad := sess.Plan(changes[i : i+1]); bad != nil {
			err = fmt.Errorf("%s: %w", at(i), bad)
			break
		}
	}
	if done > 0 {
		err = fmt.Errorf("%w (processed %d rows; rows before the failure were committed)", err, done)
	}
	return nil, err
}

// maxBatchBytes ends a batch early: DynamoDB takes at most 4 MB in one transaction, and one item can have 400 KB. Elsewhere it
// bounds the memory a batch takes.
const maxBatchBytes = 3 << 20

// importDocs sends the objects of a JSON file as documents, each with its own fields, in batches. A field keeps its name
// unless the mapping gives another or skips it.
func importDocs(r io.Reader, o Options, batch int, send func([]db.Change) error) error {
	var changes []db.Change
	row, kept, size := 0, 0, 0
	next := openDocs(r)
	for {
		keys, vals, err := next()
		if err != nil && err != io.EOF {
			return err
		}
		if len(changes) == batch || size >= maxBatchBytes || err == io.EOF && len(changes) > 0 {
			if serr := send(changes); serr != nil {
				return serr
			}
			changes, size = nil, 0
		}
		if err == io.EOF {
			switch {
			case row == 0:
				return errEmpty
			case kept == 0:
				return errNoColumns
			}
			return nil
		}
		row++
		c := db.Change{Kind: db.Insert, ObjRef: o.Table}
		seen := map[string]bool{}
		for i, k := range keys {
			if m, ok := o.Mapping[k]; ok {
				if m == "" && k != "" { // skipped; a field whose own name is empty is a field
					continue
				}
				k = m
			}
			if seen[k] {
				return fmt.Errorf("row %d: two values for the column %q", row, k)
			}
			seen[k] = true
			c.Set = append(c.Set, db.KeyVal{Col: k, Val: docCell(vals[i], o)})
			size += len(k) + len(vals[i])
		}
		if len(keys) > 0 && len(c.Set) == 0 { // every field skipped: not an empty document in its place
			continue
		}
		kept++
		changes = append(changes, c)
	}
}

// column finds name in cols; the case may differ when only one column matches, as on MySQL.
func column(cols []db.Column, name string) (db.Column, bool) {
	at := -1
	for i, c := range cols {
		if c.Name == name {
			return c, true
		}
		if strings.EqualFold(c.Name, name) {
			at = i
		}
	}
	if at < 0 {
		return db.Column{}, false
	}
	return cols[at], true
}

// input is the file as text (Parquet: as it is): unpacked when it is gzip, which the exports can write, and in UTF-8.
// A file of another kind is named here; read as text it would load as garbage or as no rows at all.
func input(r io.Reader, o Options) (io.Reader, error) {
	if o.Source == "parquet" { // read from its end: it needs the file itself
		return r, nil
	}
	const peek = 512
	br := bufio.NewReaderSize(r, peek)
	head, _ := br.Peek(4)
	if bytes.HasPrefix(head, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("not a readable gzip file: %w", err)
		}
		br = bufio.NewReaderSize(zr, peek)
	}
	head, _ = br.Peek(peek)
	has := func(magic string) bool { return bytes.HasPrefix(head, []byte(magic)) }
	enc := strings.ToLower(o.Encoding)
	switch {
	case has("PK\x03\x04"):
		return nil, errors.New("this is an Excel workbook or a zip archive: save the sheet as CSV first")
	case has("PAR1"):
		return nil, errors.New("this is a Parquet file: pick parquet as the format")
	case has("PGDMP"):
		return nil, errors.New("this is a pg_dump archive: load it with Restore")
	case enc != "" && enc != "utf-8" && enc != "utf8":
	case has("\xff\xfe"), has("\xfe\xff"):
		return nil, errors.New("this file is UTF-16: pick utf-16le or utf-16be as the encoding")
	case bytes.IndexByte(head, 0) >= 0:
		return nil, fmt.Errorf("this is not a text file, so not %s", strings.ToUpper(string(o.Source)))
	}
	return decode(br, o.Encoding)
}

// textType is the type of a created column: any text.
func textType(dialect string) string {
	switch dialect {
	case "oracle":
		return "VARCHAR2(4000)"
	case "bigquery":
		return "STRING"
	}
	return "TEXT"
}

// decode wraps r so the rest of the package sees UTF-8. A byte the chosen encoding cannot map would come out as
// U+FFFD without an error (a UTF-8 file read as utf-16le becomes CJK-looking rows), so a replacement character the
// source did not contain is an error.
func decode(r io.Reader, name string) (io.Reader, error) {
	switch strings.ToLower(name) {
	case "", "utf-8", "utf8":
		return r, nil
	}
	e, err := ianaindex.IANA.Encoding(name)
	if err != nil || e == nil {
		return nil, fmt.Errorf("unknown encoding %q", name)
	}
	g := &fffdGuard{name: name}
	return &guarded{r: e.NewDecoder().Reader(io.TeeReader(r, g)), g: g}, nil
}

// fffdGuard is the writer the raw bytes are tee'd into: it counts U+FFFD as the file itself spells it in UTF-8 or
// UTF-16, to compare with the replacement characters the decoder produced. The 2-byte tail catches a sequence
// split across two reads.
type fffdGuard struct {
	name string
	raw  int // U+FFFD the file really contains (approximate for single-byte encodings, where it never occurs)
	out  int // U+FFFD in the decoded text
	tail []byte
}

var rawFFFD = [][]byte{{0xEF, 0xBF, 0xBD}, {0xFD, 0xFF}, {0xFF, 0xFD}}

func (g *fffdGuard) Write(p []byte) (int, error) {
	buf := append(g.tail, p...)
	for _, pat := range rawFFFD {
		g.raw += bytes.Count(buf, pat) - bytes.Count(g.tail, pat) // the tail was counted by the previous write
	}
	g.tail = append(g.tail[:0], buf[max(0, len(buf)-2):]...)
	return len(p), nil
}

type guarded struct {
	r io.Reader
	g *fffdGuard
}

func (g *guarded) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	if c := bytes.Count(p[:n], []byte("\ufffd")); c > 0 {
		g.g.out += c
		if g.g.out > g.g.raw {
			return 0, fmt.Errorf("the file is not valid %s: some bytes cannot be decoded, pick another encoding", g.g.name)
		}
	}
	return n, err
}

// sqlChunk is how much of a .sql file is read at a time (a variable so tests can use small chunks).
var sqlChunk = 1 << 20

// streamSQL reads r chunk by chunk and calls fn for every statement in order, without holding the whole file.
// The last statement in the buffer may be cut off by the chunk boundary, so it is carried into the next chunk and
// only run once more text shows it is complete (or at EOF). shortcut: on SQL Server so is all that follows a DECLARE, up
// to a GO line. ctx is checked per statement and per read.
// The splitter restarts at the carried statement with the terminator that was in effect there (MySQL DELIMITER).
func streamSQL(ctx context.Context, r io.Reader, dialect string, fn func(text string) error) error {
	buf := make([]byte, sqlChunk)
	carry, term := "", ";"
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := io.ReadFull(r, buf)
		eof := rerr == io.EOF || rerr == io.ErrUnexpectedEOF
		if rerr != nil && !eof {
			return rerr
		}
		text := carry + string(buf[:n])
		stmts, terms, sure := db.SplitPart(dialect, term, text)
		run := stmts
		carry = text
		if !eof && len(stmts) > 0 {
			run = stmts[:sure]
			carry, term = text[stmts[sure].Start:], terms[sure]
		} else if !eof {
			run = nil
		} else {
			carry = ""
		}
		for _, s := range run {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(s.Text); err != nil {
				return err
			}
		}
		if eof {
			return nil
		}
	}
}

// keepCRLF doubles the \r of a \r\n inside quotes. encoding/csv takes one \r away from every line end, also inside a
// quoted field, which turned the Windows line breaks of a value into Unix ones.
type keepCRLF struct{ quoted bool }

func (t *keepCRLF) Reset() { t.quoted = false }
func (t *keepCRLF) Transform(dst, src []byte, atEOF bool) (nDst, nSrc int, err error) {
	for ; nSrc < len(src); nSrc++ {
		c := src[nSrc]
		if c == '\r' && t.quoted {
			if nSrc+1 == len(src) && !atEOF {
				return nDst, nSrc, transform.ErrShortSrc
			}
			if nSrc+1 < len(src) && src[nSrc+1] == '\n' {
				if nDst+2 > len(dst) {
					return nDst, nSrc, transform.ErrShortDst
				}
				dst[nDst] = c
				nDst++
			}
		}
		if nDst == len(dst) {
			return nDst, nSrc, transform.ErrShortDst
		}
		dst[nDst] = c
		nDst++
		if c == '"' { // a doubled quote inside a field toggles twice
			t.quoted = !t.quoted
		}
	}
	return nDst, nSrc, nil
}

// swapQuote exchanges '"' and q so encoding/csv, which only knows '"', can read a file quoted with q.
// Parsed fields come back with the two swapped, so openCSV swaps them again.
type swapQuote struct{ q byte }

func (swapQuote) Reset() {}
func (t swapQuote) Transform(dst, src []byte, atEOF bool) (int, int, error) {
	n := min(len(dst), len(src))
	for i := 0; i < n; i++ {
		switch src[i] {
		case '"':
			dst[i] = t.q
		case t.q:
			dst[i] = '"'
		default:
			dst[i] = src[i]
		}
	}
	if n < len(src) {
		return n, n, transform.ErrShortDst
	}
	return n, n, nil
}

// upsert turns plain INSERT statements into upserts for onConflict "update" or "replace". Both are the same
// upsert over the mapped columns: MySQL REPLACE would delete the row first, wiping unmapped columns and cascading.
func upsert(stmts []db.Statement, onConflict, dialect string, pk, cols []string) []db.Statement {
	if onConflict != "update" && onConflict != "replace" {
		return stmts
	}
	d, _ := db.DialectFor(dialect)
	out := make([]db.Statement, len(stmts))
	for i, st := range stmts {
		out[i] = st
		if !strings.HasPrefix(st.Text, "INSERT INTO ") {
			continue
		}
		var set []string
		for _, c := range cols {
			if slices.Contains(pk, c) {
				continue
			}
			if dialect == "mysql" {
				set = append(set, d.Quote(c)+" = VALUES("+d.Quote(c)+")")
			} else {
				set = append(set, d.Quote(c)+" = EXCLUDED."+d.Quote(c))
			}
		}
		if dialect == "mysql" && len(set) == 0 && len(cols) > 0 {
			set = append(set, d.Quote(cols[0])+" = "+d.Quote(cols[0]))
		}
		var tail string
		switch {
		case dialect == "mysql":
			tail = " ON DUPLICATE KEY UPDATE " + strings.Join(set, ", ")
		case len(set) == 0:
			tail = " ON CONFLICT DO NOTHING"
		default:
			q := make([]string, len(pk))
			for j, c := range pk {
				q[j] = d.Quote(c)
			}
			tail = " ON CONFLICT (" + strings.Join(q, ", ") + ") DO UPDATE SET " + strings.Join(set, ", ")
		}
		out[i].Text = strings.TrimRight(st.Text, "; ") + tail
		if st.Display != "" {
			out[i].Display = strings.TrimRight(st.Display, "; ") + tail
		}
	}
	return out
}

// uniqueTargets rejects two file columns that land on the same table column, naming both. When the table is
// being created the later ones get a numeric suffix instead (def is updated in place).
func uniqueTargets(cols, target []string, def []db.Column, dialect string, create bool) error {
	key := func(n string) string {
		if dialect == "mysql" {
			return strings.ToLower(n)
		}
		return n
	}
	first := map[string]int{}
	j := 0
	for i, t := range target {
		if t == "" {
			continue
		}
		k := key(t)
		if f, dup := first[k]; dup {
			if !create {
				return fmt.Errorf("file columns %d (%q) and %d (%q) both go to table column %q; map one to another column or skip it", f+1, cols[f], i+1, cols[i], t)
			}
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s_%d", t, n)
				if _, taken := first[key(cand)]; !taken {
					t = cand
					break
				}
			}
			target[i], def[j].Name = t, t
			k = key(t)
		}
		first[k] = i
		j++
	}
	return nil
}

// kept says how many statements stay in the database although the import failed.
func kept(n int64, before string) string {
	if n == 1 {
		return "1 statement before " + before + " was committed and stays"
	}
	return fmt.Sprintf("%d statements before %s were committed and stay", n, before)
}
