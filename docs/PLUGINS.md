# Writing a plugin

sql-pending doesn't connect to databases itself. Every target names a
**plugin**: a command that sql-pending starts once per approved run. It hands
the command the run as JSON on stdin and reads results and progress back. The
plugin does the connecting. sql-pending decides what happened from what the
plugin reports, and above all whether the SQL could have run.

`examples/php-mysqli/` is a complete plugin for MySQL and MariaDB (see its
README). Start there unless you need something else.

## Config

```toml
[targets.replica-app]
# … description, color, confirm, read_only, expect: see the main README
transport = "exec"

[targets.replica-app.exec]
command = ["/opt/plugins/my-plugin", "--flag"]  # an argument list; never run through a shell
grace_seconds = 60       # extra time beyond the timeout before the run is killed (0–600, default 60)
max_concurrent = 1       # runs of this target at once (1–16, default 1)
not_sent_on_connect_failure = false  # see "How sql-pending decides what happened"

[targets.replica-app.exec.params]  # optional; handed to the plugin as given
anything = "you like"
```

Targets run independently of each other. Targets that share a route where
runs mustn't overlap (one SSH agent whose confirmation prompts can't be told
apart, say) can set the same `concurrency_group = "name"` in their
`[targets.<name>]` tables. A group runs at most the smallest
`max_concurrent` of its members at once. Group names are their own
namespace: a group called `ssh` has nothing to do with a target called `ssh`.

Any change to the target's table, `params` included, changes the target's
digest. Requests that are queued or approved but not yet started are then
rejected as `target_changed`. The digest covers the config only: editing the
plugin's own files does not reject anything.

## The run

1. sql-pending starts `command` in its own process group, with sql-pending's
   environment and working directory.
2. It writes one JSON request to stdin and closes it.
3. The plugin writes status lines to **stderr** and result lines to
   **stdout**, then exits.
4. To cancel (when the approver presses Esc), sql-pending sends SIGTERM to the whole
   process group. If the run is still going `timeout + grace_seconds` after
   it started, or a few seconds after a cancel, it gets SIGKILL.

### The request

```json
{
  "protocol": 1,
  "target": "replica-app",
  "sql": "SELECT 1;\nSELECT 2",
  "sql_sha256": "…hex…",
  "timeout_seconds": 30,
  "read_only": true,
  "expect": {"host": "app", "port": 3306, "user": "app_ro", "schema": "app"},
  "params": {"anything": "you like"}
}
```

- `sql` is run as given, and may hold several statements. It is valid UTF-8.
  `sql_sha256` is there for plugins that pass the SQL along further and want
  to check that it arrived intact.
- `expect` comes from the target's `[expect]` table and is where the run must
  connect, as the database server itself reports it.
- Refuse a `protocol` you don't know (with `SQLP-ABORTED`, see below).

### Results: stdout

stdout carries JSON Lines and nothing else:

```json
{"type":"result","columns":["id","name"]}
{"type":"row","values":["1",null]}
{"type":"result_end","rows":1}
{"type":"affected","rows":3}
```

- `result` starts a result set, with at least one column. Its `row`s follow,
  each exactly as wide as the columns, then a `result_end` whose `rows` is
  the number of rows sent.
- `affected` reports a statement that returned no result set. It can't come
  inside a result set.
- Each `result_end` and each `affected` is one completed statement. The
  counts in `SQLP-DONE` and `SQLP-ERROR` must match them.
- A result set may be left unfinished only when the run ends with
  `SQLP-ERROR` whose `executed` isn't `all`: the statement producing it
  failed.
- A cell, and a column name, is `null`, a UTF-8 string, or
  `{"b64": "…"}` for bytes that are not UTF-8. Send values as text, the way
  the database's text protocol does.
- Lines must be valid UTF-8, and `\u` escapes must not leave a surrogate
  unpaired: JSON decoders turn both into U+FFFD without a word, so they are
  refused rather than delivered changed.
- `columns`, `values` and `rows` may not be `null`. Other, unknown fields may
  hold anything.
- One line may be at most 64 MB. A longer line, a line that isn't valid
  JSON, or an unknown `type` stops the run as "may have run".

### Status: stderr

Each line is one message. Lines that don't start with `SQLP-` are kept in
the transport log, which the approver sees in the output file.

| Line | When |
|---|---|
| `SQLP-HELLO` | First, before the plugin does anything else |
| `SQLP-DEST {"host":…,"port":…,"user":…,"schema":…}` | Where you connected, as the server reports it (for MySQL: `@@hostname`, `@@port`, the user part of `CURRENT_USER()`, `DATABASE()`) |
| `SQLP-SESSION {"read_only":true,…}` | Session facts. `read_only` must be true only if the database confirmed it. Other keys are kept in the log |
| `SQLP-WARN <text>` | Anything the approver should know. Keep it to one line. The first 50 are shown; the rest are counted, and kept in the log while it has room |
| `SQLP-ABORTED {"code":…,"message":…}` | You stopped **before** sending any of the SQL. Then exit 4 |
| `SQLP-SENDING` | Immediately before the first byte of the SQL goes to the database |
| `SQLP-DONE {"statements":N,"executed":"all"}` | Everything ran. Then exit 0 |
| `SQLP-ERROR {"kind":…,"code":N,"message":…,"statement":N,"executed":…}` | Something failed after `SQLP-SENDING`. Then exit 2 (`sql`), 3 (`timeout`) or 5 (`unknown`): for `sql` and `timeout` the exit status must match |

- `ABORTED` codes:
  - `destination_mismatch`: connected, but not where `expect` says;
  - `transport_error`: couldn't connect, missing credentials, and so on;
  - `internal_error`: a bad request or a bug.
