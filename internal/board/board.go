// Package board is the metrics board: TOML files of parameterised query panels.
package board

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/share"
)

type Var struct {
	Name, Label, Default string
	Options              []string
}

type Panel struct {
	Title, Kind, Query, Chart string
	Target                    string   `toml:"target,omitempty"`                           // kind "button": the panel title it runs when clicked
	RefreshOn                 string   `toml:"refresh_on,omitempty"`                       // re-run this panel when the named panel runs or its button is clicked
	Table                     string   `toml:"table,omitempty"`                            // kind "import": the import wizard's target table
	Var                       string   `toml:"var,omitempty" json:"var,omitempty"`         // kind input/dropdown: the $var it sets
	Options                   []string `toml:"options,omitempty" json:"options,omitempty"` // kind dropdown: fixed list; empty + Query = first column of the query
	Format                    string   `toml:"format,omitempty" json:"format,omitempty"`   // kind exporter: csv|json|sql|excel
	Default                   string   `toml:"default,omitempty" json:"default,omitempty"`
}

type Board struct {
	Name        string
	RefreshSecs int     `toml:"refresh_secs"`
	Connection  string  `toml:"connection"` // run on this connection instead of the one the board is opened from; "" = the current one
	Vars        []Var   `toml:"var"`
	Panels      []Panel `toml:"panel"`
	Path        string  `toml:"-"`
	Shared      bool    `toml:"-"` // from a shared folder: read-only, and Name starts with the folder's
	Err         error   `toml:"-"`
}

type PanelResult struct {
	Panel  Panel
	Result *db.Result
	Series db.ChartSeries
	Number string
	Err    error
}

var (
	sharedMu   sync.RWMutex
	sharedDirs []string
)

// SetSharedDirs says which shared folders ([queries] shared_dirs) List looks for boards in, besides Dir.
func SetSharedDirs(dirs []string) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	sharedDirs = slices.Clone(dirs)
}

func Dir() string { return filepath.Join(config.DataDir(), "boards") }

func Load(path string) (Board, error) {
	b := Board{Path: path}
	if _, err := toml.DecodeFile(path, &b); err != nil {
		return Board{}, err
	}
	if strings.TrimSpace(b.Name) == "" { // left out in a file written by hand
		b.Name = strings.TrimSuffix(filepath.Base(path), ".toml")
	}
	return b, nil
}

// List parses every *.toml in Dir, then those in the boards folder of each shared folder; a bad file becomes a Board
// named after the file with Err set.
func List() ([]Board, error) {
	files, err := filepath.Glob(filepath.Join(Dir(), "*.toml"))
	if err != nil {
		return nil, err
	}
	var out []Board
	for _, f := range files {
		b, err := Load(f)
		if err != nil {
			b = Board{Name: filepath.Base(f), Path: f, Err: err}
		}
		out = append(out, b)
	}
	sharedMu.RLock()
	dirs := sharedDirs
	sharedMu.RUnlock()
	for _, d := range dirs {
		es, _ := os.ReadDir(filepath.Join(d, share.BoardsDir)) // no such folder: it shares no boards
		for _, e := range es {
			f := filepath.Join(d, share.BoardsDir, e.Name())
			if e.IsDir() || filepath.Ext(f) != ".toml" || !share.Inside(d, f) {
				continue
			}
			b, err := Load(f)
			if err != nil {
				b = Board{Name: e.Name(), Err: err}
			}
			b.Path, b.Shared, b.Name = f, true, filepath.Base(d)+"/"+b.Name
			out = append(out, b)
		}
	}
	return out, nil
}

// OwnName is the board's name without the shared folder in front.
func (b Board) OwnName() string {
	if _, n, ok := strings.Cut(b.Name, "/"); ok && b.Shared {
		return n
	}
	return b.Name
}

// ErrShared refuses a change to a board of a shared folder.
var ErrShared = errors.New("a shared board is read-only: duplicate it and change the copy")

// Publish writes the board into the shared folder dir. An existing file is share.ErrExists unless overwrite is set.
func Publish(dir string, b Board, overwrite bool) error {
	n, err := b.fileName()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(b); err != nil {
		return err
	}
	return share.Write(dir, share.BoardsDir+"/"+n, buf.Bytes(), overwrite)
}

func (b Board) fileName() (string, error) {
	n := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == 0 {
			return '_'
		}
		return r
	}, b.Name)
	if n == "" || n == "." || n == ".." {
		return "", fmt.Errorf("board needs a usable name")
	}
	return n + ".toml", nil
}

