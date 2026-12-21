<div align="center">
    <img src="docs/static/images/logo.svg" title="webtuidb" alt="webtuidb logo" width="120" />
    <h1>webtuidb</h1>
    <p>
        One database client for the terminal and the browser.
        <br>
        PostgreSQL, MySQL, MariaDB, SQLite, DuckDB, SQL Server, Oracle, ClickHouse, Snowflake, BigQuery, Cassandra, DynamoDB, Redis and MongoDB, driven by tmux-style keys.
    </p>
    <a href="https://outofmemry.github.io/webtuidb/docs/">Documentation</a>
    ·
    <a href="https://github.com/outofmemry/webtuidb/releases/latest">Releases</a>
    <p>
        <a href="https://github.com/outofmemry/webtuidb/releases/latest"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/release/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;label=RELEASE&amp;logo=lu:Tag&amp;valueColor=60A5FA" /><img alt="Latest release" src="https://shieldcn.dev/github/release/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;label=RELEASE&amp;logo=lu:Tag&amp;valueColor=2563EB" /></picture></a>
        <a href="https://github.com/outofmemry/webtuidb/releases"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/downloads/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;label=DOWNLOADS&amp;logo=lu:CloudDownload&amp;valueColor=A78BFA" /><img alt="Total downloads" src="https://shieldcn.dev/github/downloads/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;label=DOWNLOADS&amp;logo=lu:CloudDownload&amp;valueColor=7C3AED" /></picture></a>
        <a href="https://github.com/outofmemry/webtuidb/actions/workflows/ci.yml"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/ci/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;workflow=ci.yml&amp;label=BUILD&amp;logo=lu:Hammer" /><img alt="CI build status" src="https://shieldcn.dev/github/ci/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;workflow=ci.yml&amp;label=BUILD&amp;logo=lu:Hammer" /></picture></a>
        <a href="https://github.com/outofmemry/webtuidb/stargazers"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/github/stars/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;label=STARS&amp;logo=lu:Star&amp;valueColor=FBBF24" /><img alt="GitHub stars" src="https://shieldcn.dev/github/stars/outofmemry/webtuidb.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;label=STARS&amp;logo=lu:Star&amp;valueColor=B45309" /></picture></a>
        <a href="https://outofmemry.github.io/webtuidb/docs/"><picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/DOCS-READ.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=lu:BookOpen&amp;valueColor=60A5FA" /><img alt="Read the documentation" src="https://shieldcn.dev/badge/DOCS-READ.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=lu:BookOpen&amp;valueColor=2563EB" /></picture></a>
        <br>
        <picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/GO-1.27.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=go&amp;valueColor=22D3EE" /><img alt="Go 1.27" src="https://shieldcn.dev/badge/GO-1.27.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=go&amp;valueColor=0891B2" /></picture>
        <picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/RUNS%20IN-TERMINAL%20%2B%20BROWSER.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=lu:SquareTerminal&amp;valueColor=A78BFA" /><img alt="Runs in the terminal and the browser" src="https://shieldcn.dev/badge/RUNS%20IN-TERMINAL%20%2B%20BROWSER.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=lu:SquareTerminal&amp;valueColor=7C3AED" /></picture>
        <picture><source media="(prefers-color-scheme: dark)" srcset="https://shieldcn.dev/badge/OS-LINUX%20%C2%B7%20MACOS%20%C2%B7%20WINDOWS.svg?variant=ghost&amp;font=geist-mono&amp;mode=dark&amp;logo=lu:Monitor" /><img alt="Linux, macOS and Windows" src="https://shieldcn.dev/badge/OS-LINUX%20%C2%B7%20MACOS%20%C2%B7%20WINDOWS.svg?variant=ghost&amp;font=geist-mono&amp;mode=light&amp;logo=lu:Monitor" /></picture>
    </p>
</div>

webtuidb starts in the terminal. Add `--frontend` and the same engine serves a browser app instead, with the same connections, history, saved queries and safe mode.