- `ERROR` kinds:
  - `sql`: the database itself answered with an error. `executed` says how
    much of the batch took effect: `none`, `partial` or `all`.
  - `timeout`: the plugin stopped the SQL at the timeout and the database
    confirmed it. If the SQL returned normally although a stop was sent (it
    may have finished just before), use `timeout` with `executed` `all`:
    agents are then told that everything completed and its changes stand.
  - `unknown`: anything else, for example a lost connection, when what the
    database did is unknown.

### Your obligations

- **Check the destination before the SQL.** Connect, report `SQLP-DEST`,
  and compare it with `expect`. On a mismatch, `SQLP-ABORTED`
  `destination_mismatch` and send nothing. sql-pending also compares the
  reported destination itself. A run that reports no destination, or the
  wrong one, is treated as "may have run" and its rows are never delivered.
- **Read-only.** When `read_only` is true, open a read-only session or
  transaction, confirm it with the database, and report it in
  `SQLP-SESSION`. A read-only run without that confirmation is treated as
  "may have run" and delivers no rows.
- **Enforce the timeout yourself.** `timeout_seconds` is a promise to the approver.
  Stop the SQL at the timeout (the example plugin issues `KILL QUERY` from a
  watchdog process), and report `timeout` only if the database confirmed the
  stop. If you can't confirm it, report `unknown`. If stopping takes a second
  connection, check that it reached the same server before you kill anything.
  If a stop ends only the current statement, make sure the rest of a batch
  can't run on without a limit.
- **Say `SQLP-SENDING` honestly.** Report it before the SQL can reach the
  database, and never send `SQLP-ABORTED` after it: sql-pending ignores an
  abort that comes after `SENDING`.
- **Handle SIGTERM.** Stop and exit. If an ssh sits between sql-pending and
  the database, SIGTERM makes it hang up the remote side.

### How sql-pending decides what happened

"Not sent" is reported only on positive evidence. Anything in doubt is "may
have run".

| The plugin… | Outcome |
|---|---|
| sent `SQLP-DONE` and exited 0 | ok, completed |
| sent `SQLP-ERROR` kind `sql` and exited 2 | SQL error, completed, `executed` as reported |
| sent `SQLP-ERROR` kind `timeout` and exited 3 | timeout, completed, `executed` as reported |
| sent `SQLP-ABORTED` before `SQLP-SENDING`, then exited 4 | failed, **not sent** (as `cancelled` if the approver had cancelled) |
| never said `SQLP-HELLO`, its very last stderr line is a recognised ssh or docker failure (connection refused, authentication failed, unknown host, no such container) with exit 255 or 1, **and** the target sets `not_sent_on_connect_failure = true` | failed, **not sent** |
| couldn't be started at all | failed, **not sent** |
| anything else: killed, cancelled, silent exit, bad output, `ERROR` kind `unknown`, any malformed `SQLP-` line | failed, may have run |

Set `not_sent_on_connect_failure = true` only when `command` is an ssh or
`docker exec` (or a wrapper like `pipe-php` around one) that starts the
plugin on the far side. Then an ssh or docker failure to connect proves the
plugin never started. A plugin that runs ssh itself, after it may have sent
SQL, must leave it off: an ssh error late in its run proves nothing.

Protocol lines are checked strictly. Each JSON payload must be a single
object with these fields, of these JSON types. Extra fields are allowed, no
key may appear twice, and keys are matched exactly: `HOST` is an unknown
extra field, not `host`.

| Line | Required |
|---|---|
| `SQLP-DEST` | `host`, `user`, `schema`: strings; `port`: a number above 0 |
| `SQLP-SESSION` | `read_only`: true or false |
| `SQLP-ABORTED` | `code`: one of the three codes; `message`: a non-empty string |
| `SQLP-ERROR` | `kind` and `message`: strings. For `sql` and `timeout`, also `code` (a number), `statement` (the number of statements completed before the failure; it must match stdout), `executed` (`all`, `partial` or `none`; `none` means `statement` is 0, `partial` that it isn't), and a non-empty `message` |
| `SQLP-DONE` | `statements`: the number of completed statements, matching stdout; `executed`: `"all"` |

The order is strict too:
1. `SQLP-HELLO` comes first, exactly once.
2. `SQLP-DEST` and `SQLP-SESSION` may come at most once each, and only
   before `SQLP-SENDING`.
3. `SQLP-SENDING` comes at most once.
4. The run ends with exactly one of `SQLP-ABORTED` (before `SQLP-SENDING`),
   `SQLP-ERROR` or `SQLP-DONE` (after it).
5. After that the only `SQLP-` line that may follow is `SQLP-WARN`. (Other
   stderr text may still come, such as ssh saying it closed the connection.
   It goes to the log.)

`SQLP-HELLO` and `SQLP-SENDING` stand alone on their line, with nothing after
them.

Any of these makes the run "may have run", whatever else the plugin said:
- a payload or a line order that breaks these rules;
- a `SQLP-` line this protocol version doesn't define;
- a `SQLP-` line over 64 KB (cut short);
- results on stdout without `SQLP-SENDING`, or alongside an abort;
- output held open after the plugin exits, whatever its exit status: if
  sql-pending has waited 3 seconds in all for more output from a pipe that
  something the plugin started still holds, the run can't be trusted.
  (Time sql-pending spends storing rows doesn't count.)

Progress in the TUI follows the protocol: "starting the plugin" until
`SQLP-HELLO`, then "plugin started; checking destination" until
`SQLP-SENDING`, then "running".
