package web

import (
	"context"
	"io"
	"manydb/internal/db"
	"manydb/internal/export"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// download makes api() answer with a file instead of JSON.
type download struct {
	name  string
	data  []byte
	ctype string // "" = application/octet-stream
}

type exportReq struct {
	Mode      string // "table" (the whole table, filters honoured) | "page" (one loaded page) | "query" (a read-only statement)
	Ref       db.ObjRef
	Filters   db.FilterSet
	Sort      []db.Sort
	Limit     int // page and query: like exec, 0 = the connection's row limit, <0 = none
	Offset    int
	At        string // page: as for /rows, the page that was asked for with it
	Text      string
	ResultID  string // query: the server's copy of an editable result, exported as it is instead of running the statement again
	Loaded    int    // query: the rows the client shows, Load more included; the file holds as many, whatever the row limit
	Format    string
	Gzip      bool
	Structure bool
	Drop      bool
	Columns   []string
	Invisible bool    // table mode: with the INVISIBLE columns (see db.Column)
	Job       bool    // table mode: run in the background, see exportJob
	NullAs    *string // CSV: text written for NULL (default [csv] null_as)
	LineBreak *string // CSV: line break in the file (default [csv] line_break)
	FileName  string  // a [export] filename pattern ({table} {date} ...); "" = the configured one. JSON "filename" (any case)
	Header    *bool   // CSV: header row; nil = [export] header
	NullAsS   *string `json:"null_as"` // same as NullAs, the older snake_case spelling
}

// export writes the file into the response as it is produced (a whole table is paged through
// export.Table, never held in memory). A page export is bounded by the row limit, a query export by it or by the rows loaded.
// With Job set a table export runs in the background into a temp file, with progress on the job
// (poll it or GET .../jobs/{jid}/events) and the finished file at GET .../jobs/{jid}/file.
func (s *Server) export(ss *session, r *http.Request) (any, error) {
	var req exportReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	switch req.Format {
	case "csv", "json", "sql", "xlsx", "parquet":
	default:
		return nil, bad("unknown export format %q", req.Format)
	}
	if (req.Structure || req.Drop) && req.Format != "sql" {
		return nil, bad("structure and drop are only available for a SQL export")
	}
	if req.Offset < 0 {
		return nil, bad("offset must not be negative")
	}
	sess, cfg := ss.o.Sess, s.cfg() // the settings as they are now: the export dialog shows the same ones
	o := export.Options{
		Format: export.Format(req.Format), CSV: cfg.CSV, Columns: req.Columns, Invisible: req.Invisible, Gzip: req.Gzip && !export.Binary(export.Format(req.Format)),
		Table: req.Ref.Name, Dialect: sess.Caps().Lexer(), Structure: req.Structure && req.Format == "sql", Drop: req.Drop && req.Format == "sql",
	}
	if o.Table == "" {
		o.Table = "result"
	}
	if err := export.Check(o); err != nil {
		return nil, bad("%v", err)
	}
	if req.NullAsS != nil {
		req.NullAs = req.NullAsS
	}
	if req.NullAs != nil {
		o.CSV.NullAs = *req.NullAs
	}
	o.NoHeader = !cfg.Export.Header
	if req.Header != nil {
		o.NoHeader = !*req.Header
	}
	if req.LineBreak != nil {
		o.CSV.LineBreak = *req.LineBreak
	}
	o.Note = func(n string) { noteHeader(rw(r), n) }
	ctx, cancel := ss.ctx(r)
	defer cancel()
	var write func(io.Writer) error
	var err error
	if o.Structure && req.Ref.Name == "" {
		return nil, bad("the structure needs a table")
	}
	if req.Ref.Name != "" {
		if o, err = export.ForTable(ctx, sess, req.Ref, o); err != nil {
			return nil, bad("%v", err)
		}
	}
	cut := 0 // query: the file holds this many rows and the query returns more
	switch req.Mode {
	case "table":
		if req.Ref.Name == "" {
			return nil, bad("ref.name is required")
		}
		if req.Job {
			return s.exportJob(ss, req, o)
		}
		write = func(w io.Writer) error { return export.Table(ctx, sess, req.Ref, req.Filters, o, w, nil) }
	case "page":
		if req.Ref.Name == "" {
			return nil, bad("ref.name is required")
		}
		limit := ss.clampLimit(req.Limit)
		var res *db.Result
		if res, err = db.ReadPage(ctx, sess, db.RowQuery{ObjRef: req.Ref, Filters: req.Filters, Sort: req.Sort, Limit: limit, Offset: req.Offset, At: db.ParsePageKey(req.At)}); err == nil {
			write = func(w io.Writer) error { return export.Write(w, res, o) }
		}
	case "query":
		if c, _ := ss.result(req.ResultID); req.ResultID != "" && c != nil && c.stmt == req.Text && req.Loaded > 0 && len(c.res.Rows) >= req.Loaded {
			res := *c.res
			res.Rows = res.Rows[:req.Loaded]
			if c.res.Truncated || len(c.res.Rows) > req.Loaded {
				cut = req.Loaded
			}
			write = func(w io.Writer) error { return export.Write(w, &res, o) }
			break
		}
		dialect := sess.Caps().Lexer()
		st := db.Split(dialect, req.Text)
		// running it again must not change anything: only read-only statements are exported
		if len(st) != 1 || !db.IsReadOnly(dialect, st[0].Text) {
			return nil, bad("only a single read-only statement can be exported")
		}
		limit := ss.clampLimit(req.Limit)
		if req.Loaded > 0 { // the client has fetched this many rows already, page by page
			limit = req.Loaded
		}
		var res *db.Result
		if res, err = sess.Exec(ctx, st[0].Text, limit); err == nil {
			if !res.HasRows {
				return nil, bad("the statement returned no rows")
			}
			if res.Truncated {
				cut = len(res.Rows)
			}
			write = func(w io.Writer) error { return export.Write(w, res, o) }
		}
	default:
		return nil, bad("unknown export mode %q", req.Mode)
	}
	if err != nil {
		return nil, bad("%v", err)
	}
	name := req.fileName(ss, o)
	if cut > 0 {
		rw(r).Header().Set("X-Manydb-Cut", strconv.Itoa(cut)) // the page says so
		if strings.TrimSpace(req.FileName) == "" {
			name = export.CutName(name, cut)
		}
	}
	if err := sendFile(rw(r), name, "application/octet-stream", write); err != nil {
		return nil, bad("%v", err)
	}
	return streamed{}, nil
}

// fileName is the name the file is offered as: the one typed, else the [export] filename pattern.
func (req exportReq) fileName(ss *session, o export.Options) string {
	return ss.exportName(strings.TrimSpace(req.FileName), o.Table, export.Ext(o))
}

func (s *Server) exportJob(ss *session, req exportReq, o export.Options) (any, error) {
	if err := ss.jobSlot(); err != nil {
		return nil, err
	}
	if err := ss.reserve(0); err != nil { // an export's size is unknown until it ends: refuse when already full
		return nil, err
	}
	f, err := os.CreateTemp("", "manydb-export-*")
	if err != nil {
		return nil, err
	}
	j := &job{kind: "export", title: "Export " + req.Ref.Name, file: f.Name(), fileName: req.fileName(ss, o)}
	o.Note = j.noted
	id := ss.startJob(j, func(ctx context.Context) error {
		err := export.Table(ctx, ss.o.Sess, req.Ref, req.Filters, o, f, func(n int64) {
			j.mu.Lock()
			j.rows = n
			j.mu.Unlock()
		})
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(f.Name())
			j.mu.Lock()
			j.file = ""
			j.mu.Unlock()
		}
		return err
	})
	return map[string]any{"job": id}, nil
}