## Install
> [!NOTE]
> webtuidb is in early release. If something breaks, please [open an issue](https://github.com/outofmemry/webtuidb/issues).

### Option 1: Homebrew

```bash
brew install outofmemry/tap/webtuidb          # the latest release
```

```bash
brew install --HEAD outofmemry/tap/webtuidb   # or build the dev branch (needs Go and Node, which brew installs)
```

### Option 2: a release binary

Download the archive for your system (Linux, macOS or Windows; amd64 or arm64) from the [latest release](https://github.com/outofmemry/webtuidb/releases/latest), unpack it and put `webtuidb` on your `PATH`.

### Option 3: from source

Needs Go, and Node 22.18+ for the web app.

```bash
make web build      # builds web/ into the binary, then go build -o webtuidb .
```

Plain `make build` works without Node, but then `--frontend` serves the API only.

**Docker.** The image serves the web UI on port 7788. It listens on `0.0.0.0` over plain HTTP, so it refuses to start unless `WEBTUIDB_PASSWORD` or `WEBTUIDB_TOKEN` is set. Mount your config so it sees your connections, and put TLS in front of anything beyond your own machine.

```bash
docker build -t webtuidb . && docker run -p 127.0.0.1:7788:7788 -e WEBTUIDB_PASSWORD='choose-one' \
  --user $(id -u) -v ~/.config/webtuidb:/home/nonroot/.config/webtuidb webtuidb
```

**Updates.** Each time webtuidb starts it checks for a newer release in the background, installs it, and uses it from the next start. Homebrew installs are left to `brew upgrade`. Turn it off with `[general] auto_update = false`.

## Run it

```bash
webtuidb                    # the connection list
webtuidb pg-local           # connect to a saved connection
webtuidb 'postgresql://user:pw@host/db?name=Prod&env=production'
webtuidb --frontend --open  # the browser app at http://127.0.0.1:7788
webtuidb --mcp              # the MCP server over stdio
```

Every action is **prefix, then a key**. The default prefix is `Ctrl+d`; press `Ctrl+d ?` for the keys of the pane you are in. Start with [your first connection](https://outofmemry.github.io/webtuidb/docs/getting-started/first-connection/).

## What it does
- **Fourteen engines, one interface.** PostgreSQL, MySQL, MariaDB, SQLite, DuckDB, SQL Server, Oracle, ClickHouse, Snowflake, BigQuery, Cassandra, DynamoDB, Redis and MongoDB. CockroachDB, Redshift, Greenplum and Vertica run on the PostgreSQL driver and SingleStore on MySQL's. SQLite needs no server at all: `webtuidb sqlite:///path/to/file.db`.
- **Edits wait for you.** Changes to cells and rows are kept as pending changes. You can preview the exact SQL, commit it, or discard it.
- **Safe mode per connection.** Alert modes show you the statements and ask before running them. Safe modes ask for the database password.
- **Audit log, masking, read-only.** Log every statement that reaches a server, hide sensitive columns on a connection (for agents too), or refuse writes on it altogether.
- **The terminal and the browser stay in step.** Both UIs have the same actions, menus, key bindings and settings, and CI checks that they match.
- **Keys you can rebind.** The prefix and every prefixed action can be changed in `~/.config/webtuidb/config.toml`, the way tmux bindings are.
- **Tools beyond the grid.** A SQL editor with charts and EXPLAIN, a structure editor, an ER diagram, schema and data diff, import and export (CSV, JSON, SQL, Excel, Parquet), backup and restore, a process list, metrics boards, scheduled queries with alerts, notebook reports, an AI assistant and plugins.
- **Every Ghostty theme.** All 1,200+ of Ghostty's themes, in both UIs: set `[theme] name = "Catppuccin Mocha"`, or pick one in settings.
- **For your agent.** `webtuidb --mcp` lets Claude Code, Codex, Cursor or VS Code work with your connections, and each connection's safe mode still applies. `webtuidb -mcp-config claude-code` prints the entry for your client.

The full guide is at [outofmemry.github.io/webtuidb](https://outofmemry.github.io/webtuidb/docs/).

<p align="center"><img src="docs/static/img/web/browsing-grid-overview.png" width="800" alt="The web UI showing a table in the data grid"></p>
<p align="center"><img src="docs/static/img/tui/browsing-grid-overview.png" width="800" alt="The terminal UI showing the same table"></p>

## Development
```bash
make up          # seeded test databases in docker compose on 127.0.0.1 (user and password: webtuidb)
make test        # go vet and unit tests
make web-test    # web app typecheck and unit tests
make smoke       # driver integration tests for every engine, and end-to-end UI tests (needs make up)
make parity      # both UIs expose the same menus, actions and config keys
make release     # all archives into dist/ with goreleaser; nothing is published
make docs-serve  # preview the docs at http://localhost:1313/webtuidb/
make down
```

For the web app, run `webtuidb --frontend` and then `cd web && npm run dev`, which proxies `/api` to port 7788. The landing page is in `website/` (`npm run dev`, port 3100).

Layout: `internal/db`, `internal/store`, `internal/config` and `internal/safemode` (the engine), `internal/ui` (the terminal UI, Bubble Tea), `web/` (the browser app) and `internal/web` (its server), `docs/` (Hugo site), `website/` (landing page).

## Contributing
Before contributing, please read the [contributing guide](docs/content/docs/development/contributing.md).

## Credits

### We believe in open source
webtuidb exists because other people published their work for anyone to build on. Every line of the engine, both UIs, the docs and the landing page is in this repository, so you can read exactly what runs against your databases.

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
