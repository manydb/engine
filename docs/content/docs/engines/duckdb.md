---
title: DuckDB
description: What webtuidb supports on DuckDB, how it runs the duckdb command-line tool, and what that means.
weight: 102
---

DuckDB (`driver = "duckdb"`) opens a local file. DuckDB has no pure-Go client and the release binaries are built without cgo, so webtuidb runs the **`duckdb` command-line tool**, once per call. Install it (`brew install duckdb`, or see duckdb.org) or point the connection at it:

```toml
[[connection]]
name = "analytics"
driver = "duckdb"
database = "~/data/analytics.duckdb"
tools = { duckdb = "/opt/homebrew/bin/duckdb" }   # only when it is not on the PATH
```

As a URL: `duckdb:///absolute/path.duckdb`.

## What works

- Schemas, tables, views and sequences; columns, primary keys, unique constraints, indexes and foreign keys; the DDL DuckDB keeps.
- Browsing, filters (case-insensitive `ILIKE`), paging, row estimates; editing rows, applied in one transaction.
- The structure editor adds, renames and drops columns and changes a column's type, NULL-ability and default.
- `EXPLAIN` as a tree (from DuckDB's JSON plan); lists and structs are shown as JSON text.
- Everything DuckDB itself reads: `SELECT * FROM 'file.parquet'`, `read_csv(...)`, and so on.

## Details and limits

- **One process per call.** The file is opened and closed by every statement, so nothing stays locked while webtuidb is idle, but session state (temporary tables, `SET`, an open `BEGIN`) does not carry from one statement to the next. Changes made through the grid are sent as one transaction in one call.
- Calls run one at a time: DuckDB lets a single process write a file.
- The tool does not report how many rows a statement changed, so `UPDATE` and `DELETE` answer "OK" without a count.
- Values are bound as literals (the tool has no parameters); they are quoted by webtuidb.
- An in-memory database (`:memory:`) is refused: it could not outlive one statement.
- DuckDB cannot drop a constraint or alter a table that an index depends on; keys and foreign keys are set at `CREATE TABLE`.
- Timestamps with time zone are printed in UTC whatever the machine's zone.
