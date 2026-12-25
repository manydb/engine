package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"manydb/internal/db"
)

// Migration is a schema diff in both directions: Up turns from into to, Down turns the result back.
type Migration struct {
	Up, Down []Step
	Kept     []string // tables only in from that neither script touches
	Left     NotPlanned
	dialect  string
	unread   []string // see Schema.NotCompared
}

// MigrationOptions: Drops lets the up script drop the tables that exist only in from; without it they stay.
type MigrationOptions struct {
	Dialect string // db.Capabilities.Dialect
	Drops   bool
}

// PlanMigration plans both scripts. from is what the server has now, to is already rebased into its schema (Rebase).
// The down script is not the up script read backwards: it is planned from the structure up leaves behind, so it
// names what up created (Offline), and it is marked for what it cannot bring back.
// A change without statements for both ways is in neither script but in Left; when there is nothing else, Left is the error.
func PlanMigration(from, to []db.TableDef, plan PlanFunc, o MigrationOptions) (*Migration, error) {
	to = ownSequences(from, to, nil, o.Dialect)
	return migrate(from, to, nil, func() NotPlanned { return nil }, &Migration{dialect: o.Dialect, unread: []string{"everything but tables"}}, plan, o)
}

// Migrate is PlanMigration for two whole schemas; to is as it was read.
func Migrate(from, to Schema, plan PlanFunc, o MigrationOptions) (*Migration, error) {
	to = plainCaches(from, to)
	m := &Migration{dialect: o.Dialect, unread: unread(from, to)}
	up := planEnums(from, to, o.Dialect, o.Drops, false)
	after := to
	after.Name = from.Name
	for _, name := range up.kept {
		after.Enums = append(after.Enums[:len(after.Enums):len(after.Enums)], from.Enums[slices.IndexFunc(from.Enums, func(e db.Enum) bool { return e.Name == name })])
	}
	down := planEnums(after, from, o.Dialect, true, true)
	down.unmake, down.back = up.unmake, up.back
	fromT, toT, left := collations(from, to, ownSequences(from.Tables, inSchema(from, to), append(freeSequences(from), freeSequences(to)...), o.Dialect), o.Dialect)
	rest := func() NotPlanned { return append(left, restDiff(up.others(from), up.others(to))...) }
	return migrate(fromT, toT, []*enumPlan{up, down}, rest, m, plan, o)
}

