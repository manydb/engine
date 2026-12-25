// Package export writes query results and whole tables as CSV, JSON, SQL INSERTs or XLSX.
package export

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"

	"manydb/internal/config"
	"manydb/internal/db"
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
	Invisible bool     // with the table's INVISIBLE columns, which are left out otherwise (see db.Column)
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
	// Note, when set, is told what a reader of the file should know of it: before the first byte is written, but for a
	// whole table as JSON, whose rows are written as they are read. It can be called more than once.
	Note  func(string)
	zero  bool // sql only: a row may have a 0 in an AUTO_INCREMENT column (see db.KeepZero)
	table bool // the rows are those of a table (see ForTable), not of a query: the file can go back into one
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
	s.whole = true
	if err := s.add(quoteIDs(res, o)); err != nil {
		return err
	}
	return s.finish()
}

// ForTable completes the options of an export of ref, all of it or a page: every statement of an SQL file names the same
// table, as the CREATE TABLE text does. A DROP that finds another table than the CREATE destroys that one.
func ForTable(ctx context.Context, sess db.Session, ref db.ObjRef, o Options) (Options, error) {
	o.Table, o.Schema, o.table = ref.Name, schemaIn(sess, ref, o), true
	if o.Format == "sql" && sess.Caps().KeepZero {
		cols, err := sess.Columns(ctx, ref)
		if err != nil {
			return o, err
		}
		o.zero = numbered(cols, o.Columns)
	}
	if !o.Structure {
		return o, nil
	}
	var err error
	o.DDL, err = sess.DDL(ctx, ref)
	return o, err
}

// numbered: an AUTO_INCREMENT column is among the ones to write (want, empty = all).
func numbered(cols []db.Column, want []string) bool {
	return slices.ContainsFunc(cols, func(c db.Column) bool {
		return c.AutoIncrement() && (len(want) == 0 || slices.Contains(want, c.Name))
	})
}

// schemaIn is the schema or database that the file names. Tables of the open database come without one; the files of
// MySQL and SQLite then name none at all, but these engines put it into their CREATE TABLE text.
func schemaIn(sess db.Session, ref db.ObjRef, o Options) string {
	switch {
	case ref.Schema != "" || o.Format != "sql":
	case sess.Caps().Schemas:
		return sess.CurrentSchema()
	case o.Structure && (sess.Caps().Dialect == "clickhouse" || sess.Caps().Dialect == "cql"):
		return sess.CurrentDatabase()
	}
	return ref.Schema
}

// Table writes a whole table: in one read where the session can (db.RowStreamer), else page by page through sess.Rows.
// progress may be nil.
func Table(ctx context.Context, sess db.Session, ref db.ObjRef, filters db.FilterSet, o Options, w io.Writer, progress func(int64)) error {
	if o.table = true; o.Table == "" {
		o.Table = ref.Name
	}
	o.Schema = schemaIn(sess, ref, o)
	s, err := open(w, o)
	if err != nil {
		return err
	}
	defer s.abort()
	cols, err := sess.Columns(ctx, ref) // OFFSET paging needs a stable order
	if err != nil {
		return err
	}
	if o.Columns = withInvisible(cols, o); len(o.Columns) > 0 {
		s.o.Columns = o.Columns
	}
	if e, ok := s.e.(*sqlEnc); ok {
		if o.Columns, err = e.columns(cols, o.Columns); err != nil {
			return err
		}
		s.o.Columns = o.Columns
		e.o.zero = sess.Caps().KeepZero && numbered(cols, o.Columns)
	}
	if left := leftOut(cols, o.Columns); len(left) > 0 && o.Note != nil {
		o.Note(HiddenWord(sess.Caps().Dialect) + " columns, not in the file: " + strings.Join(left, ", "))
	}
	if e, ok := s.e.(*parquetEnc); ok {
		e.stop, e.decl = ctx.Err, map[string]string{}
		for _, c := range cols {
			e.decl[c.Name] = c.Type
		}
	}
	sort, unique := order(sess, ref, cols)
	// A table with one integer key is walked by key (each page starts after the last key read) instead of by
	// OFFSET, which re-reads every earlier row on each page: a million rows took 1000 ever-slower pages.
	seekCol := ""
	if unique && len(sort) == 1 && db.CanSeek(sess.Caps().Dialect) {
		seekCol = sort[0].Column
	}
	add, finish := s.add, s.finish
	quoted := func(res *db.Result) error { return add(quoteIDs(res, o)) }
	_, hasDocs := s.e.(docEnc)
	if db.DocumentJSON(sess.Caps().Dialect) && len(o.Columns) == 0 && !hasDocs { // a file of whole documents has no columns
		sp, err := newSpool(w)
		if err != nil {
			return err
		}
		defer sp.close()
		add, finish = sp.add, func() error {
			if err := sp.replay(ctx, s.add); err != nil {
				return err
			}
			return s.finish()
		}
	}
	var n int64
	q := db.RowQuery{ObjRef: ref, Filters: filters, Columns: o.Columns}
	if unique { // else the order would only be there to page by
		q.Sort = sort
	}
	err = db.StreamRows(ctx, sess, q, func(res *db.Result) error {
		if err := quoted(res); err != nil {
			return err
		}
		if n += int64(len(res.Rows)); progress != nil {
			progress(n)
		}
		return nil
	})
	if err == nil {
		return finish()
	}
	if !errors.Is(err, db.ErrNoStream) {
		return err
	}
	pageSize := pageSize
	if sess.Caps().Dialect == "athena" { // every page is a query of its own that scans, and bills, the whole table
		pageSize = 100_000
	}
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
		if err := quoted(res); err != nil {
			return err
		}
		n += int64(len(res.Rows))
		if progress != nil {
			progress(n)
		}
		if len(res.Rows) < pageSize {
			if res.Truncated { // the last page, and the driver says that it is not all
				return fmt.Errorf("%s has more rows than can be read this way: the file would end after %d", ref.Name, n)
			}
			return finish()
		}
		if seek = nil; ok { // a key that is not an integer (masked, text, NULL) falls back to OFFSET for the next page
			seek = &db.Seek{Column: seekCol, After: last}
		}
	}
}

