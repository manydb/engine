// setvalue.go: The Set Value dialog and its extras (date, file, expression).

package ui

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

type setValueDate struct{}

type setValueFile struct{}

type setValueExpr struct{}

// maxCellFile caps "Add a file…": the bytes are held in the grid until commit.
const maxCellFile = 16 << 20

func setValueExtras() []pickItem {
	return []pickItem{{Label: "Date picker…", Value: setValueDate{}}, {Label: "Add a file…", Value: setValueFile{}}, {Label: "Advanced…", Value: setValueExpr{}}}
}

// pushSetValue opens Set Value for the cursor column of g's selected rows.
func (a *App) pushSetValue(g *Grid, items []pickItem) {
	if err := g.fixed(); err != nil {
		a.fail(err)
		return
	}
	title := "Set value"
	if n := g.settable(); n > 1 {
		title += fmt.Sprintf(" in %d rows", n)
	}
	a.push(&pickerDlg{title: title, items: append(items, setValueExtras()...), onPick: func(it pickItem, _ bool) tea.Cmd { return a.pickSetValue(g, it.Value) }})
}

// pickSetValue applies the chosen Set Value entry to the cursor column of g's selected rows.
func (a *App) pickSetValue(g *Grid, v any) tea.Cmd {
	switch v.(type) {
	case setValueDate:
		f := newForm("Date picker", []formField{
			{Key: "date", Label: "Date (YYYY-MM-DD)", Kind: fText, Value: time.Now().Format(time.DateOnly)},
			{Key: "time", Label: "Time (HH:MM:SS, optional)", Kind: fText},
		}, func(m map[string]string) tea.Cmd {
			lit := strings.TrimSpace(m["date"])
			if tm := strings.TrimSpace(m["time"]); tm != "" {
				lit += " " + tm
			}
			return a.setOrSay(g, lit)
		})
		f.validate = func(m map[string]string) error {
			if _, err := time.Parse(time.DateOnly, strings.TrimSpace(m["date"])); err != nil {
				return fmt.Errorf("date must look like 2026-10-28")
			}
			if tm := strings.TrimSpace(m["time"]); tm != "" {
				if _, err := time.Parse(time.TimeOnly, tm); err != nil {
					return fmt.Errorf("time must look like 13:04:05")
				}
			}
			return nil
		}
		a.push(f)
	case setValueExpr:
		f := newForm("Advanced: SQL expression", []formField{{Key: "expr", Label: "Expression", Kind: fText, Hint: "e.g. now() + interval '1 day'"}}, func(m map[string]string) tea.Cmd {
			e := strings.TrimSpace(m["expr"])
			if err := checkExpr(e); err != nil {
				return a.fail(err)
			}
			return a.setOrSay(g, db.Expr(e))
		})
		f.validate = func(m map[string]string) error {
			if strings.TrimSpace(m["expr"]) == "" {
				return fmt.Errorf("enter an expression, or Esc to cancel")
			}
			return nil
		}
		a.push(f)
	case setValueFile:
		a.push(newForm("Add a file", []formField{{Key: "path", Label: "File", Kind: fText}}, func(m map[string]string) tea.Cmd {
			path := strings.TrimSpace(m["path"])
			var b []byte
			rows, col := g.selectedRowPtrs(), g.col
			_, shown := a.gridOf(g)
			return a.offLoop("", func() error {
				fh, err := os.Open(path)
				if err != nil {
					return err
				}
				defer fh.Close()
				b, err = io.ReadAll(io.LimitReader(fh, maxCellFile+1)) // the cap holds even if the file grows after a size check
				if err == nil && len(b) > maxCellFile {
					err = fmt.Errorf("%s is over %d MB: such files are not loaded into a cell", path, maxCellFile>>20)
				}
				return err
			}, func(err error) tea.Cmd {
				if err != nil {
					return a.fail(err)
				}
				why, still := a.gridOf(g)
				if shown && !still {
					why = "its tab was closed"
				}
				if why != "" { // setting it would work, and the end of the commit throws the edits away
					return a.fail(fmt.Errorf("%s was not loaded: %s", path, why))
				}
				if !slices.Equal(g.selectedRowPtrs(), rows) || g.col != col { // the file is for the cells it was asked for
					return a.fail(fmt.Errorf("%s was not loaded: the cursor left its cell while the file was read", path))
				}
				switch n := g.setSelected(b); n {
				case 0:
					return a.say("this grid is read-only: nothing was set")
				case 1:
					return a.did("loaded %d bytes from %s", len(b), path)
				default:
					return a.did("loaded %d bytes from %s into %d rows", len(b), path, n)
				}
			})
		}))
	default:
		return a.setOrSay(g, v)
	}
	return nil
}

// gridOf looks for g in the open tabs: busy says why it takes no edits at this moment.
func (a *App) gridOf(g *Grid) (busy string, open bool) {
	for _, w := range a.wss {
		for _, t := range w.tabs {
			tt, _ := t.(*tableTab)
			mine := tt != nil && (tt.grid == g || tt.structGrid == g || tt.idxGrid == g)
			if q := queryOf(t); q != nil {
				mine = slices.ContainsFunc(q.res, func(r *resultView) bool { return r.grid == g })
			}
			switch {
			case !mine:
			case w.frozen(t):
				return "a change is still being sent", true
			case tt != nil && tt.committing:
				return "the table is being read again after the commit", true
			default:
				return "", true
			}
		}
	}
	return "", false
}

// setOrSay sets the cursor column of the selected rows, or says why it cannot (a read-only grid, a deleted row).
func (a *App) setOrSay(g *Grid, v any) tea.Cmd {
	switch n := g.setSelected(v); n {
	case 0:
		return a.say("this cell cannot be edited (read-only result or deleted row)")
	case 1:
		return nil
	default:
		return a.did("staged %s in %d row(s); commit to apply", g.Cols[g.col].Name, n)
	}
}