// migrate: types are those of the up and the down script, rest gives what is left out besides, once they are planned.
func migrate(from, to []db.TableDef, types []*enumPlan, rest func() NotPlanned, m *Migration, plan PlanFunc, o MigrationOptions) (*Migration, error) {
	stay := map[string]bool{}
	from, to, copied := copies(from, to, o.Dialect)
	if !o.Drops {
		in := map[string]bool{}
		for _, t := range to {
			in[tableKey(t)] = true
		}
		for _, t := range from {
			if !in[tableKey(t)] {
				m.Kept, stay[tableKey(t)] = append(m.Kept, t.Name), true
				to = append(to[:len(to):len(to)], t) // on both sides: no change of its own, but its keys can still be in the way
			}
		}
	}
	dir := func(a, b []db.TableDef, down bool, left map[string]bool) ([]Step, error) {
		d := newDiffer(a, b, plan, o.Dialect, down, left)
		if types != nil {
			d.types = types[0]
			if down {
				d.types = types[1]
			}
		}
		keep, drops, err := d.steps()
		if err == nil && types != nil {
			keep, drops = d.types.around(d, keep, drops)
		}
		return append(keep, drops...), err
	}
	var err error
	m.Left, err = leaveOut(from, to, o.Dialect, true, stay, func(to []db.TableDef, left map[string]bool) (err error) {
		if m.Up, err = dir(from, to, false, left); err != nil {
			return err
		}
		after := append([]db.TableDef(nil), to...)
		for i := range after {
			after[i].Offline = true
		}
		m.Down, err = dir(after, from, true, left)
		if no := (refusals)(nil); errors.As(err, &no) {
			for k, why := range no {
				no[k] = fmt.Errorf("the down script: %w", why)
			}
		}
		return err
	})
	m.Left = m.Left.withCopies(copied, statements(m.Up))
	if types != nil {
		m.Left = append(m.Left, types[0].left...)
		for _, name := range types[0].kept {
			m.Kept = append(m.Kept, "type "+name)
		}
	}
	m.Left = append(m.Left, rest()...)
	if err == nil && m.Empty() && len(m.Left) > 0 {
		if err = m.Left.Alone(); len(m.Kept) > 0 {
			err = fmt.Errorf("%w\nBesides, only %s would go, and dropping tables is off.", m.Left, strings.Join(m.Kept, ", "))
		}
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// Empty: the two sides are the same.
func (m *Migration) Empty() bool { return len(m.Up) == 0 && len(m.Down) == 0 }

// Summary counts the marked statements of a script, worst first: "2 LOSES DATA, 1 MAY FAIL".
func Summary(steps []Step) string {
	n := map[string]int{}
	for _, s := range steps {
		seen := map[string]bool{}
		for _, m := range s.Marks {
			if !seen[m.Kind] {
				n[m.Kind]++
			}
			seen[m.Kind] = true
		}
	}
	var out []string
	for _, k := range []string{LosesData, MayLoseData, NotUndone, BackEmpty, MayFail, Note} {
		if n[k] > 0 {
			out = append(out, fmt.Sprintf("%d %s", n[k], k))
		}
	}
	return strings.Join(out, ", ")
}

// Text is the content of one file. The marks are comments above their statement, so any migration tool runs the file.
func (m *Migration) Text(down bool) string {
	steps, name := m.Up, "up"
	if down {
		steps, name = m.Down, "down"
	}
	var sb strings.Builder
	line := func(format string, a ...any) { sb.WriteString("-- " + oneLine(fmt.Sprintf(format, a...)) + "\n") }
	line("Migration, %s script, written by manydb from a schema diff. Read it before you run it.", name)
	if s := Summary(steps); s != "" {
		line("Marked statements: %s.", s)
	}
	if down {
		line("This reverses the structure only: rows and values the up script dropped are not in here.")
		if m.dialect == "mysql" {
			line("A column that is added back goes to the end of its table.")
		} else if m.dialect == "postgres" { // CockroachDB, where a constraint comes back as an index, has a mark for it
			line("A column that is added back goes to the end of its table, a primary key may get its default name.")
		} else if m.dialect != "clickhouse" {
			line("A column that is added back goes to the end of its table, a unique constraint comes back as a unique index, a primary key may get its default name.")
		}
	}
	if len(m.Kept) > 0 && !down {
		line("Left alone, only in the changed schema: %s.", strings.Join(m.Kept, ", "))
	}
	for _, l := range m.Left {
		line("NOT PLANNED, still to do by hand: %s", l)
	}
	line("Not in here, because a schema diff does not compare them: %s.", strings.Join(m.unread, ", "))
	if m.dialect == "mysql" {
		line("Each statement commits by itself: when one fails, the ones before it stay.")
	}
	if has(steps, func(s Step) bool { return strings.HasPrefix(s.Text, `INSERT INTO "`+db.CopyPrefix) }) {
		line("SQLite cannot make every change in place: a table is copied, dropped and renamed. Run the script")
		line("in one transaction, with a tool that stops at the first error (sqlite3 -bail): after a failed copy the DROP TABLE must not run.")
	}
	if has(steps, func(s Step) bool { return m.dialect == "duckdb" && strings.HasPrefix(s.Text, "DROP INDEX ") }) {
		line("DuckDB changes no column of a table that has an index: the indexes are dropped and made again, and some tables too. Run the script")
		line("in one transaction, with a tool that stops at the first error (duckdb -bail): after a failed copy the DROP TABLE must not run.")
	}
	for _, s := range steps {
		sb.WriteString("\n")
		for _, k := range s.Marks {
			line("%s: %s", k.Kind, k.Text)
		}
		sb.WriteString(strings.TrimRight(s.Shown(), "; \n") + ";\n")
	}
	if len(steps) == 0 {
		sb.WriteString("\n-- Nothing to do.\n")
	}
	return sb.String()
}

// EditorText is a schema diff as the text of an editor tab, in both UIs: a header with the counts, the changes, then the
// DROP TABLE statements (live when withDrops, otherwise commented out so running the tab cannot lose a table).
// left is what could not be planned.
func EditorText(keep, drops []db.Statement, withDrops bool, left []string) string {
	var sb strings.Builder
	write := func(prefix string, sts []db.Statement) {
		for _, s := range sts {
			sb.WriteString(prefix + strings.TrimRight(s.Shown(), "; \n") + ";\n\n")
		}
	}
	fmt.Fprintf(&sb, "-- schema diff: %s", count(len(keep), "statement"))
	noun := "DROP TABLE"
	if slices.ContainsFunc(drops, func(s db.Statement) bool { return !strings.HasPrefix(s.Text, "DROP TABLE") }) {
		noun = "DROP TABLE or DROP TYPE statement"
	}
	if len(drops) > 0 {
		if withDrops {
			fmt.Fprintf(&sb, ", plus %s: they DELETE DATA", count(len(drops), noun))
		} else {
			fmt.Fprintf(&sb, "; %s are commented out below (tables only in FROM): remove the leading -- to drop them", count(len(drops), noun))
		}
	}
	sb.WriteString("\n")
	for _, l := range left {
		sb.WriteString("-- NOT PLANNED, still to do by hand: " + strings.Join(strings.Fields(l), " ") + "\n")
	}
	write("", keep)
	if withDrops {
		write("", drops)
	} else {
		write("-- ", drops)
	}
	return sb.String()
}

func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprint(n, " ", noun)
}

// Numbering styles of migration files.
const (
	Numbered    = "numbered"
	Timestamped = "timestamp"
)

const stampLayout = "20060102150405"

var versionRe = regexp.MustCompile(`^(\d+)`)

// folderState is the highest version in dir, its width, and the style it speaks for. A missing folder is empty.
func folderState(dir string) (last uint64, width int, style string, err error) {
	es, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, 0, "", err
	}
	for _, e := range es {
		m := versionRe.FindString(e.Name())
		if m == "" || !strings.HasSuffix(strings.ToLower(e.Name()), ".sql") {
			continue
		}
		n, err := strconv.ParseUint(m, 10, 64)
		if err != nil || n == ^uint64(0) {
			return 0, 0, "", fmt.Errorf("%s: the number is too long to continue from", e.Name())
		}
		if width == 0 || n >= last {
			last, width = n, len(m)
		}
	}
	style = Numbered
	if width >= len("20060102") { // a date or a date and time: nobody numbers that far
		style = Timestamped
	}
	return last, width, style, nil
}