// quoteIDs is res as a CSV or Parquet file of a MongoDB collection has it: a text _id that would come back as an ObjectId,
// a number or the like stands in quotes (see db.IDText).
func quoteIDs(res *db.Result, o Options) *db.Result {
	at := slices.IndexFunc(res.Columns, func(c db.ResultColumn) bool { return c.Name == "_id" })
	if o.Format == "parquet" {
		res = docCells(res, o.Dialect)
	}
	if !o.table || at < 0 || o.Dialect != "mongo" || o.Format != "csv" && o.Format != "parquet" {
		return res
	}
	null := cmp.Or(o.NullAs, o.CSV.NullAs)
	out := *res
	out.Rows = slices.Clone(res.Rows)
	for k, r := range res.Rows {
		d, wrapped := r[at].(docCell)
		if !wrapped {
			d.V = r[at]
		}
		s, ok := d.V.(string)
		if !ok {
			continue
		}
		text := res.Columns[at].Type == "string" // the cell of an ObjectId is a string too
		if len(res.Docs) == len(res.Rows) {
			text = strings.HasPrefix(string(docField(res.Docs[k], "_id")), `"`)
		}
		if q := db.IDText(s, null); text && q != s {
			r = slices.Clone(r)
			if r[at], out.Rows[k] = q, r; wrapped {
				r[at] = docCell{V: q, J: jsonText(s), K: d.K}
			}
		}
	}
	return &out
}

// docField is a field of a document as its JSON text has it, nil when it is not there.
func docField(doc, name string) json.RawMessage {
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.Token() // the {
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil
		}
		if k == name {
			return v
		}
	}
	return nil
}

// withInvisible is the list of columns to export when the INVISIBLE ones are asked for, else the list as it is.
func withInvisible(cols []db.Column, o Options) []string {
	if !o.Invisible || !slices.ContainsFunc(cols, func(c db.Column) bool { return c.Invisible }) {
		return o.Columns
	}
	out := slices.Clone(o.Columns)
	for _, c := range cols {
		if (len(o.Columns) == 0 || c.Invisible) && !c.Unreadable() && !slices.Contains(out, c.Name) {
			out = append(out, c.Name)
		}
	}
	return out
}

// leftOut are the INVISIBLE columns that a file with the columns want (empty = SELECT *) does not have.
func leftOut(cols []db.Column, want []string) (out []string) {
	for _, c := range cols {
		if c.Invisible && !c.Unreadable() && !slices.Contains(want, c.Name) {
			out = append(out, c.Name)
		}
	}
	return out
}

// HiddenWord is what a user of the engine knows the columns as that SELECT * leaves out (db.Column.Invisible).
func HiddenWord(dialect string) string {
	if dialect == "clickhouse" {
		return "MATERIALIZED and ALIAS"
	}
	return "INVISIBLE"
}

// order is what the pages of a table are sorted by, and whether that names each row once: its primary key, else
// (or when rows can share the key) every column that can be sorted. Rows that then still tie are equal, unless
// a column was left out.
func order(sess db.Session, ref db.ObjRef, cols []db.Column) (sort []db.Sort, unique bool) {
	var rest []db.Sort
	dialect := sess.Caps().Dialect
	if dialect == "cql" { // Cassandra reads a table in token order, always the same, and refuses ORDER BY outside one partition
		return nil, false
	}
	for _, c := range cols {
		typ, _, _ := strings.Cut(strings.TrimSuffix(strings.ToLower(c.Type), "[]"), "(")
		typ, _, _ = strings.Cut(typ, "<") // Athena: map<string,int>
		switch {
		case c.Unreadable():
		case c.RowKey():
			unique = true
			fallthrough
		case c.PK:
			sort = append(sort, db.Sort{Column: c.Name})
		case slices.Contains(db.Unsortable[dialect], typ), c.Shown != "":
			continue // shortcut: rows that differ only here come in any order
		default:
			rest = append(rest, db.Sort{Column: c.Name})
		}
	}
	if unique {
		return sort, true
	}
	return append(sort, rest...), false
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
	head(cols, types []string) error // types are lower case, as the driver names them
	row(vals []any) error
	close() error
}

