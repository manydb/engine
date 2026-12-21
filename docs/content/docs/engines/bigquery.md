---
title: BigQuery
description: What webtuidb supports on Google BigQuery over its REST API, and how to authenticate.
weight: 106
---

BigQuery (`driver = "bigquery"`) is reached over its **REST API**, with no Google client libraries in the binary. **Database** is the project id; datasets are the schemas.

```toml
[[connection]]
name = "events"
driver = "bigquery"
database = "my-project"
options = { dataset = "analytics", location = "EU", credentials = "~/keys/reader.json" }
```

As a URL: `bigquery:///my-project?dataset=analytics`.

Authentication, first match wins:

1. the password field as a ready access token (`password_cmd = "gcloud auth print-access-token"` gives a fresh one per connect);
2. `options.credentials`, else `$GOOGLE_APPLICATION_CREDENTIALS`: a service-account key or a user credentials file;
3. the file `gcloud auth application-default login` writes;
4. nothing, when **Host** names an emulator or private endpoint (`host = "localhost:9050"`).

## What works

- Datasets, tables, views and materialized views; columns with nested types, primary and foreign keys (informational in BigQuery).
- Browsing with filters and paging; row counts from the table's metadata (no query cost); long jobs are polled and cancelled on the server when you cancel.
- Editing rows: values are bound with the column's type (`INT64`, `NUMERIC`, `DATE`, ...), read from the table's schema.
- The structure editor (add, rename, drop columns; change type; drop NOT NULL; set and drop defaults; rename table); clone with `COPY` / `LIKE`; create and drop datasets.

## Details and limits

- **Tested against a simulated API and the open-source emulator**, not a Google project. Check a statement in Preview before sending it.
- **No transactions.** A batch is applied statement by statement; when one fails the error says how many were already applied.
- Queries cost money: every statement in the editor is a query job. Browsing a table is a `SELECT` with a `LIMIT`, which BigQuery still bills for the columns read.
- A filter value is typed text. When BigQuery refuses to compare it with a numeric column, webtuidb retries once with number-looking values sent as numbers.
- `ARRAY` and `STRUCT` cells are shown as JSON and cannot be edited in the grid.
- No indexes, triggers, process list or user management; an existing column cannot be made REQUIRED.
