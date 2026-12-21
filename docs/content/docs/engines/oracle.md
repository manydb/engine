---
title: Oracle
description: What webtuidb supports on Oracle Database 12c and later.
weight: 104
---

Oracle (`driver = "oracle"`, default port 1521) uses a pure-Go driver: no Oracle client is needed. **Database** is the service name; set `options = { sid = "XE" }` to connect by SID instead.

```toml
[[connection]]
name = "hr"
driver = "oracle"
host = "ora.example.com"
user = "hr"
password_cmd = "pass show hr"
database = "FREEPDB1"
```

As a URL: `oracle://user:password@host:1521/SERVICE`.

## What works

- Schemas (users), tables, views, materialized views, procedures, functions and sequences; columns with identity and virtual columns, indexes, triggers, foreign keys; DDL from `DBMS_METADATA`.
- Browsing with `OFFSET ... FETCH` paging, filters, row estimates from the statistics.
- Editing rows in one transaction; the structure editor (add, rename, drop and `MODIFY` columns, primary key, indexes, foreign keys, rename table).
- PL/SQL: an anonymous block or a `CREATE PROCEDURE / FUNCTION / TRIGGER / PACKAGE` runs to a line holding only `/`, and `q'[...]'` literals are understood by the statement splitter and the safe-mode check.

## Details and limits

- Needs 12c or later (row limiting and the identity columns of the catalog).
- Names are case-sensitive once quoted, and webtuidb quotes them: a table created as `orders` is `ORDERS`.
- Dates and timestamps are read and written as ISO text (`NLS_DATE_FORMAT` and friends are set on every connection), so a typed `2026-01-31 12:00:00` is stored as that.
- DDL commits whatever came before it, so a batch holding DDL is applied statement by statement and the error says what stayed applied.
- There is no `INSERT ... DEFAULT VALUES`: a new row needs at least one value. An empty string is NULL, as always in Oracle.
- No plan view, process list or user management yet; a schema is a user (`CREATE USER`), so there is no create/drop schema.
- A whole number is shown as a number; a `NUMBER` with decimals or too many digits for 64 bits is shown as exact text.