// wasCut notes that the file holds only the first n rows of its query: in its name, for the page and in the jobs centre.
func (j *job) wasCut(n int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.cut, j.fileName = n, export.CutName(j.fileName, n)
	j.out.Add(export.CutNote(n))
}

// noted keeps what the export says of its file (export.Options.Note), for the download and in the jobs centre.
func (j *job) noted(n string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.note != "" {
		j.note += ". "
	}
	j.note += n
	j.out.Add(n)
}

// noteHeader sends such a note with the file: the page says it. A header holds ASCII only.
func noteHeader(w http.ResponseWriter, n string) {
	if n != "" {
		if had, _ := url.PathUnescape(w.Header().Get("X-Manydb-Note")); had != "" {
			n = had + ". " + n
		}
		w.Header().Set("X-Manydb-Note", url.PathEscape(n))
		w.Header().Set(http.TrailerPrefix+"X-Manydb-Note", url.PathEscape(n)) // for a table that is on its way already
	}
}

func (j *job) removeFile() {
	if j.file != "" {
		os.Remove(j.file)
	}
}

// snapFile is the download name, only for a job that has a temp file to serve.
func snapFile(j *job) string {
	if j.file == "" {
		return ""
	}
	return j.fileName
}

func (j *job) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	hits := j.hits
	if hits == nil {
		hits = []hitJSON{}
	}
	return map[string]any{"done": j.done, "error": j.err, "rows": j.rows, "batches": j.batches, "total": j.total, "cut": j.cut, "checked": j.checked, "hits": hits, "lines": j.out.Lines(), "paused": j.paused != nil && j.paused.Load(), "kind": j.kind, "title": j.title, "file": snapFile(j), "download": j.done && j.err == "" && j.file != ""}
}

func mimeAttachment(name string) string {
	return mime.FormatMediaType("attachment", map[string]string{"filename": name})
}

// exportName expands a file name pattern (default [export] filename; {connection} {database} {table} {tag}
// {date} {time}) with export.Filename and adds the extension unless the pattern already ends with it.
func (ss *session) exportName(pattern, table, ext string) string {
	if pattern == "" {
		pattern = ss.srv.cfg().Export.Filename
	}
	if pattern == "" {
		pattern = "{table}-{date}"
	}
	name := export.Filename(pattern, map[string]string{"connection": ss.name(), "database": ss.o.Sess.CurrentDatabase(), "table": table, "tag": ss.conn.Tag})
	if strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(ext)) {
		return name
	}
	return name + "." + ext
}
