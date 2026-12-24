// shared.go: sharing with a team: publishing a query, notebook or board into a shared folder, and pulling and pushing
// a shared folder that is a git checkout (internal/share).

package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/board"
	"manydb/internal/share"
	"manydb/internal/store"
)

const noSharedFolders = "no shared folders: add shared_dirs = [\"~/team/sql\"] under [queries] in config.toml"

// folderLabels names the shared folders: by their last part, or by the whole path when two end alike.
func folderLabels(fs []share.Folder) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Name
		if slices.ContainsFunc(fs, func(o share.Folder) bool { return o != f && o.Name == f.Name }) {
			out[i] = f.Path
		}
	}
	return out
}

// publish asks which shared folder and name, then calls do; a file that is there already is replaced only after a yes.
func (w *Workspace) publish(title, name, folder string, askFolder bool, do func(dir, folder, name string, overwrite bool) error) tea.Cmd {
	fs := share.Folders(w.a.d.Queries.SharedDirs())
	if len(fs) == 0 {
		return w.a.say("%s", noSharedFolders)
	}
	labels := folderLabels(fs)
	fields := []formField{{Key: "to", Label: "Shared folder", Kind: fChoice, Options: labels, Value: labels[0]}, {Key: "name", Label: "Name", Kind: fText, Value: name}}
	if askFolder {
		fields = append(fields, formField{Key: "folder", Label: "Folder in it", Kind: fText, Value: folder, Hint: "empty: the top level"})
	}
	w.a.push(newForm(title, fields, func(v map[string]string) tea.Cmd {
		to, name := fs[max(0, slices.Index(labels, v["to"]))], strings.TrimSpace(v["name"])
		var run func(overwrite bool) tea.Cmd
		run = func(overwrite bool) tea.Cmd {
			return w.a.queriesDo(name+" in "+to.Name, func() error { return do(to.Path, strings.Trim(v["folder"], "/ "), name, overwrite) }, func(err error) tea.Cmd {
				if errors.Is(err, share.ErrExists) {
					w.a.push(&confirmDlg{title: fmt.Sprintf("%s already has %s. Replace it for everyone?", to.Name, name), yes: "Replace", danger: true, onYes: func() tea.Cmd { return run(true) }})
					return nil
				}
				if err != nil {
					return w.a.fail(err)
				}
				return w.a.did("published %s in %s; to send a git folder, open Shared folders and push", name, to.Name)
			})
		}
		return run(false)
	}))
	return nil
}

func (w *Workspace) publishQuery(q store.Query) tea.Cmd {
	return w.publish("Publish "+q.Name, q.Name, q.Folder, true, func(dir, folder, name string, overwrite bool) error {
		cur, err := w.a.d.Queries.Read(q.Path) // the editor may have saved it since the list was made
		if err != nil {
			return err
		}
		_, err = w.a.d.Queries.Publish(dir, folder, name, cur.Keywords, cur.SQL, overwrite)
		return err
	})
}

// publishNotebook publishes the SQL editor's text: that is what a notebook is.
func (w *Workspace) publishNotebook() tea.Cmd {
	q, ok := w.tab().(*queryTab)
	if !ok || q.ed == nil {
		return w.a.say("open a SQL editor tab first: the notebook is its text")
	}
	text := q.ed.Text()
	if strings.TrimSpace(text) == "" {
		return w.a.say("the editor is empty")
	}
	return w.publish("Publish this notebook", q.Title(), share.NotebooksDir, true, func(dir, folder, name string, overwrite bool) error {
		_, err := w.a.d.Queries.Publish(dir, folder, name, nil, text, overwrite)
		return err
	})
}

func (w *Workspace) publishBoard(b board.Board) tea.Cmd {
	switch {
	case b.Err != nil:
		return w.a.fail(b.Err)
	case b.Shared:
		return w.a.say("%s is in a shared folder already", b.Name)
	}
	return w.publish("Publish board "+b.Name, b.Name, "", false, func(dir, _, name string, overwrite bool) error {
		b.Name = name
		return board.Publish(dir, b, overwrite)
	})
}

// gitWait is how long the app waits for a whole pull or push; one git command has its own shorter limit.
const gitWait = 5 * time.Minute

// sharedFolders lists the shared folders with their state. Reading it stays on this machine; only p and u reach the server.
func (w *Workspace) sharedFolders() tea.Cmd {
	a := w.a
	fs := share.Folders(a.d.Queries.SharedDirs())
	if len(fs) == 0 {
		return a.say("%s", noSharedFolders)
	}
	return w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), gitWait)
		defer cancel()
		labels, items := folderLabels(fs), make([]pickItem, len(fs))
		for i, f := range fs {
			items[i] = pickItem{Label: oneLine(cleanReply(labels[i])), Detail: folderState(ctx, f), Value: f}
		}
		return func() tea.Cmd {
			on := func(do func(share.Folder) tea.Cmd) func(pickItem, bool) tea.Cmd {
				return func(it pickItem, ok bool) tea.Cmd {
					if !ok {
						return nil
					}
					return do(it.Value.(share.Folder))
				}
			}
			p := &pickerDlg{title: "Shared folders", items: items, hint: "Enter: details   p: pull   u: push…   Esc: close"}
			p.keys = map[string]func(pickItem, bool) tea.Cmd{"p": on(w.pullShared), "u": on(w.previewPush)}
			p.onPick = func(it pickItem, _ bool) tea.Cmd { return w.sharedDetails(it.Value.(share.Folder)) }
			w.sharedList = p
			a.push(p)
			return nil
		}
	})
}