// MigrationStyle is the numbering dir already uses (numbered for an empty folder).
func MigrationStyle(dir string) string {
	if _, _, style, err := folderState(dir); err == nil {
		return style
	}
	return Numbered
}

// MigrationNames are the names of the next pair in dir: after every file already there, whichever style they use.
func MigrationNames(dir, style, name string, now time.Time) (up, down string, err error) {
	last, width, _, err := folderState(dir)
	if err != nil {
		return "", "", err
	}
	next := last + 1
	switch style {
	case Numbered:
		if width == 0 {
			width = 6
		}
	case Timestamped:
		stamp, _ := strconv.ParseUint(now.UTC().Format(stampLayout), 10, 64)
		next, width = max(next, stamp), len(stampLayout)
	default:
		return "", "", fmt.Errorf("numbering is %s or %s, not %q", Numbered, Timestamped, style)
	}
	base := fmt.Sprintf("%0*d_%s", width, next, slug(name))
	return base + ".up.sql", base + ".down.sql", nil
}

// slug makes a file name part of what the user typed: letters, digits and single underscores.
func slug(s string) string {
	out := strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), "_")
	if r := []rune(out); len(r) > 60 {
		out = strings.TrimRight(string(r[:60]), "_")
	}
	if out == "" {
		return "schema_diff"
	}
	return out
}

var migrationMu sync.Mutex // two saves of this process never pick the same number

// SaveMigration writes the pair into dir (created when missing) and returns the paths. It never replaces a file:
// both are created exclusively, and when the second cannot be written the first is removed again.
// shortcut: another program that adds a file with the same number and another name in the same instant is not noticed.
func SaveMigration(dir, style, name string, m *Migration, now time.Time) (up, down string, err error) {
	if strings.TrimSpace(dir) == "" {
		return "", "", errors.New("a folder is required")
	}
	migrationMu.Lock()
	defer migrationMu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	u, d, err := MigrationNames(dir, style, name, now)
	if err != nil {
		return "", "", err
	}
	up, down = filepath.Join(dir, u), filepath.Join(dir, d)
	if err := writeNew(up, m.Text(false)); err != nil {
		return "", "", err
	}
	if err := writeNew(down, m.Text(true)); err != nil {
		os.Remove(up)
		return "", "", err
	}
	return up, down, nil
}

func writeNew(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path) // ours: the exclusive create made it
	}
	return err
}