// Save writes b to b.Path, or <Dir>/<name>.toml when Path is empty. It works on a copy; use b.Save to
// have the chosen Path recorded in the caller's board.
func Save(b Board) error { return b.Save() }

// Save writes b to b.Path, or <Dir>/<name>.toml when Path is empty (and records it in b).
func (b *Board) Save() error {
	if b.Shared {
		return ErrShared
	}
	if rel, err := filepath.Rel(Dir(), b.Path); b.Path != "" && (err != nil || strings.HasPrefix(rel, "..")) {
		b.Path = "" // a Path outside the boards dir is not ours to write
	}
	if b.Path == "" {
		n, err := b.fileName()
		if err != nil {
			return err
		}
		b.Path = filepath.Join(Dir(), n)
		if _, err := os.Stat(b.Path); err == nil {
			return fmt.Errorf("board %q already exists", strings.TrimSuffix(n, ".toml"))
		}
	}
	if err := os.MkdirAll(filepath.Dir(b.Path), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(b); err != nil {
		return err
	}
	return config.WriteFileAtomic(b.Path, buf.Bytes())
}

// Run executes every panel with vars bound; one panel failing does not stop the others.
func Run(ctx context.Context, sess db.Session, b Board, vals map[string]string, limit int) []PanelResult {
	known := bindVars(b, vals)
	dialect := sess.Caps().Lexer()
	out := make([]PanelResult, 0, len(b.Panels))
	for _, p := range b.Panels {
		if SkipKind(p.Kind) { // the UIs handle these
			continue
		}
		out = append(out, runPanel(ctx, sess, p, known, dialect, limit))
	}
	return out
}

// query is the statement the panel runs, by itself or for the UI that acts on it; "" = none.
func (p Panel) query() string {
	switch p.Kind {
	case "button", "import", "input":
		return ""
	case "dropdown":
		if len(p.Options) > 0 {
			return ""
		}
	}
	return strings.TrimSpace(p.Query)
}

// NewQueries are the panels with a query that old does not have: what a save has to check. The others stay as they are,
// so a board file with a panel that is refused can still be renamed or added to.
func NewQueries(panels, old []Panel) []Panel {
	var out []Panel
	for _, p := range panels {
		if q := p.query(); q != "" && !slices.ContainsFunc(old, func(o Panel) bool { return o.query() == q }) {
			out = append(out, p)
		}
	}
	return out
}

// CheckReads refuses the panels whose query a run would refuse, so that they are not saved. lexer is the one of the
// session the board runs on.
func CheckReads(lexer string, panels ...Panel) error {
	for _, p := range panels {
		if q := p.query(); q != "" && !db.IsReadOnly(lexer, q) {
			return fmt.Errorf("panel %q is not read-only; boards only run read-only queries", p.Title)
		}
	}
	return nil
}

// SkipKind is whether panels of kind k have no result of their own: Run leaves them to the UIs.
func SkipKind(k string) bool {
	switch k {
	case "button", "import", "input", "dropdown", "exporter":
		return true
	}
	return false
}

// ExportPanel runs p's query with vals bound like Run does, without the chart step, so the exporter gets raw rows.
func ExportPanel(ctx context.Context, sess db.Session, b Board, p Panel, vals map[string]string, limit int) (*db.Result, error) {
	r := PanelResult{Panel: p}
	r.Panel.Kind = "table"
	r.run(ctx, sess, bindVars(b, vals), sess.Caps().Lexer(), limit)
	return r.Result, r.Err
}

// ExportLimit is how many rows an exporter panel reads into memory, in both UIs.
var ExportLimit = 100000

// ExportRows is ExportPanel for a file: up to ExportLimit rows, whatever the row limit of the connection is. Truncated says
// for certain whether the query returns more, and then the file must say so.
func ExportRows(ctx context.Context, sess db.Session, b Board, p Panel, vals map[string]string) (*db.Result, error) {
	res, err := ExportPanel(ctx, sess, b, p, vals, ExportLimit+1) // one more than wanted tells a full result from a cut one
	if err == nil && res != nil && len(res.Rows) > ExportLimit {
		res.Rows, res.Truncated = res.Rows[:ExportLimit], true
		res.Docs = res.Docs[:min(len(res.Docs), ExportLimit)]
	}
	return res, err
}

// DropdownLimit caps the options a query-backed dropdown loads. Exactly this many options means the list was
// cut short, and the UIs should say so.
const DropdownLimit = 5000

// DropdownOptions returns the fixed Options, or the first column of the (read-only) Query.
// truncated is true when the query returned DropdownLimit rows (counted before NULLs are skipped).
func DropdownOptions(ctx context.Context, sess db.Session, b Board, p Panel, vals map[string]string) (opts []string, truncated bool, err error) {
	if len(p.Options) > 0 || strings.TrimSpace(p.Query) == "" {
		return p.Options, false, nil
	}
	res, err := ExportPanel(ctx, sess, b, p, vals, DropdownLimit)
	if err != nil {
		return nil, false, err
	}
	var out []string
	for _, row := range res.Rows {
		if len(row) == 0 || db.IsNull(row[0]) { // NULL is not an option: it would bind the text "<nil>"
			continue
		}
		out = append(out, db.FormatValue(row[0]))
	}
	return out, len(res.Rows) >= DropdownLimit, nil
}

func bindVars(b Board, vals map[string]string) map[string]string {
	known := map[string]string{}
	for _, v := range b.Vars {
		known[v.Name] = v.Default
	}
	for _, p := range b.Panels { // input/dropdown panels declare their own var
		if p.Var != "" {
			if _, dup := known[p.Var]; !dup {
				known[p.Var] = p.Default
			}
		}
	}
	for k, v := range vals {
		if _, ok := known[k]; ok { // only declared vars bind, so a stray key cannot rewrite a query
			known[k] = v
		}
	}
	return known
}

func runPanel(ctx context.Context, sess db.Session, p Panel, known map[string]string, dialect string, limit int) PanelResult {
	r := PanelResult{Panel: p}
	r.run(ctx, sess, known, dialect, limit)
	return r
}

// RunPanel runs one panel of b with vals bound like Run does.
func RunPanel(ctx context.Context, sess db.Session, b Board, p Panel, vals map[string]string, limit int) PanelResult {
	return runPanel(ctx, sess, p, bindVars(b, vals), sess.Caps().Lexer(), limit)
}

// Dependents returns the panels that refresh when the panel titled title runs.
func Dependents(b Board, title string) []Panel {
	var out []Panel
	for _, p := range b.Panels {
		if p.RefreshOn == title {
			out = append(out, p)
		}
	}
	return out
}

func (r *PanelResult) run(ctx context.Context, sess db.Session, vals map[string]string, dialect string, limit int) {
	if !db.IsReadOnly(dialect, r.Panel.Query) {
		r.Err = fmt.Errorf("panels must be read-only")
		return
	}
	q := r.Panel.Query
	if dialect == "mongo" { // $match, $group... are operators there, so nothing is bound; refuse rather than run a literal "$var"
		for n := range vals {
			if regexp.MustCompile(`\$` + regexp.QuoteMeta(n) + `\b`).MatchString(q) {
				r.Err = fmt.Errorf("variable $%s cannot be bound in a mongo panel", n)
				return
			}
		}
	} else {
		for _, n := range db.Params(q, "dollar", dialect) {
			if _, ok := vals[n]; !ok {
				r.Err = fmt.Errorf("unknown variable $%s", n)
				return
			}
		}
		bound, err := db.BindRun([]db.Stmt{{Text: q}}, "dollar", vals, dialect, db.ParamTypesFor(ctx, sess, []db.Stmt{{Text: q}}, "dollar", nil))
		if err != nil {
			r.Err = err
			return
		}
		q = bound[0].Text
	}
	res, err := sess.Exec(ctx, q, limit)
	if err != nil {
		r.Err = err
		return
	}
	r.Result = res
	switch r.Panel.Kind {
	case "number":
		if len(res.Rows) > 0 && len(res.Rows[0]) > 0 && !db.IsNull(res.Rows[0][0]) { // NULL (a sum of no rows) shows as no value
			r.Number = db.FormatValue(res.Rows[0][0])
		}
	case "bar", "line":
		spec, _ := db.ParseChart("-- " + r.Panel.Kind + "chart " + r.Panel.Chart)
		r.Series, r.Err = db.Chart(res, spec)
	}
}

// FromChart builds a one-panel board from a query and chart spec.
func FromChart(name, query string, spec db.ChartSpec) Board {
	chart := ""
	if spec.X != "" {
		chart = "x: " + spec.X
	}
	ys := spec.Ys
	if len(ys) == 0 && spec.Y != "" {
		ys = []string{spec.Y}
	}
	if len(ys) > 0 {
		if chart != "" {
			chart += ", "
		}
		chart += "y: " + strings.Join(ys, ", ")
	}
	kind := spec.Kind
	if kind != "bar" && kind != "line" {
		kind = "bar" // shortcut: pie charts have no board panel yet, shown as bar
	}
	return Board{Name: name, RefreshSecs: 30, Panels: []Panel{{Title: name, Kind: kind, Query: query, Chart: chart}}}
}
