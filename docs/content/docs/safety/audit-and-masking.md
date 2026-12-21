---
title: Audit log and column masking
description: Logging every statement that reaches a server, and hiding sensitive columns on a connection, in the terminal, the browser and for agents.
weight: 15
---

Two per-installation protections sit between both front ends (and the MCP server) and the drivers, so they hold the same way wherever a connection is used.

## Audit log

```toml
[security]
audit = true
audit_file = ""     # default: audit.log in the data folder (~/.local/share/webtuidb)
```

With `audit = true`, every statement that reaches a server is appended to the log as one JSON line: the time, the front end (`tui`, `web`, `mcp`, `schedule`, `notebook`), the operating-system user, the connection, the database, the statement, whether it worked, the error, the duration and the row count. Changes made through the grid are logged in their display form, so a password the planner hides stays hidden.

- **A write that cannot be logged is not run.** If the log cannot be written, statements that change data are refused with the reason.
- The file is created with mode 0600, rotated to `audit.log.1` at 64 MB, and statements longer than 64 KB are cut.
- Read it with **Open anything → Audit log** (this connection, or all with `a` / the checkbox), or from a shell:

```sh
webtuidb -audit                         # the newest 200 entries, oldest first
webtuidb -audit -audit-filter prod      # entries mentioning "prod"
webtuidb -audit -audit-last 0           # all of them
```

Details and limits: the log records what webtuidb sent, on this machine. It is a file the same user can edit, so it is a record for review, not tamper-proof evidence. Catalog browsing (listing tables, reading rows of a table tab) is not logged; statements are.

## Column masking

```toml
[[connection]]
name = "prod"
# ...
mask = ["email", "users.api_token", "hr.staff.salary", "*.secret_*"]
```

Each entry is `column`, `table.column` or `schema.table.column`; every part is a name or a pattern with `*` and `?`, matched without regard to case. The connection form has the same field (**Mask columns**, comma separated).

A masked value reads as `••••••` in the grid, in query results, in exports, in notebook reports and in what an agent receives over MCP. NULL stays NULL.

- In the result of a free statement the table is often not knowable, so a column is masked **by its name alone**, whatever table a rule names. Hiding too much is the safe side.
- A row identified only by a masked value cannot be edited (its `WHERE` would compare with the placeholder), and the placeholder itself is never written back. A masked column can still be given a new value.
- The process list hides statement text on a connection with masks: a running statement can carry the values.
- A mask entry that could never match (four parts, a broken pattern) is an error when the connection is loaded.

Details and limits: masking is a guard against showing, exporting or handing an agent values by accident. It is **not access control**: `SELECT email AS e` or `substr(email, 1, 3)` returns the data under another name, and a filter can probe a value. Revoke the column in the database for that.
