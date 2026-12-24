<div align="center">
    <img src="https://raw.githubusercontent.com/manydb/docs/main/static/images/logo.svg" title="manydb" alt="manydb logo" width="120" />
    <h1>manydb</h1>
    <p>
        One database client for the terminal and the browser.
        <br>
        PostgreSQL, MySQL, MariaDB, SQLite, DuckDB, SQL Server, Oracle, ClickHouse, Snowflake, BigQuery, Cassandra, DynamoDB, Redis, MongoDB, libSQL, Turso, Cloudflare D1, Athena, Elasticsearch and InfluxDB, driven by tmux-style keys.
    </p>
    <a href="https://github.com/manydb/docs/tree/main/content/docs">Documentation</a>
    ·
    <a href="https://github.com/manydb/engine/releases/latest">Releases</a>
    <p>
        <a href="https://github.com/manydb/engine/releases/latest"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/release/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;label=RELEASE&amp;logo=lu:Tag&amp;valueColor=60A5FA" /><img alt="Latest release" src="https://shieldcn.dev/github/release/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;label=RELEASE&amp;logo=lu:Tag&amp;valueColor=2563EB" /></picture></a>
        <a href="https://github.com/manydb/engine/releases"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/downloads/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;label=DOWNLOADS&amp;logo=lu:CloudDownload&amp;valueColor=A78BFA" /><img alt="Total downloads" src="https://shieldcn.dev/github/downloads/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;label=DOWNLOADS&amp;logo=lu:CloudDownload&amp;valueColor=7C3AED" /></picture></a>
        <a href="https://github.com/manydb/engine/actions/workflows/ci.yml"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/ci/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;workflow=ci.yml&amp;label=BUILD&amp;logo=lu:Hammer" /><img alt="CI build status" src="https://shieldcn.dev/github/ci/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;workflow=ci.yml&amp;label=BUILD&amp;logo=lu:Hammer" /></picture></a>
        <a href="https://github.com/manydb/engine/stargazers"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/stars/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;label=STARS&amp;logo=lu:Star&amp;valueColor=FBBF24" /><img alt="GitHub stars" src="https://shieldcn.dev/github/stars/manydb/engine.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;label=STARS&amp;logo=lu:Star&amp;valueColor=B45309" /></picture></a>
        <a href="https://github.com/manydb/docs/tree/main/content/docs"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/DOCS-READ.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=lu:BookOpen&amp;valueColor=60A5FA" /><img alt="Read the documentation" src="https://shieldcn.dev/badge/DOCS-READ.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=lu:BookOpen&amp;valueColor=2563EB" /></picture></a>
        <br>
        <picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/GO-1.27.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=go&amp;valueColor=22D3EE" /><img alt="Go 1.27" src="https://shieldcn.dev/badge/GO-1.27.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=go&amp;valueColor=0891B2" /></picture>
        <picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/RUNS%20IN-TERMINAL%20%2B%20BROWSER.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=lu:SquareTerminal&amp;valueColor=A78BFA" /><img alt="Runs in the terminal and the browser" src="https://shieldcn.dev/badge/RUNS%20IN-TERMINAL%20%2B%20BROWSER.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=lu:SquareTerminal&amp;valueColor=7C3AED" /></picture>
        <picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/OS-LINUX%20%C2%B7%20MACOS%20%C2%B7%20WINDOWS.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=lu:Monitor" /><img alt="Linux, macOS and Windows" src="https://shieldcn.dev/badge/OS-LINUX%20%C2%B7%20MACOS%20%C2%B7%20WINDOWS.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=lu:Monitor" /></picture>
    </p>
</div>

manydb starts in the terminal. Add `--frontend` and the same engine serves a browser app instead, with the same connections, history, saved queries and safe mode.