// docEnc writes a row of a document store from its document, without columns.
type docEnc interface {
	enc
	doc(string) error
}

type stream struct {
	e       enc
	o       Options
	names   []string // output columns, fixed by the first page; later pages are matched by name
	started bool
	done    bool // finish ran, so abort has nothing to release
	out     *bufio.Writer
	gz      *gzip.Writer
	whole   bool   // the first page is all there is
	inside  []bool // by column: its cells can be JSON with a text in it that is not UTF-8, see db.NotUTF8
	hexed   []int  // by column: the values written with hex digits, because a text is not UTF-8, see countOdd
	lost    []int  // xlsx: the texts with a character that XML cannot hold
}

func open(w io.Writer, o Options) (*stream, error) {
	if err := Check(o); err != nil {
		return nil, err
	}
	// The encoders write a row at a time, and w is a file or a network connection: without the buffer a million
	// rows were a million write calls.
	s, file := &stream{o: o, out: bufio.NewWriterSize(w, 64<<10)}, w
	w = s.out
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
		s.e = &csvEnc{w: w, c: o.CSV, safe: !o.RawFormulas, noHead: o.NoHeader, null: null, mixed: o.Dialect == "sqlite"}
	case "json":
		s.e = &jsonEnc{w: w, bq: o.Dialect == "bigquery"}
	case "sql":
		if o.Dialect == "partiql" {
			s.e = &partiqlEnc{w: w, table: o.Table, cols: o.Columns}
			break
		}
		d, ok := db.DialectFor(o.Dialect)
		if !ok {
			d = db.PG
		}
		s.e = &sqlEnc{w: w, d: d, o: o}
	case "xlsx":
		s.e = &xlsxEnc{w: w, f: excelize.NewFile(), name: o.Table}
	case "parquet":
		d := o.Dialect
		if x, ok := db.DialectFor(d); ok {
			d = x.Name
		}
		s.e = &parquetEnc{w: w, at: file, dialect: d, say: o.Note}
	default:
		return nil, fmt.Errorf("unknown export format %q", o.Format)
	}
	return s, nil
}

func (s *stream) add(res *db.Result) error {
	if !s.started {
		s.started = true
		s.names = s.o.Columns
		if len(s.names) == 0 {
			for _, c := range res.Columns {
				s.names = append(s.names, c.Name)
			}
		}
		types := make([]string, len(s.names))
		for i, j := range positions(res, s.names) {
			if j < 0 {
				return fmt.Errorf("no column %q", s.names[i])
			}
			types[i] = strings.ToLower(res.Columns[j].Type)
		}
		if q, ok := s.e.(*sqlEnc); ok {
			q.exact = make([]string, len(s.names))
			for i, j := range positions(res, s.names) {
				q.exact[i] = res.Columns[j].Type
			}
		}
		if err := s.e.head(s.names, types); err != nil {
			return err
		}
		s.inside = make([]bool, len(s.names))
		for i, t := range types {
			s.inside[i] = s.o.Dialect == "mongo" || s.o.Dialect == "clickhouse" && nestedCH(t)
		}
		s.hexed, s.lost = make([]int, len(s.names)), make([]int, len(s.names))
	}
	at := positions(res, s.names)
	de, docs := s.e.(docEnc)
	docs = docs && db.DocumentJSON(s.o.Dialect) && len(res.Docs) == len(res.Rows) && (len(s.o.Columns) == 0 || s.o.Format == "sql") // PartiQL picks the columns itself
	if docs {
		for i, c := range res.Columns { // a field that no document of the first page has
			if !slices.Contains(at, i) {
				s.names, at = append(s.names, c.Name), append(at, i)
				s.inside, s.hexed, s.lost = append(s.inside, s.o.Dialect == "mongo"), append(s.hexed, 0), append(s.lost, 0)
			}
		}
	}
	s.countOdd(res, at)
	if s.whole { // before the first byte, when it can still go into the header of a download
		s.sayOdd()
	}
	for k, r := range res.Rows {
		if docs { // the whole document in its own JSON: types a cell cannot show, and no null for a field it does not have
			if err := de.doc(res.Docs[k]); err != nil {
				return err
			}
			continue
		}
		vals := make([]any, len(s.names))
		for i, j := range at {
			if j >= 0 && j < len(r) {
				vals[i] = r[j]
			}
		}
		if err := s.e.row(vals); err != nil {
			return err
		}
	}
	return nil
}

// nestedCH: a ClickHouse type, in lower case, whose cells are JSON.
func nestedCH(typ string) bool {
	return slices.ContainsFunc([]string{"array(", "map(", "tuple(", "nested("}, func(p string) bool { return strings.HasPrefix(typ, p) })
}