func folderState(ctx context.Context, f share.Folder) string {
	return oneLine(cleanReply(share.Look(ctx, f).Summary))
}

// lookAgain reads the state of f again for the list of shared folders, when that is still open.
func (w *Workspace) lookAgain(f share.Folder) tea.Cmd {
	p := w.sharedList
	if p == nil || !slices.Contains(w.a.overlays, Overlay(p)) {
		return nil
	}
	return w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), gitWait)
		defer cancel()
		state := folderState(ctx, f)
		return func() tea.Cmd {
			for i := range p.items {
				if p.items[i].Value == f {
					p.items[i].Detail = state
				}
			}
			return nil
		}
	})
}

func (w *Workspace) sharedDetails(f share.Folder) tea.Cmd {
	return w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), gitWait)
		defer cancel()
		st := share.Look(ctx, f)
		return func() tea.Cmd {
			lines := append([]string{f.Path, "", st.Summary}, pushLines(st)...)
			w.a.push(&textViewDlg{title: "Shared folder " + f.Name, lines: cleanLines(lines), actions: []viewAction{
				{Key: "p", Label: "p: pull", Do: func() tea.Cmd { return w.pullShared(f) }}, {Key: "u", Label: "u: push…", Do: func() tea.Cmd { return w.previewPush(f) }}}})
			return nil
		}
	})
}

func cleanLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		for _, x := range strings.Split(l, "\n") {
			out = append(out, cleanReply(x))
		}
	}
	return out
}

// pushLines lists the files and commits that wait to be pushed.
func pushLines(st share.Status) []string {
	var out []string
	if len(st.Files) > 0 {
		out = append(out, "", "Files to commit:")
		for _, c := range st.Files {
			out = append(out, "  "+map[bool]string{true: "new      ", false: "changed  "}[c.New]+c.Path)
		}
	}
	if len(st.Commits) > 0 {
		out = append(out, "", "Commits that were not pushed yet:")
		for _, c := range st.Commits {
			out = append(out, "  "+c)
		}
	}
	return out
}

func (w *Workspace) pullShared(f share.Folder) tea.Cmd {
	a := w.a
	return tea.Batch(a.say("Pulling %s…", f.Name), w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), gitWait)
		defer cancel()
		changed, err := share.Pull(ctx, f)
		return func() tea.Cmd {
			if err != nil {
				a.errorDialog("Pull stopped: "+f.Name, cleanErr(err))
				return w.lookAgain(f)
			}
			if len(changed) == 0 {
				return tea.Batch(w.lookAgain(f), a.did("%s is up to date", f.Name))
			}
			return tea.Batch(w.lookAgain(f), a.readQueries(), a.did("pulled %s: %s changed", f.Name, plural(len(changed), "file")))
		}
	}))
}

// previewPush shows what a push would commit; the push itself waits for a message and Enter.
func (w *Workspace) previewPush(f share.Folder) tea.Cmd {
	a := w.a
	return tea.Batch(a.say("Looking at %s…", f.Name), w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), gitWait)
		defer cancel()
		p, err := share.PreviewPush(ctx, f)
		return func() tea.Cmd {
			if err != nil {
				a.errorDialog("Push stopped: "+f.Name, cleanErr(err))
				return nil
			}
			lines := append([]string{"To " + p.Remote}, pushLines(p.Status)...)
			if p.Diff != "" {
				lines = append(lines, "", p.Diff)
			}
			a.push(&textViewDlg{title: "Push " + f.Name + "?", lines: cleanLines(lines), actions: []viewAction{{Key: "c", Label: map[bool]string{true: "c: commit and push…", false: "c: push"}[len(p.Files) > 0], Do: func() tea.Cmd {
				if len(p.Files) == 0 {
					return w.pushShared(f, "", p.Token)
				}
				form := newForm("Commit "+plural(len(p.Files), "file")+" and push", []formField{{Key: "message", Label: "Message", Kind: fText, Value: p.Message}}, func(v map[string]string) tea.Cmd {
					return w.pushShared(f, v["message"], p.Token)
				}).checked(func(v map[string]string) error {
					if strings.TrimSpace(v["message"]) == "" {
						return errors.New("a commit needs a message")
					}
					return nil
				})
				form.submit = "Enter: commit and push"
				a.push(form)
				return nil
			}}}})
			return nil
		}
	}))
}

func (w *Workspace) pushShared(f share.Folder, message, token string) tea.Cmd {
	a := w.a
	return tea.Batch(a.say("Pushing %s…", f.Name), w.liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), gitWait)
		defer cancel()
		said, err := share.Push(ctx, f, message, token)
		return func() tea.Cmd {
			if err != nil {
				a.errorDialog("Push stopped: "+f.Name, cleanErr(err))
				return w.lookAgain(f)
			}
			return tea.Batch(w.lookAgain(f), a.did("%s", oneLine(cleanReply(said))))
		}
	}))
}

func cleanErr(err error) error {
	return errors.New(strings.Join(cleanLines([]string{err.Error()}), "\n"))
}