## Install
> [!NOTE]
> manydb is in early release. If something breaks, please [open an issue](https://github.com/manydb/engine/issues).

### Option 1: Homebrew

```bash
brew install manydb/tap/manydb          # the latest release
```

```bash
brew install --HEAD manydb/tap/manydb   # or build the dev branch (needs Go, which brew installs)
```

### Option 2: a release binary

Download the archive for your system (Linux, macOS or Windows; amd64 or arm64) from the [latest release](https://github.com/manydb/engine/releases/latest), unpack it and put `manydb` on your `PATH`.

### Option 3: from source

Needs Go. The web app is downloaded as a pinned build, so Node is not needed.

```bash
make web build      # fetches the web app pinned in web.lock, then go build -o manydb .
```

Plain `make build` works without Node, but then `--frontend` serves the API only.

**Docker.** The image serves the web UI on port 7788. It listens on `0.0.0.0` over plain HTTP, so it refuses to start unless `MANYDB_PASSWORD` or `MANYDB_TOKEN` is set. Mount your two manydb folders so it sees your connections and settings and keeps your history, and put TLS in front of anything beyond your own machine.

```bash
docker build -t manydb .
mkdir -p ~/.config/manydb ~/.local/share/manydb   # or Docker on Linux creates them, owned by root
docker run --rm -p 127.0.0.1:7788:7788 -e MANYDB_PASSWORD='choose-one' --user "$(id -u):$(id -g)" \
  -v ~/.config/manydb:/home/nonroot/.config/manydb \
  -v ~/.local/share/manydb:/home/nonroot/.local/share/manydb \
  manydb
```

**Updates.** Each time manydb starts it checks for a newer release in the background, installs it, and uses it from the next start. Homebrew installs are left to `brew upgrade`. Turn it off with `[general] auto_update = false`.

## Run it

```bash
manydb                    # the connection list
manydb pg-local           # connect to a saved connection
manydb 'postgresql://user:pw@host/db?name=Prod&env=production'
manydb --frontend --open  # the browser app at http://127.0.0.1:7788
manydb --mcp              # the MCP server over stdio
```

Every action is **prefix, then a key**. The default prefix is `Ctrl+d`; press `Ctrl+d ?` for the keys of the pane you are in. Start with [your first connection](https://github.com/manydb/docs/tree/main/content/docs/getting-started/first-connection.md).

## What it does
- **Twenty engines, one interface.** PostgreSQL, MySQL, MariaDB, SQLite, DuckDB, SQL Server, Oracle, ClickHouse, Snowflake, BigQuery, Cassandra, DynamoDB, Redis, MongoDB, libSQL, Turso, Cloudflare D1, Athena, Elasticsearch and InfluxDB. OpenSearch runs on the Elasticsearch driver, CockroachDB, Redshift, Greenplum and Vertica run on the PostgreSQL driver and SingleStore on MySQL's. SQLite needs no server at all: `manydb sqlite:///path/to/file.db`.
- **Edits wait for you.** Changes to cells and rows are kept as pending changes. You can preview the exact SQL, commit it, or discard it.
- **Safe mode per connection.** Alert modes show you the statements and ask before running them. Safe modes ask for the database password.
- **Audit log, masking, read-only.** Log every statement that reaches a server, hide sensitive columns on a connection (for agents too), or refuse writes on it altogether.
- **The terminal and the browser stay in step.** Both UIs have the same actions, menus, key bindings and settings, and CI checks that they match.
- **Keys you can rebind.** The prefix and every prefixed action can be changed in `~/.config/manydb/config.toml`, the way tmux bindings are.
- **Tools beyond the grid.** A SQL editor with charts and EXPLAIN, a structure editor, an ER diagram, schema and data diff, import and export (CSV, JSON, SQL, Excel, Parquet), backup and restore, a process list, metrics boards, scheduled queries with alerts, notebook reports, an AI assistant and plugins.
- **Every Ghostty theme.** All 1,200+ of Ghostty's themes, in both UIs: set `[theme] name = "Catppuccin Mocha"`, or pick one in settings.
- **For your agent.** `manydb --mcp` lets Claude Code, Codex, Cursor or VS Code work with your connections. Safe mode is for the two UIs and does not cover it: over stdio, statements that may write are refused unless you turn `approval_for_unsafe` off, a token can be limited to reads, and a read-only connection stays read-only. `manydb -mcp-config claude-code` prints the entry for your client.

The full guide is in the [docs repository](https://github.com/manydb/docs/tree/main/content/docs).

<p align="center"><img src="https://raw.githubusercontent.com/manydb/docs/main/static/img/web/browsing-grid-overview.png" width="800" alt="The web UI showing a table in the data grid"></p>
<p align="center"><img src="https://raw.githubusercontent.com/manydb/docs/main/static/img/tui/browsing-grid-overview.png" width="800" alt="The terminal UI showing the same table"></p>

## Development
```bash
make up          # seeded test databases in docker compose on 127.0.0.1 (user and password: manydb)
make test        # go vet and unit tests
make smoke       # driver integration tests for every engine, and end-to-end UI tests (needs make up)
make parity      # both UIs expose the same menus, actions and config keys
make release     # all archives into dist/ with goreleaser; nothing is published
make down
```

The web app is its own repository, [manydb/web](https://github.com/manydb/web). To work on it, clone it next to this one, run `manydb --frontend` here and `npm run dev` there, which proxies `/api` to port 7788. `make web WEB_DIR=../web` embeds that checkout instead of the pinned build, and `make parity` compares the two UIs against it.

Layout: `internal/db`, `internal/store`, `internal/config` and `internal/safemode` (the engine), `internal/ui` (the terminal UI, Bubble Tea), `internal/web` (the server behind the browser app). The browser app is [manydb/web](https://github.com/manydb/web), the docs are [manydb/docs](https://github.com/manydb/docs) and the landing page is [manydb/website](https://github.com/manydb/website).

## Contributing
Before contributing, please read the [contributing guide](https://github.com/manydb/docs/blob/main/content/docs/development/contributing.md).

## Credits

### We believe in open source
manydb exists because other people published their work for anyone to build on. Every line of it is public too: the engine and the terminal UI here, the browser app in [manydb/web](https://github.com/manydb/web), the docs in [manydb/docs](https://github.com/manydb/docs) and the landing page in [manydb/website](https://github.com/manydb/website). You can read exactly what runs against your databases.

### Charm
The terminal UI is built on [Bubble Tea](https://github.com/charmbracelet/bubbletea) and [Lip Gloss](https://github.com/charmbracelet/lipgloss).

### TanStack and CodeMirror
The browser app uses [TanStack](https://tanstack.com) Router, Query, Table and Virtual, and the SQL editor is [CodeMirror](https://codemirror.net).

### TablePlus
The workflow takes its lead from [TablePlus](https://tableplus.com): pending changes you commit on purpose, and safe modes that ask before anything runs.

### Ghostty themes
The themes are the ones [Ghostty](https://ghostty.org) ships, from [iTerm2-Color-Schemes](https://github.com/mbadolato/iTerm2-Color-Schemes) (MIT).

### Tokyo Night, Simple Icons and Hextra
The colours come from the [Tokyo Night](https://github.com/tokyo-night/tokyo-night-vscode-theme) palette. The engine logos are from [Simple Icons](https://simpleicons.org), and the docs run on [Hugo](https://gohugo.io) with the [Hextra](https://github.com/imfing/hextra) theme.