// countOdd counts the values that JSON or an Excel cell cannot hold as they are, and in every format the ones that the driver wrote as
// JSON with hex digits in it. An SQL file has the bytes of those.
func (s *stream) countOdd(res *db.Result, at []int) {
	uni := s.o.Format == "json" || s.o.Format == "xlsx"
	if s.o.Note == nil || !uni && !slices.Contains(s.inside, true) {
		return
	}
	for _, r := range res.Rows {
		for i, j := range at {
			if j < 0 || j >= len(r) {
				continue
			}
			v := r[j]
			if d, ok := v.(docCell); ok {
				v = d.V
			}
			x, ok := v.(string)
			switch {
			case !ok:
			case s.inside[i] && db.HasNotUTF8(x):
				if _, ok := db.ClickHouseNested(res.Columns[j].Type, x); !ok || s.o.Format != "sql" {
					s.hexed[i]++
				}
			case !uni:
			case !utf8.ValidString(x):
				s.hexed[i]++
			case s.o.Format == "xlsx" && strings.ContainsFunc(x, notXML):
				s.lost[i]++
			}
		}
	}
}

// notXML: a character that no XML file can hold.
func notXML(r rune) bool {
	return r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff
}

// sayOdd names the columns that countOdd found something in.
func (s *stream) sayOdd() {
	if s.o.Note == nil {
		return
	}
	list := func(n []int) string {
		var out []string
		for i, k := range n {
			if k == 1 {
				out = append(out, s.names[i]+" (1 value)")
			} else if k > 1 {
				out = append(out, fmt.Sprintf("%s (%d values)", s.names[i], k))
			}
		}
		return strings.Join(out, ", ")
	}
	var said []string
	if l := list(s.hexed); l != "" {
		said = append(said, `Written as \x and hex digits, because the text is not UTF-8: `+l)
	}
	if l := list(s.lost); l != "" {
		said = append(said, "Control characters that an Excel cell cannot hold are replaced by \uFFFD: "+l)
	}
	if len(said) > 0 {
		s.o.Note(strings.Join(said, ". "))
	}
	s.o.Note = nil // once
}

// positions finds each name's column in res, -1 when it is not there. A join can return two columns of one name:
// the second time the name is asked for, it is the second of them.
func positions(res *db.Result, names []string) []int {
	where := map[string][]int{}
	for i, c := range res.Columns {
		where[c.Name] = append(where[c.Name], i)
	}
	at, used := make([]int, len(names)), map[string]int{}
	for i, n := range names {
		at[i] = -1
		if used[n] < len(where[n]) {
			at[i] = where[n][used[n]]
		}
		used[n]++
	}
	return at
}

// distinct numbers repeated names (id, id_2), for the formats where a name can stand only once.
func distinct(names []string) []string {
	taken := map[string]bool{}
	for _, n := range names {
		taken[n] = true
	}
	out, seen := make([]string, len(names)), map[string]bool{}
	for i, n := range names {
		out[i] = n
		for k := 2; seen[n] && taken[out[i]]; k++ {
			out[i] = fmt.Sprintf("%s_%d", n, k)
		}
		seen[n], taken[out[i]] = true, true
	}
	return out
}

// abort releases the gzip writer when an export fails part-way. The output is then incomplete (no gzip
// trailer, no closing "]"), so the caller must discard it; every caller writes a temp file and removes it on error.
func (s *stream) abort() {
	if d, ok := s.e.(interface{ discard() }); ok { // an export that failed or was cancelled part way
		d.discard()
	}
	if s.done {
		return
	}
	if s.gz != nil {
		s.gz.Close()
		s.out.Flush()
	} // else what is still in the buffer stays there: while nothing was sent, the browser can be told why the export failed
}

func (s *stream) finish() error {
	s.done = true
	if !s.started {
		if err := s.add(&db.Result{}); err != nil {
			return err
		}
	}
	s.sayOdd()
	if err := s.e.close(); err != nil {
		return err
	}
	if s.gz != nil {
		if err := s.gz.Close(); err != nil {
			return err
		}
	}
	return s.out.Flush()
}

// ---- csv ----

type csvEnc struct {
	w    io.Writer
	c    config.CSV
	safe bool // prefix formula-looking text with '

	noHead bool
	null   string
	num    []bool // exact numeric columns: they arrive as text and still take the decimal separator
	padded []bool // ClickHouse's FixedString: the NULs that the server fills a short value up with are left out, it adds them again
	mixed  bool   // SQLite: a binary column can hold a text
	bin    []bool // with mixed: the binary columns
}

