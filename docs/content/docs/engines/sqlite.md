---
title: SQLite
description: What webtuidb supports on SQLite, a database in one local file opened without a server.
weight: 101
---

SQLite (`driver = "sqlite"`) opens a local file with a pure-Go driver, so it works in every release binary. The connection has one field that matters: **Database**, the path of the file (`~` expands; a relative path is relative to where webtuidb was started). There is no host, login or SSH tunnel.

```toml
[[connection]]
name = "notes"
driver = "sqlite"
database = "~/data/notes.db"
```

As a URL: `sqlite:///absolute/path.db` or `sqlite://relative/path.db`.

## What works

- Tables and views in the sidebar; columns, indexes (partial ones with their condition), foreign keys and triggers; the DDL view shows the statements SQLite itself keeps.
- Browsing, filters, sorting, paging; editing rows as pending changes, committed in one transaction.
- The structure editor can add, rename and drop columns, add and drop indexes, and rename the table.
- `EXPLAIN QUERY PLAN` as a tree, and a pinned connection for `BEGIN ... COMMIT` in the editor.
- A `CREATE TRIGGER ... BEGIN ...; END` statement is kept whole by the statement splitter.
- `read_only = true` opens the file itself read-only, not only the statement check.

## Details and limits

- Foreign keys are enforced (`PRAGMA foreign_keys = 1` on every connection) and a busy database is waited on for five seconds.
- A file that does not exist is created when its folder exists; a missing folder is an error, and a read-only connection never creates a file.
- SQLite cannot change the type, NULL-ability or default of an existing column, nor add or drop a primary key or foreign key after `CREATE TABLE`. The structure editor says so instead of sending a statement that fails.
- `TRUNCATE` is `DELETE FROM`, and there is no `DEFAULT` keyword in `VALUES`: a cell set to its default is left out of the `INSERT`.
- A `DATE` column is shown as its text; `DATETIME` and `TIMESTAMP` columns are parsed as timestamps when their text is one.
- `:memory:` works, on a single connection, and is gone when the connection closes.
