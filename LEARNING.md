# Learning the manydb codebase

> The browser app, the docs and the landing page are separate repositories now: [manydb/web](https://github.com/manydb/web),
> [manydb/docs](https://github.com/manydb/docs) and [manydb/website](https://github.com/manydb/website). Paths below that start with
> `web/` or `docs/` are in those repositories; clone them next to this one and the paths read the same.

A reading path through the code, from the entry point to every feature, for someone who wants to
understand how the project is put together well enough to change it. It is not a user manual
(that is `docs/`) and not a design document (that is `docs/content/docs/development/architecture.md`,
which you will read in Stage 0). It says **what to read, in what order, what to look for, and what to
skip until later**.

Each stage names the files, the symbols to find in them, a question you should be able to answer
afterwards, and a "come back" note for what it deliberately leaves out. Read with the code open and
`grep` at hand; the stages are short on purpose so that most of your time goes into the source.

Paths are relative to the repository root. `file.go: Symbol` means "open that file and find that
function or type".

---

## The shape of the project

```
main.go, commands.go                 flags, config, wiring; picks one mode and starts it
internal/db                          the engine contract: Session, Capabilities, Change, Statement
internal/db/<engine>                 one driver per database; profiles reuse a driver
internal/config · store · safemode   files on disk, what is remembered, the safe-mode gate
internal/keymap · menus              the one keymap and the one menu list both UIs build from
internal/ui                          the terminal front end (Bubble Tea)
internal/web                         the HTTP server and JSON API that the browser app calls
web/src                              the browser app (React, TanStack, CodeMirror)
internal/importer · export · backup · tools · diagram · board · ai · mcp · plugin · sqlfmt · clip · crashlog
                                     feature packages both front ends call
```

The rule that explains most of the layout: **neither front end contains database logic**. Everything
that touches a server goes through `internal/db`, and everything a user can do has to exist in both
`internal/ui` and `internal/web` + `web/src`, which `make parity` checks.

Sizes, so you know what you are walking into (non-test lines):

| Area | Lines |
|---|---|
| `internal/ui` | ~33,000 in 75 files |
| `internal/web` | ~10,000 in 49 files |
| `web/src` | ~8,100 in 57 files |
| `internal/db` + drivers | ~4,500 shared + the drivers |
| `internal/config` | ~3,100 |
| `internal/store` | ~2,100 |
| everything else | 50 to 1,400 each |

---

## The map

| Stage | What you read | Afterwards you can |
|---|---|---|
| 0 | README, CLAUDE.md, the architecture doc; build and run it | name every top-level package |
| 1 | `main.go`, `commands.go` | explain how a mode is chosen and how drivers get registered |
| 2 | `internal/db/types.go`, `registry.go` | read any Session method and know who calls it |
| 3 | `internal/config`, `internal/store`, `internal/safemode` | say where every file on disk is read and written |
| 4 | `internal/keymap`, `internal/menus` | follow a key press to an action name |
| 5 | `internal/ui`: the skeleton | follow an action name to the code that runs it |
| 6 | `internal/ui`: the table tab and the query tab | find where any grid or editor behaviour lives |
| 7 | `internal/web`: server, sessions, the core handlers | map an API route to a Session call |
| 8 | `web/src`: entry, API client, key machine, the two main tabs | find where any browser behaviour lives |
| 9 | One feature traced through all three layers | read any feature on your own |
| 10 | The drivers | add a capability or fix an engine |
| 11 | The feature packages | find the engine side of import, export, tools, AI, MCP, plugins |
| 12 | Parity: how the two UIs are kept identical | add an action, setting, menu entry or dialog correctly |
| 13 | The tests and CI | run the right test for a change |
| 14 | Optional: docs tooling | regenerate a screenshot or add a page |

Stages 0 to 9 are the spine and build on each other. Stages 10 to 14 can be taken in any order.

---

## Stage 0: Orientation

**Read**

- `README.md`, the whole thing once. It is the product in two screens.
- `CLAUDE.md`. Short, and it states the one rule you must not break: every shortcut change lands in
  both UIs. It also names the files that rule touches, which you will meet in Stages 4, 5 and 8.
- `docs/content/docs/development/architecture.md`. This is the package map written by the
  authors. Read it end to end now, including the two "request flow" diagrams at the bottom, even
  though they will only fully make sense after Stage 9. Everything in this file points back to it.
- `Makefile`. Twelve targets; `web`, `build`, `test`, `smoke`, `parity`, `up`, `down` are the
  ones you will use.

**Do**

```
make up            # test databases in Docker (user/password manydb)
make web build     # web app into internal/web/dist, then go build
./manydb         # the terminal UI
./manydb --frontend --open --token dev
make test
```

Keep the binary running in a second terminal while you read: when a stage names a key or a dialog,
press it and watch what the code you just read does.

**You should be able to:** list the packages in `internal/` and say in one line what each is for.

**Skip for now:** `docs/` apart from the architecture page, `web/DESIGN.md`, `.github/`.

---

## Stage 1: The entry point

**Read:** `main.go`, then `commands.go`.

**Look for**

- The blank imports at the top of `main.go`: `_ "manydb/internal/db/postgres"` and friends, plus
  `internal/db/all`. Each driver registers itself in `init()`; this import list is the only place
  that decides which engines are compiled in.
- `run()`: the flag block, then `checkModes` (at most one of `--frontend`, `--mcp`, the print
  flags), then the print-and-exit modes that run **before** the config is loaded (so `-version`,
  `-bugreport`, `-set-passcode` work with a broken config), then config and connections loading,
  then the keymap, then the branch into `ui.NewApp`, `web.Run` or `mcp.New(...).ServeStdio`.
- `defer crashlog.Recover`: every panic becomes a file, nothing is sent anywhere.
- `commands.go`: the helpers behind `-bugreport` (note the secret masking), `-check-update`,
  `-theme-install`, `-set-passcode`.

**You should be able to:** say what happens between `manydb pg-local` on the command line and the
first frame on screen, in five steps.

**Skip for now:** the bodies of `ui.NewApp` and `web.Run`. Stages 5 and 7.

---

## Stage 2: The engine contract

This is the most important file in the repository. Everything else is either an implementation of
it or a caller of it.

**Read:** `internal/db/types.go` in full, then `internal/db/registry.go`.

**Look for**

- `Driver`: two methods, `Name` and `Open`. `Open` takes a `config.Connection` and a `DialFunc`
  (how SSH tunnels get in).
- `Capabilities`: a struct of booleans and strings. Memorise the idea, not the fields: **front
  ends never test the driver name; they test a capability**. `Editor` (`sql`, `redis`, `mongo`)
  and `Dialect` decide how the editor splits and classifies statements; `Transactions` decides
  whether `Apply` is atomic; `Document` turns on the Json and Tree views.
- `Session`: the interface every driver implements. Group its methods in your head:
  catalog (`Databases`, `Schemas`, `Objects`, `Columns`, `Indexes`, `Triggers`, `ForeignKeys`,
  `DDL`, `Script`), reading (`Rows`, `Count`, `Exec`), planning (`Plan`, `PlanAdmin`,
  `PlanTable`), and running (`Apply`).
- `Change` and `Statement`. A `Change` is one pending GUI edit (kind, object, key values, set
  values). `Plan` turns a slice of them into `Statement`s, each with `Text`, `Args`, a `Display`
  form for previews and history, and a `ReadOnly` flag. **The UIs never build SQL for edits
  themselves.** They build `Change`s and ask the session.
- `AdminOp` and `ScriptKind`: the vocabulary of the table menu (drop, truncate, clone, rename…).
- The optional interfaces below `Session`: `ProcessLister`, `UserAdmin`, and in other files
  `Pinner` (`page.go`), `TxReporter` and `SchemaSetter` (`txstate.go`). They are found by type
  assertion; a front end that needs one checks for it.
- `registry.go`: `Register` and `Lookup`, twenty lines.

**You should be able to:** given any method of `Session`, say which user action calls it.

**Skip for now:** every other file in `internal/db` (filters, splitting, classification, SSH,
charts). Stage 10 covers them; Stage 9 touches `change.go`.

---

## Stage 3: Files on disk and what is remembered

**Read, in this order**

1. `internal/config/paths.go`: `ConfigDir`, `DataDir`, the legacy `tuidb` migration.
2. `internal/config/config.go`: the `Config` struct and its section structs, `Defaults()`,
   `Load`, `validate`. Skim the fields; you will come back for individual ones.
3. `internal/config/connections.go`: the `Connection` struct, `LoadConnections`,
   `SaveConnections`, `ParseURL`. Note the file is written with mode 0600 and that `password_cmd`
   is a field, not a shell line.
4. `internal/config/settings.go`: `Schema` and `ApplyValues`. The settings dialogs in both UIs are
   generated from this schema; `setting_docs.go` holds the descriptions.
5. `internal/safemode/safemode.go`: 50 lines. `Level`, `Parse`, `All`, and `Gate(readOnly)`
   returning `(confirm, password)`. Both front ends call this and the web server calls it again on
   the server side.
6. `internal/store/history.go` (`History`, `Append`, the JSONL layout and its limits),
   `queries.go` (saved queries are `.sql` files with a header comment), `state.go` (`State`: every
   per-table and per-session thing that is remembered, in one JSON file), `console.go` (an
   in-memory ring).

**Look for:** `config.LockFile`. The terminal UI and a web process can run at the same time on the
same files; writers take the lock.

**You should be able to:** for each file under `~/.config/manydb` and `~/.local/share/manydb`,
name the Go type that reads it and the one that writes it.

**Skip for now:** `themes.go`, `portable.go` (connection export/import), `sources.go` (extra
connection folders), `ai.go`, `tags.go`, `parity.go`. The last one is Stage 12.

---

## Stage 4: The key system

This is where the "one keymap, two UIs" rule is implemented. It is small and worth reading
completely.

**Read**

1. `internal/keymap/action.go`: the `Binding` type, then the two tables `noPrefixDefaults` and
   `defaults`. Every action name in the product is in these tables, with its default key, its
   context (`global`, `sidebar`, `grid`, `editor`, `results`, `structure`, `filterbar`, `console`)
   and the help text. The comment above `defaults` explains the TablePlus mapping.
2. `internal/keymap/key.go`: `Parse` turns tmux-style names (`C-d`, `M-f`, `S-Tab`) into the
   canonical form.
3. `internal/keymap/prefix.go`: `Build` (defaults plus user overrides, with conflict reporting) and
   the `Machine` with `Feed(ctx, key)`, the prefix state machine. Read `Feed` slowly: it is the
   whole "prefix, then key" behaviour, including the context lookup order (focused context first,
   then global).
4. `internal/keymap/listing.go`: `Listing`, what `manydb -keys` prints.
5. `internal/menus/menus.go`: `Item`, `Env`, `Holds`, and `All()`. One list of context-menu entries
   with `When` predicates (`tableish`, `cap:Indexes`, `editable`…). Both UIs render from it.
6. `internal/menus/dialogs.go`: `Dialogs`, the list of dialog pairs. Each entry names a Go symbol
   in `internal/ui` and a component in `web/src`; a test checks both exist.

**You should be able to:** take a key sequence like `C-d f` in a grid and say which binding wins and
why, and explain what a user override in `[keys]` changes.

**Come back:** after Stage 8, open `web/src/utils/keys.ts` next to `prefix.go`. They are twins.

---

## Stage 5: The terminal UI, the skeleton

`internal/ui` is the largest package. Do not read it file by file. Read the skeleton now, and the
feature files only when a feature sends you there.

**Read, in this order**

1. `internal/ui/connect.go`: `Opened` (a session plus what must be closed with it) and
   `DefaultConnect` (resolve `password_cmd`, open the SSH tunnel, open the driver). The web server
   reuses both, so this is the one place a connection is opened.
2. `internal/ui/app.go`: the `App` struct (the welcome screen, the workspaces, the overlay stack,
   the key machine), then `Init`, `Update`, `key`, `run`, `View`. Follow `key`: overlays take the
   key first; otherwise `Machine.Feed` produces an action name and `run` dispatches it.
3. `internal/ui/workspace.go`: the `tabber` interface first (every tab implements `Input`,
   `Handle`, `Action`, `View`, `Context`), then the `Workspace` struct, then `action`, `gate`,
   `executeWith`, `commit`. Note the `gen` counter in the struct and its comment.
4. `internal/ui/background.go`: `liveMsg`, `pump`, `liveCmd`, and the workspace's `liveCmd` that
   captures `gen`. This is how every database call leaves the UI loop and how its result comes
   back, and why a result from a previous database is dropped.
5. `internal/ui/dialog.go`: the `Overlay` interface and the three dialog kinds (`confirmDlg`,
   `formDlg`, `pickerDlg`). Every modal in the terminal is one of these.
6. `internal/ui/welcome.go`: the connection list, where the app starts.
7. `internal/ui/panes.go` and `tabs.go`: splits, the back/forward trail, tab bookkeeping.

**Look for:** the dispatch chain the architecture doc draws: `App.key` → `Machine.Feed` → `App.run`
→ `Workspace.action` → the focused tab's `Action` or `sidebar.action`. Put a breakpoint or a print
in each and press one key.

**You should be able to:** take an action name from `keymap/action.go` and find the `case` that
handles it in under a minute, using the chain above.

**Skip for now:** everything else in `internal/ui`. The architecture doc has a table of which file
holds which area; use it as the index when a feature sends you there.

---

## Stage 6: The terminal UI, the two main tabs

**The table tab**

1. `internal/ui/tab_table.go`: `tableTab`, `newTableTab`, `Init`, `load`, `loadCols`, `loadRows`,
   `Handle` (the async results arriving), `Input` (plain keys), `Action` (prefixed actions), then
   `Statements`, `Commit`, `Discard`. `viewList` and `setView` are the Data / Structure / Index /
   DDL switch.
2. `internal/ui/grid.go`: `Grid` is the widget. It owns the cursor, the selection, and the pending
   edits: `SetCell`, `AddRow`, `DeleteRows`, `DuplicateRows`, `Undo`, `Redo`, `HasPending`, and
   `Changes(ref)`, which turns the marks into `db.Change`s. Also the copy formats (`FormatRect`,
   `CopyRows`). `grid_display.go`, `grid_find.go`, `grid_sort.go` are its rendering, find and sort.
3. Around the grid: `filterbar.go` (the filter bar widget over `db.FilterSet`), `celledit.go`
   (inline and popover editing), `setvalue.go`, `quicklook.go`, `doc_views.go` + `json_view.go` +
   `keytree.go` (Json and Tree views).
4. `struct_view.go` and `structure_actions.go`: the structure side of the same tab, which builds a
   `db.TableDef` diff and asks `PlanTable`.

**The query tab**

1. `internal/ui/tab_query.go`: `queryTab`, `runCurrent`, `runAll`, `run`, `start`, `next`
   (statements run one at a time), `Handle` and `statementDone`, `toResult`, the pin handling
   (`adoptPin`, `releaseAutoPin`), `Action`, `saveAs`, `addToQueries`.
2. `internal/ui/editor.go`: the text editor widget; `editor_actions.go`, `editor_find.go`,
   `editor_blocks.go`, `vim.go`, `lexer.go`, `completion.go`, `query_params.go`.
3. `internal/ui/results.go` and `resultedit.go`: result tabs, pinning, and editable results
   (`db/editable.go` decides when a result is editable).
4. `explain.go`, `chart.go`: the two views built from a result.

**You should be able to:** explain where a pending edit lives before commit (the `Grid`), where it
becomes a `db.Change` (`Grid.Changes`), and where it becomes SQL (not in this package).

---

## Stage 7: The web server

`internal/web` is a thin layer: HTTP in, `db.Session` calls out, and one server-side copy of the
things the browser must not be trusted with (plans, safe mode, cached rows).

**Read, in this order**

1. `internal/web/server.go`: `Options`, `Run` (loopback check, the token, printing the URL,
   closing sessions on exit), `Handler` (the full route table, one line per endpoint: read it all,
   it is the API's table of contents), and `api` (the wrapper every handler runs under: origin
   check, `Sec-Fetch-Site`, bearer token or login cookie, panic recovery, JSON limits).
2. `internal/web/auth.go` and `passcode.go`: the optional password login and the lock passcode.
3. `internal/web/sessions.go`: the `session` struct. Read the field comments; they are the design:
   a result cache so edits round-trip through original driver values, stored plans keyed by id,
   jobs, pinned connections per query tab, a second connection for the process list, the idle
   reaper. Then `gate` and `check`: the server-side safe mode.
4. `internal/web/handlers.go`: `meta`, `openSession` (which calls `ui.DefaultConnect`), `rows`,
   `count`, `execPrep` and `exec`, `storePlan`, `plan`, `planAdmin`, `apply`. These eight are the
   core; everything else is a variation.
5. `internal/web/changes.go`: `buildChanges`. The browser sends row indexes and the key values it
   saw; the server builds `db.Change`s from its cached copy and rejects stale ones.
6. `internal/web/stream.go`: `newSSE` and `sendFile`. Job progress and streamed query results.
7. `internal/web/meta.go` and `config_live.go`: what `GET /api/meta` carries (drivers, operators,
   keymap, menus, theme, security flags) and how the config is re-read after the settings dialog
   saves it.

**You should be able to:** pick any route in `Handler`, name the handler, and name the `Session`
method or feature package it ends in.

**Skip for now:** the per-feature handler files (`import.go`, `boards.go`, `users.go`…). Stage 11
pairs each with its package.

---

## Stage 8: The browser app

**Read, in this order**

1. `web/src/main.tsx`: `initToken` (the token comes from the URL fragment and is removed from the
   address bar), the `/api/meta` query, the login and lock wrappers, the five routes (connections,
   workspace, table deep link, saved-query deep link, SQL viewer).
2. `web/src/utils/api.ts`: the typed client. Note the comment: types use the Go field names, the
   server serialises the structs as-is.
3. `web/src/utils/keys.ts`: `canon` (a browser key event to the canonical name the Go side uses,
   with the Mac Option and punctuation cases) and the `Machine`. Open `internal/keymap/prefix.go`
   beside it: same states, same lookup order. `web/tests/keys.test.mjs` pins the behaviour.
4. `web/src/routes/Workspace.tsx`: `SUPPORTED` (the set of actions the browser answers; anything
   not in it is greyed out in the help dialog), the `Machine` wiring around line 220, `act.current`
   (the global action switch), and the `manydb:action` custom event that hands tab-level actions
   to whichever tab is active. The focused context comes from the nearest `data-ctx` attribute.
5. `web/src/components/grid/DataTab.tsx` with `Grid.tsx` and `web/src/utils/pending.ts`: the
   browser's table tab. `keyActions` is the twin of `tableTab.Action`; `pending.ts` is the twin of
   the pending part of `Grid`; the commit sends a `plan` request and shows `PlanDialog` from
   `components/shell/Dialogs.tsx`.
6. `web/src/components/query/QueryTab.tsx`: the twin of `tab_query.go`; `acts` is its action map.
7. `web/src/components/sidebar/Sidebar.tsx` and `web/src/components/shell/Palette.tsx` (Open
   Anything).
8. `web/DESIGN.md`: the design rules; read before touching any component.

**Look for:** server state goes through TanStack Query; the browser keeps only per-viewer
conveniences locally, and anything shared with the terminal goes through `/api/state/*`.

**You should be able to:** take an action name and find both the `case` in `Workspace.tsx` or the
entry in a tab's action map, and the matching `case` in `internal/ui`.

---

## Stage 9: One feature end to end

Now put the layers together. Read the two "request flow" sections at the end of the architecture
doc again, then follow them in the code with the files open.

**A commit from the terminal**

1. `internal/ui/grid.go: SetCell` marks the cell.
2. `internal/ui/app.go: key` → `keymap/prefix.go: Feed` returns `commit`.
3. `internal/ui/app.go: run` → `workspace.go: action` → `workspace.go: commit` →
   `tab_table.go: Commit`.
4. `tab_table.go: Statements` → `grid.go: Changes` → `Session.Plan` (for PostgreSQL:
   `internal/db/postgres/plan.go`, which uses `internal/db/change.go: PlanSQL` with a `Dialect`
   from `internal/db/dialect.go`).
5. `workspace.go: executeWith` → `gate` → `safemode.Level.Gate` → a `confirmDlg` or a password
   `formDlg` from `dialog.go`.
6. `Session.Apply`, then `store.History.Append` with source `gui`, then the grid reloads.

**The same commit from the browser**

1. `web/src/utils/pending.ts` holds the marks; `DataTab.tsx` sends `POST .../plan`.
2. `internal/web/handlers.go: plan` → `changes.go: buildChanges` → `Session.Plan` →
   `handlers.go: storePlan` keeps the statements under a plan id and returns the gate.
3. `Dialogs.tsx: PlanDialog` shows them; `POST .../apply` sends the plan id, never SQL.
4. `handlers.go: apply` → `sessions.go: check` (safe mode again, on the server) → `Session.Apply`
   → `session.record` → history and console.

**Do it yourself for two more features**, writing the chain down the same way:

- Open a table: sidebar `Enter` → `tableTab.Init` → `Columns` and `Rows` (terminal);
  `GET .../objects`, `POST .../rows` (web).
- Run a query: `C-d Enter` → `tab_query.go: runCurrent` → `db.Split` → `Exec` (terminal);
  `POST .../exec` or `exec/stream` (web).

**You should be able to:** read any feature of the product from here on without this file.

---

## Stage 10: The drivers and the shared `internal/db` helpers

**Start with PostgreSQL**, the most complete driver.

1. `internal/db/postgres/postgres.go`: `init` registers; `driver` with its `name` and `adjust`
   fields; `New` (a sibling driver under another name); `connect`, the pool, `use`; then the
   catalog methods.
2. `postgres/meta.go`: the catalog queries behind `Objects`, `Columns`, `Indexes`…
3. `postgres/plan.go`: `Plan`, `PlanAdmin`, `PlanTable`. Compare with `internal/db/change.go:
   PlanSQL` and `dialect.go`: the SQL engines share the planner and differ by dialect.
4. `postgres/exec.go`: `Rows`, `Exec`, `Apply`, cancellation.
5. `postgres/pin.go`: `Pin`, the dedicated connection a query tab can hold.
6. `postgres/users.go`: `UserAdmin`.

**Then a profile**, five minutes: `internal/db/redshift/profile.go` and `internal/db/all/all.go`.
A profile is `postgres.New(name, adjust)` with capabilities switched off. `vertica`, `greenplum`,
`singlestore` are the same pattern. `cockroachdb` is a profile too, but one that keeps every capability: its
differences (schema_locked, the table rebuild, `SHOW CLUSTER QUERIES`) live in `postgres/cockroach.go`, keyed on `s.crdb`.

**Then the differences**

- `mysql/`: same shape as postgres; `mariadb/` reuses it with additions.
- `clickhouse/`, `cassandra/`, `dynamodb/`: SQL-like but with their own `plan.go` (no shared
  planner), and `cassandra` and `dynamodb` have allow-list classifiers (`db/classify_cql.go`,
  `classify_partiql.go`).
- `redis/`, `mongo/`: no SQL at all. `Plan` produces commands and scripts as `Statement.Text`;
  `Exec` parses that text itself (`redis/exec.go`, `mongo/shell.go`).

**The shared helpers**, one sitting each, now that you know who calls them

| File | What it is | Called from |
|---|---|---|
| `db/split.go: Split` | the editor buffer into statements, per dialect | both query tabs |
| `db/classify.go: IsReadOnly` and the `scan` tokenizer | is this batch a read? | safe mode, MCP |
| `db/filter.go: FilterSet`, `Operators` | the filter bar and its WHERE clause | both filter bars, `web/filters.go` |
| `db/editable.go` | when a result can be edited | `resultedit.go`, `web/results.go` |
| `db/change.go`, `dialect.go` | the shared SQL planner | SQL drivers |
| `db/explain.go` | plan trees | `ui/explain.go`, `web/explain.go` |
| `db/chart.go: ParseChart` | the `-- barchart` comment | `ui/chart.go`, `web/query_helpers.go` |
| `db/params.go` | query parameters | `ui/query_params.go`, `web/query_helpers.go` |
| `db/search.go: Search` | search in database | `ui/search.go`, `web/search.go` |
| `db/preimage.go: Preimage` | original values for history | both commit paths |
| `db/ssh.go` | the SSH tunnel | `ui/connect.go` |
| `db/wkb.go`, `image.go`, `format.go` | value decoding for display | grids and quick look |

**You should be able to:** add a capability flag and know every place that has to read it.

---

## Stage 11: The feature packages

Each is a pure package that both front ends call. For each, read the package's main file, then
the two callers, then the component.

| Feature | Package | Terminal | Web server | Browser |
|---|---|---|---|---|
| Import | `internal/importer` | `ui/import.go` | `web/import.go` | `tools/ImportDialog.tsx` |
| Export | `internal/export` | `ui/export.go` | `web/export.go` | `tools/ExportDialog.tsx`, `MultiExportDialog.tsx` |
| Backup, restore | `internal/backup` | `ui/backup.go` | `web/backup.go` | `admin/BackupDialog.tsx` |
| Jobs centre | (in each UI) | `ui/jobs.go` | `web/jobs.go` | `admin/JobsDrawer.tsx` |
| Schema diff, data diff, bulk update, fake data | `internal/tools` | `ui/data_tools.go` | `web/data_tools.go` | `tools/*Diff*.tsx`, `BulkUpdateDialog.tsx`, `FakeDataDialog.tsx` |
| Search in database | `db/search.go` | `ui/search.go` | `web/search.go` | `tools/SearchDialog.tsx` |
| Process list | `db.ProcessLister` | `ui/processes.go` | `web/processes.go` | `tools/ProcessDialog.tsx` |
| Users | `db.UserAdmin` | `ui/users.go` | `web/users.go` | `admin/UsersDialog.tsx` |
| ER diagram | `internal/diagram` | `ui/diagram.go` | `web/diagram.go` | `diagram/` |
| Metrics boards | `internal/board` | `ui/boards.go`, `board_panels.go` | `web/boards.go`, `board_panels.go` | `boards/MetricsTab.tsx` |
| AI assistant | `internal/ai`, `store/chats.go` | `ui/assistant.go`, `chats.go` | `web/assistant.go`, `chats.go` | `assistant/AssistantTab.tsx` |
| MCP server | `internal/mcp` | `ui/mcp.go` | `web/mcp.go` | `admin/McpDialog.tsx` |
| Plugins | `internal/plugin` | `ui/plugins.go` | `web/plugins.go` | `admin/PluginsDialog.tsx` |
| Settings editor | `config/settings.go` | `ui/settings.go` | `web/settings.go` | `admin/SettingsDialog.tsx` |
| Passcode lock | `config` (`[security]`) | `ui/lock.go` | `web/passcode.go` | `shell/Lock.tsx` |
| Console | `store/console.go` | `ui/console.go` | `web/console.go` | `shell/ConsolePane.tsx` |
| SQL beautify | `internal/sqlfmt` | `ui/editor_actions.go` | `web/query_helpers.go` | `query/QueryTab.tsx` |

(Browser paths are under `web/src/components/`.)

Two to read closely because they run other people's code or talk to other programs:

- `internal/mcp/mcp.go`: the tools, token scopes (`read-only`, `read-write`, `full`), and the
  approval flow that `web/mcp.go` and `ui/mcp.go` answer. `readonly_host.go` is the read-only
  wrapper around a session.
- `internal/plugin/script.go`: JavaScript plugins run in goja with a small, read-only API.

**You should be able to:** for any dialog in the product, name the four files in the table row.

---

## Stage 12: Parity, or how a change lands in both UIs

Read `docs/content/docs/development/parity.md` first, then the code it describes:

- `internal/config/parity.go`: `Parity`, every config key with which UI honours it and why not.
- `internal/menus/menus.go` and `dialogs.go` again, now as test fixtures.
- `internal/web/parity.go`: the parser that reads `SUPPORTED` out of `Workspace.tsx` so a Go test
  can compare it with the keymap.
- The tests: `go test ./internal/web ./internal/ui -run Parity` and the `Parity|TestHolds` tests in
  `internal/menus` and `internal/config`. `make parity` runs them all; CI does too.

Then the recipes in `parity.md` for adding an action, a setting, a menu entry and a dialog pair.
They list, in order, the files you touched in Stages 4, 5, 7 and 8.

**You should be able to:** add an action and make `make parity` pass on the first run.

---

## Stage 13: Tests and CI

- `make test`: `go vet` and every unit test. 212 test files; `internal/ui` has 80 and
  `internal/web` 48. Most UI tests drive the Bubble Tea model directly with a fake `ConnectFunc`
  (see `ui/connect.go`).
- `make smoke`: sets `MANYDB_INTEGRATION=1`. The driver integration tests are
  `internal/db/<engine>/<engine>_integration_test.go`; the end-to-end UI tests are
  `internal/ui/e2e_test.go`, `e2e_cassandra_test.go`, `e2e_dynamodb_test.go`; the web one is
  `internal/web/postgres_integration_test.go`. All need `make up` and the ports in
  `docker-compose.yml`.
- `make web-test`: `tsc --noEmit` and the `node --test` suites in `web/tests/`, which cover the
  pure modules in `web/src/utils` (keys, pending, links, selection, wkb…).
- Fuzz tests exist for the statement scanner and classifiers in `internal/db`
  (`docs/content/docs/development/testing.md` lists them).
- `.github/workflows/ci.yml` runs test, parity, web-test and a build; `docs.yml` publishes the docs.

**You should be able to:** name the single test command that covers a change you are about to make.

---

## Stage 14, optional: the docs tooling

`docs/` is a Hugo site (Hextra theme, vendored). `docs/WRITING.md` has the writing rules;
`docs/tools/` holds the screenshot scripts and the demo "shop" seed;
`docs/content/docs/development/documentation.md` explains adding a page and regenerating a
screenshot. Only needed when a change needs a doc page or a new screenshot.

---

## You know the codebase when you can

- Draw the dispatch chain from a key press to a `Session` call in both UIs from memory.
- Say why `apply` takes a plan id and not SQL, and where safe mode is checked twice.
- Explain the `gen` counter in `Workspace` and `session` and what bug it prevents.
- Add a capability to `db.Capabilities`, set it in one driver, and list every reader.
- Add a prefixed action to both UIs and the help screens with `make parity` green.
- Point at the one place a connection is opened, the one list of menu entries, the one keymap.
- Pick any row of the Stage 11 table and read all four files in an hour.