// readsBinary: s is one backslash or more, then x and hex digits for whole bytes.
func readsBinary(s string) bool {
	digits, ok := strings.CutPrefix(strings.TrimLeft(s, `\`), "x")
	if !ok || s[0] != '\\' {
		return false
	}
	_, err := hex.DecodeString(digits)
	return err == nil
}

// MarkText is s, a text in a binary column, for a CSV file or the clipboard. Binary data is \x and hex digits there, so a text that reads the same gets
// one more backslash, and so does one that has several, or the import would take one away.
func MarkText(s string) string {
	if readsBinary(s) {
		return `\` + s
	}
	return s
}

// MarkedText undoes it for a cell that goes into a binary column. ok is false for a cell without the mark.
func MarkedText(s string) (text string, ok bool) {
	if strings.HasPrefix(s, `\\`) && readsBinary(s) {
		return s[1:], true
	}
	return s, false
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

func (e *csvEnc) head(cols, types []string) error {
	e.num, e.padded, e.bin = make([]bool, len(types)), make([]bool, len(types)), make([]bool, len(types))
	for i, t := range types {
		e.bin[i] = e.mixed && holdsBytes(t)
		e.num[i] = exactNumber(t)
		e.padded[i] = strings.Contains(t, "fixedstring(")
	}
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
		if s, ok := v.(string); ok && e.padded[i] {
			v = strings.TrimRight(s, "\x00")
		} else if ok && e.bin[i] {
			v = MarkText(s)
		}
		if e.safe {
			cells[i] = NeutralizeValue(v)
		} else {
			cells[i] = db.FormatValue(v)
		}
		cells[i] = csvDecimal(e.c, e.num[i], v, cells[i])
	}
	return e.write(cells)
}

// CSVDecimal is s, the text of v in a column of type typ, with the decimal separator of c.
func CSVDecimal(c config.CSV, typ string, v any, s string) string {
	return csvDecimal(c, exactNumber(strings.ToLower(typ)), v, s)
}

func csvDecimal(c config.CSV, exact bool, v any, s string) string {
	if c.Decimal == "" || !isDecimal(exact, v) {
		return s
	}
	return strings.Replace(s, ".", c.Decimal, 1)
}

// isDecimal: the cell is a number, not text that looks like one. exact: its column has decimal numbers that arrive as text.
func isDecimal(exact bool, v any) bool {
	switch x := v.(type) {
	case float64:
		return true
	case string:
		if exact {
			_, err := strconv.ParseFloat(x, 64) // a money value such as $1,234.50 stays as it is
			return err == nil || errors.Is(err, strconv.ErrRange)
		}
	}
	return false
}

// exactNumber: a lower-case type name of decimal numbers that drivers hand over as text.
func exactNumber(typ string) bool {
	for _, t := range []string{"numeric", "decimal", "number", "money"} {
		if strings.Contains(typ, t) {
			return true
		}
	}
	return false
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
	keys [][]byte // the column names as JSON strings, encoded once
	bin  []bool   // binary columns
	raw  []bool   // json/jsonb columns: their text is written as nested JSON, not as a string
	bq   bool     // BigQuery: so are its ARRAY and STRUCT columns, which arrive as JSON text
	n    int
	b    bytes.Buffer  // the row being written, reused from row to row
	enc  *json.Encoder // writes into b
}

func (e *jsonEnc) head(cols, types []string) error {
	e.raw, e.bin = make([]bool, len(types)), make([]bool, len(types))
	for i, t := range types {
		e.bin[i] = holdsBytes(t)
		e.raw[i] = strings.Contains(t, "json") || e.bq && (strings.HasPrefix(t, "array<") || strings.HasPrefix(t, "struct<"))
	}
	names := distinct(cols)
	e.keys = make([][]byte, len(names))
	for i, c := range names {
		e.keys[i], _ = json.Marshal(c)
	}
	e.enc = json.NewEncoder(&e.b)
	e.enc.SetEscapeHTML(false)
	_, err := io.WriteString(e.w, "[")
	return err
}

func (e *jsonEnc) row(vals []any) error {
	b := &e.b
	b.Reset()
	if e.n > 0 {
		b.WriteString(",")
	}
	b.WriteString("\n  {")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		b.Write(e.keys[i])
		b.WriteString(": ")
		v = db.Unicode(v)
		if s, ok := v.(string); ok && i < len(e.raw) && e.raw[i] {
			at := b.Len()
			if json.Compact(b, []byte(s)) == nil {
				continue
			}
			b.Truncate(at) // not JSON after all: written as a string below
		}
		if e.bytes(v, i < len(e.bin) && e.bin[i], vals[i]) {
			continue
		}
		switch x := jsonValue(v).(type) { // the encoder's own spelling of these, without going through it
		case nil:
			b.WriteString("null")
		case bool:
			b.WriteString(strconv.FormatBool(x))
		case int64:
			b.Write(strconv.AppendInt(b.AvailableBuffer(), x, 10))
		case uint64:
			b.Write(strconv.AppendUint(b.AvailableBuffer(), x, 10))
		default:
			if err := e.enc.Encode(x); err != nil {
				return err
			}
			b.Truncate(b.Len() - 1) // the line break Encode ends with
		}
	}
	b.WriteString("}")
	e.n++
	_, err := e.w.Write(b.Bytes())
	return err
}

// BinaryTypes are parts of the names of the types that hold bytes.
var BinaryTypes = []string{"blob", "binary", "bytea", "bytes", "image", "raw"}

// holdsBytes: typ, in lower case, is one of them.
func holdsBytes(typ string) bool {
	return slices.ContainsFunc(BinaryTypes, func(p string) bool { return strings.Contains(typ, p) })
}

// Bytes are written as \x and hex digits, and a text can read the same. How the first two characters are escaped says which it
// was; to any other reader of JSON all of them are the same string. A binary value in a binary column has no such mark ("\\x00ff"):
// there it is what one expects.
const (
	jsonBinary  = `"\u005cx`  // binary data in a column of another type (SQLite)
	jsonNotUTF8 = db.NotUTF8  // the bytes of a text that is not UTF-8
	jsonLooksSo = `"\\\u0078` // no bytes: the text itself reads \x…
)

// bytes writes v if it needs one of these marks. was is the value before db.Unicode.
func (e *jsonEnc) bytes(v any, bin bool, was any) bool {
	switch x := v.(type) {
	case []byte:
		_, text := was.(string)
		if !text && (bin || db.IsNull(v)) {
			return false
		}
		if text {
			e.b.WriteString(jsonNotUTF8)
		} else {
			e.b.WriteString(jsonBinary)
		}
		e.b.Write(hex.AppendEncode(e.b.AvailableBuffer(), x))
	case string:
		digits, ok := strings.CutPrefix(x, `\x`)
		if !ok {
			return false
		}
		if _, err := hex.DecodeString(digits); err != nil {
			return false
		}
		e.b.WriteString(jsonLooksSo)
		e.b.WriteString(digits)
	default:
		return false
	}
	e.b.WriteByte('"')
	return true
}

// JSONBytes reads a string of a JSON file, as it stands there, that has one of the marks: its bytes and what they were, MixedText
// or MixedBinary.
func JSONBytes(raw []byte) (b []byte, was byte, ok bool) {
	if !bytes.HasPrefix(raw, []byte(`"\`)) { // nearly every value
		return nil, 0, false
	}
	s := strings.TrimSuffix(string(raw), `"`)
	for _, mark := range []string{jsonBinary, jsonNotUTF8, jsonLooksSo} {
		digits, found := strings.CutPrefix(s, mark)
		if !found {
			continue
		}
		b, err := hex.DecodeString(digits)
		switch mark {
		case jsonBinary:
			return b, MixedBinary, err == nil
		case jsonLooksSo:
			b = []byte(`\x` + digits)
		}
		return b, MixedText, err == nil
	}
	return nil, 0, false
}

func (e *jsonEnc) doc(text string) error {
	sep := "\n  "
	if e.n > 0 {
		sep = ",\n  "
	}
	e.n++
	_, err := io.WriteString(e.w, sep+text)
	return err
}

func (e *jsonEnc) close() error {
	_, err := io.WriteString(e.w, "\n]\n")
	return err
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
	w     io.Writer
	d     db.Dialect
	o     Options
	ins   string
	end   string
	types []string          // in lower case
	exact []string          // as the server spells them
	seq   []string          // postgres, set by Table: serial/identity columns whose sequence is moved past the data
	left  []string          // set by Table: INVISIBLE columns that the file does not hold
	hist  bool              // set by Table: a temporal table of SQL Server, which is not dropped while the server keeps its history
	keep  bool              // set by Table: the rows carry values of a column the server numbers itself
	shown map[string]string // set by Table: the types of the columns that are only shown (db.Column.Shown), by name
	names []string
}

// columns is the list to export: want (empty = all) without the columns the server computes, which an INSERT
// cannot set. It also notes the serial and identity columns.
func (e *sqlEnc) columns(cols []db.Column, want []string) ([]string, error) {
	computed := map[string]bool{}
	var out []string
	for _, c := range cols {
		computes := c.Generated() || e.d.Name == "mssql" && (c.Type == "timestamp" || c.Type == "rowversion")
		if c.Invisible && !c.Unreadable() && (computes || !slices.Contains(want, c.Name)) {
			e.left = append(e.left, c.Name)
		}
		if computes {
			computed[c.Name] = true
			e.hist = e.hist || e.d.Name == "mssql" && strings.HasPrefix(c.Extra, "GENERATED ALWAYS AS ROW ")
			continue
		}
		if c.Invisible && !slices.Contains(want, c.Name) {
			continue
		}
		if len(want) == 0 || slices.Contains(want, c.Name) {
			e.keep = e.keep || c.AlwaysIdentity()
		}
		if c.Shown != "" {
			if e.shown == nil {
				e.shown = map[string]string{}
			}
			e.shown[c.Name] = c.Type
		}
		if x, _ := c.Own(); e.d.Name == "postgres" && (x == "serial" || strings.HasSuffix(x, "AS IDENTITY")) {
			e.seq = append(e.seq, c.Name)
		}
		out = append(out, c.Name)
	}
	if len(computed) == 0 {
		return want, nil
	}
	if len(want) > 0 {
		out = slices.DeleteFunc(slices.Clone(want), func(n string) bool { return computed[n] })
	}
	if len(out) == 0 {
		return nil, errors.New("only generated columns are selected, and an INSERT cannot set those: pick another column or format")
	}
	return out, nil
}

func (e *sqlEnc) head(cols, types []string) error {
	e.types, e.names = types, cols
	q := make([]string, len(cols))
	for i, c := range distinct(cols) {
		q[i] = e.d.Quote(c)
	}
	t := e.d.QualifiedName(db.ObjRef{Schema: e.o.Schema, Name: e.o.Table})
	override := ""
	e.ins, e.end = "", ");\n"
	if e.keep {
		switch e.d.Name {
		case "postgres":
			override = " OVERRIDING SYSTEM VALUE"
		case "mssql": // no ; in between: the setting belongs to a connection, and one statement never changes it half way
			e.ins, e.end = "SET IDENTITY_INSERT "+t+" ON ", ") SET IDENTITY_INSERT "+t+" OFF;\n"
		}
	}
	e.ins += fmt.Sprintf("INSERT INTO %s (%s)%s VALUES (", t, strings.Join(q, ", "), override)
	if len(e.left) > 0 {
		if _, err := fmt.Fprintf(e.w, "-- %s columns, not in this file: %s\n", HiddenWord(e.d.Name), strings.NewReplacer("\n", " ", "\r", " ").Replace(strings.Join(e.left, ", "))); err != nil {
			return err
		}
	}
	if e.o.zero {
		if _, err := io.WriteString(e.w, db.KeepZero+";\n"); err != nil {
			return err
		}
	}
	if e.o.Drop {
		if e.hist {
			if _, err := fmt.Fprintf(e.w, "IF OBJECTPROPERTY(OBJECT_ID(%s), 'TableTemporalType') = 2 ALTER TABLE %s SET (SYSTEM_VERSIONING = OFF);\n", e.d.Literal(t), t); err != nil {
				return err
			}
		}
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
		if e.d.Name == "oracle" && e.types[i] == "anydata" && !db.IsNull(v) {
			return fmt.Errorf("column %d is an ANYDATA, whose values cannot be written as SQL: leave the column out", i+1)
		}
		if t := e.shown[e.names[i]]; t != "" && !db.IsNull(v) {
			return fmt.Errorf("column %s is of type %s, whose values cannot be written as SQL: leave the column out", e.names[i], t)
		}
		if s, ok := v.(string); ok && e.d.Name == "clickhouse" && i < len(e.exact) {
			if x, ok := db.ClickHouseNested(e.exact[i], s); ok {
				lits[i] = string(x)
				continue
			}
		}
		lits[i] = e.lit(v, e.types[i])
	}
	if e.d.Name == "oracle" {
		if b := e.oracleBlock(vals, lits); b != "" {
			_, err := io.WriteString(e.w, b)
			return err
		}
	}
	_, err := io.WriteString(e.w, e.ins+strings.Join(lits, ", ")+e.end)
	return err
}

// lit is Dialect.Literal (display-only) fixed up for special floats and times. typ is the column's type.
func (e *sqlEnc) lit(v any, typ string) string {
	if e.d.Name == "bigquery" {
		if x, ok, _ := db.BigQueryLiteral(typ, v); ok {
			return x
		}
	}
	zoned := e.d.Name == "oracle" && (strings.Contains(typ, "time zone") || strings.HasPrefix(typ, "timestamptz"))
	switch x := v.(type) {
	case string:
		if e.d.Name == "oracle" && typ == "bfile" && strings.HasPrefix(x, "BFILENAME('") { // as the driver spells one
			return x
		}
		if zoned {
			return "TIMESTAMP " + e.d.Literal(x)
		}
		if e.d.Name == "oracle" { // text is read with the session's decimal character
			if n, ok := db.OracleDecimal(strings.ToUpper(typ), x); ok {
				return n
			}
		}
		if e.d.Name == "athena" { // Trino converts no text by itself
			switch t, _, _ := strings.Cut(typ, "("); t {
			case "decimal", "date", "timestamp":
				return strings.ToUpper(t) + " " + e.d.Literal(x)
			}
		}
		if e.d.Name == "clickhouse" { // it reads no JSON as an array or a map
			if x, ok := db.ClickHouseContainer(typ, x); ok {
				return x
			}
		}
		if e.d.Name == "duckdb" {
			if x, ok := db.DuckDBNested(typ, x); ok {
				return string(x)
			}
		}
		if e.d.Name == "cql" {
			return cqlText(typ, e.d.Literal(x), x)
		}
	case float64:
		switch {
		case e.d.Name == "cql" && (math.IsNaN(x) || math.IsInf(x, 0)): // a word, not a string
			return strings.Trim(strings.Replace(fmt.Sprint(x), "Inf", "Infinity", 1), "+")
		case e.d.Name == "athena" && math.IsNaN(x):
			return "nan()"
		case e.d.Name == "athena" && math.IsInf(x, 1):
			return "infinity()"
		case e.d.Name == "athena" && math.IsInf(x, -1):
			return "-infinity()"
		case math.IsNaN(x):
			return "'NaN'"
		case math.IsInf(x, 1):
			return "'Infinity'"
		case math.IsInf(x, -1):
			return "'-Infinity'"
		}
	case time.Time:
		if e.d.Name == "oracle" { // a plain string is read with the session's NLS format; a DATE column takes this too
			layout := "2006-01-02 15:04:05.999999999"
			if zoned {
				layout += " -07:00"
			}
			return "TIMESTAMP '" + x.Format(layout) + "'"
		}
		return "'" + x.Format(e.timeLayout(x, typ)) + "'"
	}
	return e.d.Literal(v)
}

var cqlBare = regexp.MustCompile(`^[-+0-9A-Za-zµ.]+$`)

// cqlText writes a value that the grid holds as text. CQL converts no string to a number, a uuid or a duration, and a
// collection, tuple, user type or vector has its JSON text, which fromJson() reads.
func cqlText(typ, quoted, x string) string {
	switch typ = strings.ToLower(typ); typ {
	case "decimal", "varint", "uuid", "timeuuid", "duration":
		if cqlBare.MatchString(x) {
			return x
		}
	case "", "text", "varchar", "ascii", "inet", "date", "time", "timestamp":
	default:
		if json.Valid([]byte(x)) {
			return "fromJson(" + quoted + ")"
		}
	}
	return quoted
}

// timeLayout is how the engine spells a time of a column of type typ. MySQL and ClickHouse refuse the T and Z of
// RFC 3339, and SQLite keeps whatever text it is given, so there it has to be the usual one.
func (e *sqlEnc) timeLayout(t time.Time, typ string) string {
	digits := ".999999999"
	switch e.d.Name {
	case "mysql":
		digits = ".999999"
	case "sqlite":
		if _, off := t.Zone(); off != 0 {
			digits += "-07:00"
		}
	case "clickhouse":
		typ = strings.TrimPrefix(typ, "nullable(")
	case "cql":
		return "2006-01-02 15:04:05.000-0700"
	default:
		return time.RFC3339Nano
	}
	if typ == "date" && e.d.Name != "sqlite" || strings.HasPrefix(typ, "date)") || strings.HasPrefix(typ, "date32") {
		return "2006-01-02"
	}
	return "2006-01-02 15:04:05" + digits
}

// close moves each serial/identity sequence past the inserted ids (like pg_dump), so the next insert works, and ends what head began.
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
	if e.o.zero {
		if _, err := io.WriteString(e.w, db.KeepZeroEnd+";\n"); err != nil {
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
	cols  []string
	num   []bool      // exact numeric columns: they arrive as text, see number
	style map[int]int // the style that shows so many decimals
	n     int
}

// xlsxMaxInt is the largest whole number Excel keeps exactly (15 digits); a longer one is written as text.
const xlsxMaxInt = 999_999_999_999_999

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

var plainDecimal = regexp.MustCompile(`^-?(?:0|[1-9]\d*|(?:0|[1-9]\d*)?\.\d+)$`)

// number is the cell for the text of an exact number, which shows as many decimals as the text has. ok is false when Excel
// would change the value, as it keeps 15 digits: that one stays text.
func (e *xlsxEnc) number(s string) (cell excelize.Cell, ok bool, err error) {
	if !plainDecimal.MatchString(s) {
		return cell, false, nil
	}
	whole, dec, _ := strings.Cut(strings.TrimPrefix(s, "-"), ".")
	if digits := strings.TrimLeft(whole+strings.TrimRight(dec, "0"), "0"); len(digits) > 15 || len(dec) > 30 { // 30: the decimals a number format can have
		return cell, false, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return cell, false, nil
	}
	cell.Value = f
	if len(dec) > 0 {
		id, known := e.style[len(dec)]
		if !known {
			format := "0." + strings.Repeat("0", len(dec))
			if id, err = e.f.NewStyle(&excelize.Style{CustomNumFmt: &format}); err != nil {
				return cell, false, err
			}
			e.style[len(dec)] = id
		}
		cell.StyleID = id
	}
	return cell, true, nil
}

func (e *xlsxEnc) head(cols, types []string) error {
	e.cols, e.num, e.style = cols, make([]bool, len(cols)), map[int]int{}
	for i := range min(len(cols), len(types)) {
		e.num[i] = exactNumber(types[i])
	}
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
		switch x := db.Unicode(v).(type) {
		case nil:
		case int64:
			if out[i] = x; x > xlsxMaxInt || x < -xlsxMaxInt {
				out[i] = strconv.FormatInt(x, 10)
			}
		case uint64:
			if out[i] = x; x > xlsxMaxInt {
				out[i] = strconv.FormatUint(x, 10)
			}
		case float64, bool, string:
			out[i] = x
		default:
			if !db.IsNull(v) {
				out[i] = db.FormatValue(x)
			}
		}
		if s, ok := out[i].(string); ok && i < len(e.num) && e.num[i] {
			if cell, ok, err := e.number(s); err != nil {
				return err
			} else if ok {
				out[i] = cell
			}
		}
		if s, ok := out[i].(string); ok && len(s) > excelize.TotalCellChars {
			if n := len(utf16.Encode([]rune(s))); n > excelize.TotalCellChars { // excelize would cut it without a word
				return fmt.Errorf("column %q of row %d has %d characters and an Excel cell holds at most %d: export as CSV or Parquet, or leave the column out", e.cols[i], e.n, n, excelize.TotalCellChars)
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

// SplitExt splits a path before its extension, where .csv.gz is one.
func SplitExt(path string) (base, ext string) {
	for _, e := range []string{".csv.gz", ".json.gz", ".sql.gz"} {
		if strings.HasSuffix(path, e) {
			return strings.TrimSuffix(path, e), e
		}
	}
	ext = filepath.Ext(path)
	return strings.TrimSuffix(path, ext), ext
}

// CutName is the name of a file that holds only the first n rows of a query: out.csv, 300 -> out-first-300-rows.csv.
func CutName(name string, n int) string {
	base, ext := SplitExt(name)
	return fmt.Sprintf("%s-first-%d-rows%s", base, n, ext)
}

// CutNote is what is said of such a file.
func CutNote(n int) string {
	return fmt.Sprintf("Only the first %d rows are exported: the query returns more.", n)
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
