---
title: CockroachDB
description: What manydb supports on CockroachDB, from the PostgreSQL-wire connection to schema_locked tables, column changes through a table rebuild, SHOW CLUSTER QUERIES, and server-side BACKUP and RESTORE.
weight: 25
---

CockroachDB (`driver = "cockroachdb"`) connects with the [PostgreSQL](../postgresql/) driver and has every feature PostgreSQL has: the grid, edits, the structure, index, foreign key and trigger editors, views, materialized views, functions, procedures, sequences, types, schemas, users, the process list, explain, backup and restore. Where CockroachDB does something differently, manydb uses CockroachDB's own mechanism. This page lists those places. Everything else is on the PostgreSQL page.

## Connecting

The default port is 26257. URLs take `cockroachdb://` or `cockroach://` (and `postgresql://` with `driver = "cockroachdb"`):

```
cockroachdb://manydb@127.0.0.1:26257/manydb?sslmode=verify-full
```

TLS, client certificates, SSH tunnels, `password_cmd` and the keychain work as on PostgreSQL. CockroachDB Cloud needs `sslmode=verify-full`. The status line shows the server's own version (`CockroachDB v26.4.2`).

## Sidebar

`crdb_internal` and `pg_extension` are left out of the schema list. Hidden columns, such as the `rowid` CockroachDB adds to a table without a primary key, are left out of the grid and the structure.

## Counting

The row-count estimate comes from `SHOW STATISTICS`. A table that has never had statistics collected shows no estimate until you count it exactly.

## Structure changes

CockroachDB runs most schema changes as background jobs, and some of them cannot run inside a transaction. manydb works around this as follows. The preview shows every statement before you apply it.

- **`schema_locked` tables.** Since 25.1, CockroachDB locks new tables against schema changes by default. Before a change, manydb unlocks each table the change touches (including the tables that reference it through foreign keys). After the change, it locks them again. The unlock and lock statements run outside the transaction, because CockroachDB allows them only on their own. If the change fails, the tables are locked again, so a table is never left unlocked.
- **DDL stays in the transaction.** `autocommit_before_ddl` is switched off for the transaction (`SET LOCAL`), so a batch of changes commits or rolls back as one.
- **Type changes and reordering columns.** CockroachDB cannot change a column's type in a transaction when the change rewrites data, and it has no way to reorder columns. For these changes, manydb rebuilds the table in the transaction: it creates the new table, copies the rows with `CAST`, and swaps the names. It also brings back the indexes, grants, comments, owned sequences, dependent views and incoming foreign keys. The old table is renamed aside, not dropped and reused.
- **What runs after the commit.** `CREATE TRIGGER` and, when other tables reference the rebuilt table, dropping the old copy cannot run in a transaction on CockroachDB. These statements run right after the commit. In the preview they are marked `-- runs after the commit (CockroachDB cannot do it inside the transaction)`. If one of them fails, the rest of the change is already committed, and the error names the failed statement.
- **Serialization retries.** A transaction that fails with a retryable error (SQLSTATE 40001) is retried up to three times.

**Truncate** with restart identity resets the table's sequences with `ALTER SEQUENCE … RESTART`, because CockroachDB has no `TRUNCATE … RESTART IDENTITY`. **Clone table** copies the structure with `LIKE`. It gives the copy its own sequences, set to the original's current values. **Create database** has no template option.

## Tools

- **Process list** ({{< key "C-d ." >}}) uses `SHOW CLUSTER QUERIES` and lists the queries on every node. Your own session is not listed. Kill runs `CANCEL QUERY`.
- **Users** ({{< key "C-d u" >}}) lists roles with their table grants from `information_schema`. CockroachDB has no column-level grants.
- **Explain** ({{< key "C-d X" >}}) runs `EXPLAIN` and draws the plan tree, with the table and estimated row count of each node.
- **Backup and restore** ({{< key "C-d b" >}}, {{< key "C-d B" >}}) use the server's `BACKUP DATABASE … INTO` and `RESTORE`. The location is a URL the *server* can reach (`nodelocal://1/backups`, `s3://…`, `gs://…`, `azure://…`), so no file goes through manydb. A restore with a new database name runs `RESTORE … WITH new_db_name`. A restore over the current database first restores into a new database. It then renames the current one to `<db>_before_restore_<time>` and keeps it, so nothing is lost.

## Safe mode and MCP

The read-only check knows CockroachDB's `SELECT … FROM [statement]` form. It treats the bracketed statement as a write unless that statement is a read. MCP sessions run in `READ ONLY` transactions and refuse `crdb_internal` function calls.

## Limits

- The unlock and lock of `schema_locked` and the post-commit statements above are not part of the transaction. The preview marks each one.
- `crdb_internal` tables need `allow_unsafe_internals`, so manydb does not use them.
