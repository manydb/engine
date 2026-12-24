package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/store"
	"manydb/internal/websrc"
)

// The same edit of a column or a foreign key (what is refused included) gives the same statements in the terminal and in the browser: each describes it
// with its own code, and the engine plans both.
func TestParityStructureEdits(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the browser's half runs in it")
	}
	src, err := filepath.Abs(filepath.Join(websrc.Dir(t, filepath.Join("..", "..")), "src", "utils", "tabledef.ts"))
	if err != nil {
		t.Fatal(err)
	}
	n := os.Getpid()
	p, c, e, ck := fmt.Sprintf("sp_p_%d", n), fmt.Sprintf("sp_c_%d", n), fmt.Sprintf("sp_e_%d", n), fmt.Sprintf("sp_k_%d", n)

	set := func(row, col int, v string) func(*harness, *tableTab) {
		return func(_ *harness, t *tableTab) {
			t.structGrid.GoRow(row, false)
			t.structGrid.GoCol(col, false)
			t.structGrid.SetCell(v)
		}
	}
	del := func(row int) func(*harness, *tableTab) {
		return func(_ *harness, t *tableTab) { t.structGrid.GoRow(row, false); t.structGrid.DeleteRows() }
	}
	key := func(row int, vals ...string) func(*harness, *tableTab) {
		return func(h *harness, tab *tableTab) {
			tab.structGrid.GoRow(row, false)
			tab.structGrid.GoCol(scFK, false)
			h.press("enter")
			for i := 0; i < len(vals); i += 2 {
				setChoice(h.t.(*testing.T), h, vals[i], vals[i+1])
			}
			h.press("enter")
		}
	}
	add := func(row int, def string) func(*harness, *tableTab) {
		return func(h *harness, tab *tableTab) {
			if row < 0 {
				row = len(tab.structGrid.Rows) - 1
			}
			tab.structGrid.GoRow(row, false)
			tab.structAdd(tab.structGrid)
			at := tab.structGrid.row
			for col, v := range map[int]string{scName: "nn", scType: "integer", scNull: "NO", scDefault: def} {
				if v != "" {
					set(at, col, v)(h, tab)
				}
			}
		}
	}
	const newCol = `d.cols.push({ orig: '', name: 'nn', type: 'integer', nullable: false, def: '%s', pk: false, extra: '' })`
	const toSecond = `; if (place) d.cols.splice(1, 0, d.cols.pop())` // dragged there, where the browser offers it
	cases := []struct {
		name, table string
		terminal    func(*harness, *tableTab)
		browser     string // on d, the draft
	}{
		{"new key", c, key(2, "table", p, "cols", "id", "upd", "CASCADE"), `d.fks.push({ orig: '', name: '', cols: 'a', refSchema: schema, refTable: '` + p + `', refCols: 'id', onUpdate: 'CASCADE', onDelete: 'NO ACTION' })`},
		{"both actions of a key", c, key(1, "upd", "CASCADE", "del", "SET NULL"), `Object.assign(d.fks[0], { onUpdate: 'CASCADE', onDelete: 'SET NULL' })`},
		{"no action", c, key(1, "del", "NO ACTION"), `d.fks[0].onDelete = 'NO ACTION'`},
		{"restrict", c, key(1, "del", "RESTRICT"), `d.fks[0].onDelete = 'RESTRICT'`},
		{"drop a key", c, key(1, "remove", "true"), `d.fks[0].gone = true`},
		{"type", e, set(4, scType, "varchar(30)"), `d.cols[4].type = 'varchar(30)'`},
		{"rename a column of a unique key", e, set(2, scName, "k1x"), `d.cols[2].name = 'k1x'`},
		{"rename an indexed column", e, set(1, scName, "nm"), `d.cols[1].name = 'nm'`},
		{"rename a key column", ck, set(1, scName, "k2x"), `d.cols[1].name = 'k2x'`},
		{"drop a column of the primary key", ck, del(1), `d.cols[1].gone = true`},
		{"drop an indexed column", e, del(1), `d.cols[1].gone = true`},
		{"drop a column with a foreign key", c, del(1), `d.cols[1].gone = true`},
		{"new column with a default", e, add(-1, "7"), fmt.Sprintf(newCol, "7")},
		{"new column without a default", e, add(-1, ""), fmt.Sprintf(newCol, "")},
		{"new column with the cursor on the first", e, add(0, "7"), fmt.Sprintf(newCol, "7") + toSecond},
		{"move a column", e, func(h *harness, tab *tableTab) {
			tab.structGrid.GoRow(1, false)
			h.pump(tab.moveColumn(tab.structGrid, 1))
		}, `if (reorder) d.cols.splice(2, 0, ...d.cols.splice(1, 1))`},
	}

	for _, eng := range []struct{ driver, env, url string }{
		{config.SQLite, "", ""}, {config.DuckDB, "", ""},
		{config.Postgres, "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb"},
		{config.MySQL, "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb"},
		{config.Cockroach, "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"},
	} {
		t.Run(eng.driver, func(t *testing.T) {
			dir := t.TempDir()
			conn, action := config.Connection{Driver: eng.driver, Database: filepath.Join(dir, "t.db")}, " ON DELETE CASCADE"
			switch {
			case eng.url != "":
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1")
				}
				url := os.Getenv(eng.env)
				if url == "" {
					url = eng.url
				}
				var err error
				if conn, err = config.ParseURL(url); err != nil {
					t.Fatal(err)
				}
			case eng.driver == config.DuckDB:
				action = "" // it has none
				if _, err := exec.LookPath("duckdb"); err != nil {
					t.Skip("the duckdb command-line tool is not installed")
				}
			}
			conn.Name = "parity"
			cfg := config.Defaults()
			km, _ := cfg.Keymap()
			state, _ := store.LoadState(filepath.Join(dir, "state.json"))
			h := &harness{t: t, wait: 20 * time.Second, a: NewApp(&Deps{Cfg: cfg, Keys: km, Conns: []config.Connection{conn}, ConnPath: filepath.Join(dir, "c.toml"), State: state,
				Hist: &store.History{Dir: filepath.Join(dir, "h")}, Queries: &store.Queries{Root: filepath.Join(dir, "q")}, NoTimers: true, Connect: DefaultConnect})}
			h.a.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
			h.press("enter")
			w := h.a.ws()
			if w == nil {
				t.Fatalf("no connection:\n%s", h.screen())
			}
			ctx := context.Background()
			t.Cleanup(func() {
				for _, n := range []string{c, p, e, ck} {
					w.sess.Exec(ctx, "DROP TABLE "+n, 0)
				}
				w.sess.Close()
			})
			for _, q := range []string{
				"CREATE TABLE " + p + " (id int PRIMARY KEY)",
				"CREATE TABLE " + c + " (id int PRIMARY KEY, pid int, a int, CONSTRAINT " + c + "_pid FOREIGN KEY (pid) REFERENCES " + p + " (id)" + action + ")",
				"CREATE TABLE " + e + " (id int PRIMARY KEY, name varchar(20) NOT NULL, k1 int NOT NULL, k2 int NOT NULL, n int, CONSTRAINT " + e + "_k UNIQUE (k1, k2))",
				"CREATE INDEX " + e + "_name ON " + e + " (name)",
				"CREATE TABLE " + ck + " (k1 int NOT NULL, k2 int NOT NULL, v varchar(10), PRIMARY KEY (k1, k2))",
			} {
				if _, err := w.sess.Exec(ctx, q, 0); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			h.pump(w.sb.load())
			for _, x := range cases {
				ref := db.ObjRef{Schema: w.sess.CurrentSchema(), Name: x.table, Kind: db.KindTable}
				h.pump(w.openObject(ref, true))
				h.prefix(")")
				tab := w.tab().(*tableTab)
				m := tab.loaded
				if tab.structGrid == nil || len(m.cols) == 0 {
					t.Fatalf("%s: no structure:\n%s", x.name, h.screen())
				}
				if len(m.fks) == 0 && x.table == c {
					t.Fatalf("%s has no foreign key", c)
				}
				x.terminal(h, tab)
				mine, err := tab.newDef()
				if err != nil {
					t.Fatalf("%s: %v", x.name, err)
				}
				theirs := new(db.TableDef)
				in, _ := json.Marshal(map[string]any{"name": ref.Name, "schema": ref.Schema, "cols": m.cols, "idx": m.idxs, "fks": m.fks, "place": w.caps.ReorderColumns && !w.caps.MoveRebuilds, "reorder": w.caps.ReorderColumns})
				cmd := exec.Command(node, "--input-type=module", "-e", `const { draftOf, newDef } = await import(process.argv[1])
					const { name, schema, cols, idx, fks, place, reorder } = JSON.parse(process.argv[2])
					const base = draftOf(name, cols, idx ?? [], fks ?? [], schema), d = structuredClone(base)
					`+x.browser+`
					console.log(JSON.stringify(newDef(schema, d, base)))`, "file://"+filepath.ToSlash(src), string(in))
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					t.Errorf("%s: the browser refuses it: %s", x.name, stderr.String())
				} else if err := json.Unmarshal(out, theirs); err != nil {
					t.Fatal(err)
				} else if a, b := planText(w.sess, tab.oldDef(), mine), planText(w.sess, tab.oldDef(), theirs); a != b {
					t.Errorf("%s:\nterminal %s\nbrowser  %s", x.name, a, b)
				} else if want := eng.driver == config.Cockroach && (x.name == "type" || x.name == "move a column"); strings.Contains(a, "_manydb_rebuild") != want {
					t.Errorf("%s: copies the whole table: %v: %s", x.name, !want, a)
				} else {
					t.Logf("%s: %s", x.name, a)
				}
				tab.discardStructure()
			}
		})
	}
}

// planText is what the preview would show, or why there is none.
func planText(s db.Session, old, nw *db.TableDef) string {
	st, err := s.PlanTable(old, nw)
	if err != nil {
		return err.Error()
	}
	var out []string
	for _, x := range st {
		out = append(out, x.Shown())
	}
	return strings.Join(out, "; ")
}
