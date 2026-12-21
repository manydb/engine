---
title: Snowflake
description: What webtuidb supports on Snowflake over its SQL API, and how to authenticate.
weight: 105
---

Snowflake (`driver = "snowflake"`) is reached over its **SQL API** (HTTPS), with no Snowflake client in the binary. **Host** is the account identifier (`myorg-myaccount`). The SQL API takes no password login; use one of:

- a **programmatic access token** or OAuth token in the password field (or `password_cmd`);
- a **key pair**: `user` plus `ssl_key`, the path of the unencrypted private key (PKCS#8 or PKCS#1 PEM).

```toml
[[connection]]
name = "warehouse"
driver = "snowflake"
host = "myorg-myaccount"
user = "REPORTING"
ssl_key = "~/.snowflake/rsa_key.p8"
database = "ANALYTICS"
options = { warehouse = "COMPUTE_WH", role = "ANALYST", schema = "PUBLIC" }
```

## What works

- Databases, schemas, tables, views, materialized views and sequences; columns, primary keys and foreign keys; DDL from `GET_DDL`.
- Browsing with filters (`ILIKE`), paging, row counts from `INFORMATION_SCHEMA`; long statements are polled and cancelled on the server when you cancel.
- Editing rows: a batch is sent as one multi-statement request wrapped in a transaction.
- The structure editor (add, rename, drop columns; change type and NULL-ability; drop a default; primary key and foreign keys); clone with `CLONE`.
- `EXPLAIN USING TEXT`.

## Details and limits

- **Tested against a simulated API only.** There is no Snowflake emulator, so this driver's tests run against a fake server built from Snowflake's documentation. Treat it as new: check a statement in Preview before sending it, and report what differs.
- Each request is its own session: `USE`, session variables and an open transaction do not carry over. The database and schema shown in the sidebar are sent with every request.
- Values are inlined as literals (the API cannot bind in a multi-statement request).
- When an atomic batch fails, the API does not say which statement failed; its message names the problem.
- No indexes (Snowflake has none), triggers, process list or user management. A column's default cannot be changed after creation, only dropped.
- There is no `INSERT ... DEFAULT VALUES`: a new row needs at least one value.
