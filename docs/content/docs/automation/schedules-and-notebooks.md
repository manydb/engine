---
title: Scheduled queries and notebooks
description: Running read-only queries on a timer with alerts, and turning a SQL file into a shareable report.
weight: 35
---

## Scheduled queries

```toml
[[schedule]]
name = "failed jobs"
connection = "prod"
query = "SELECT count(*) FROM jobs WHERE state = 'failed'"
every = "5m"            # 10s at the least
alert = "> 0"           # optional
notify = "terminal-notifier -message \"$WEBTUIDB_MESSAGE\""   # optional
```

Whichever front end is running (the terminal UI, or the web server) runs the schedules; when both run, one of them does and the other shows what it logged. **Open anything → Scheduled queries** lists each schedule with its state (not run yet, ok, ALERT, error), the last value and row count, and runs one on demand.

`alert` is a condition that is checked after every run:

| Alert | Fires when |
|---|---|
| `> 0`, `value <= 0.5`, `= 1`, `!= 0` | the first value of the first row compares so (a number, or true / false) |
| `rows > 100`, `rows = 0` | the row count compares so |
| `changed` | the first value differs from the previous successful run |

When an alert starts, and when it clears, both front ends show a message. `notify` is a shell command run when an alert starts; the alert is in its environment (`WEBTUIDB_SCHEDULE`, `WEBTUIDB_CONNECTION`, `WEBTUIDB_VALUE`, `WEBTUIDB_ROWS`, `WEBTUIDB_ALERT`, `WEBTUIDB_MESSAGE`), never spliced into the command line.

Details and limits:

- A schedule **only reads**. A query that changes data (or is more than one statement) is refused every time it would run; nothing asks before an unattended statement.
- Each run opens the connection, runs the query (60 seconds at most, or the interval when shorter) and closes it. Masks, `read_only` and the audit log apply.
- A failed run says nothing about the condition: an alert that was on stays on until a run succeeds without it.
- Runs are appended to `schedule.log` in the data folder. Schedules run only while webtuidb is running; for unattended monitoring keep `webtuidb --frontend` running.
- A mistake in a `[[schedule]]` entry is reported in the dialog with the entry's name; the app still starts.

## Notebooks

A notebook is a SQL file. The comment above a statement is its note, a `-- name:` line is a heading, and a chart comment asks for a chart:

```sql
-- name: Signups by month
-- Counted from the events table; March includes the import.
-- barchart x: month, y: signups
SELECT strftime('%Y-%m', at) AS month, count(*) AS signups FROM events GROUP BY 1 ORDER BY 1;
```

**Open anything → Save a notebook report** runs the editor's text and saves one file: the notes, each statement, its result as a table and its chart. HTML is self-contained (no scripts, no outside requests, charts as inline SVG); Markdown has the tables and suits a pull request or a wiki. From a shell:

```sh
webtuidb -notebook report.sql -notebook-connection prod                    # writes report.html
webtuidb -notebook report.sql -notebook-connection prod -notebook-out report.md
```

Details and limits:

- A notebook **only reads**. A statement that changes data is not run, and the report says so in its place.
- Each result is cut at 200 rows and marked; a cell that fails shows its error and the cells after it still run.
- Everything from the database is escaped in the report; notes are shown as text with their `#` headings.
- Masks and the audit log apply, so a report from a masked connection has the masked values.
