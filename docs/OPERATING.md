# Running sql-pending

How to set up an instance, for the person who approves the requests. The
[README](../README.md) has a walkthrough to try first, and the
[security model](../README.md#security-model), which matters more than
anything here.

## Starting it

```sh
./sql-pending                         # instance in ~/sql-pending
./sql-pending --home ~/sql-pending-b  # another instance; or SQL_PENDING_HOME
./sql-pending fingerprint             # the server key, for agents to pin
```

The first start writes `config.toml` (listening on `127.0.0.1:8443`, no
targets) and a self-signed server certificate. Add targets, then start
again. If your checkout is at `~/sql-pending`, use `--home` to keep the
instance out of it.

**The terminal app is the server.** Quitting it closes the port. Agents are
told that this is normal and to try again later, and requests wait for the
next start. To keep it running on a server, use tmux or similar. One TUI
runs per instance directory.

## Targets

```toml
[targets.replica-app]
description = "Production replica of app"   # agents see this
label = "PROD REPLICA app"                  # its name on screen
color = "blue"                              # a small marker beside the name; not red, which means trouble
confirm = "word:replica"                    # or "key"
read_only = true
credentials_read_only = true                # your statement; the app can't check it
max_timeout = 120
transport = "exec"                          # the only transport: run a plugin

[targets.replica-app.expect]                # where a run must actually connect
host = "app-replica"                        # the server's own @@hostname
port = 3306
user = "app_ro"
schema = "app"

[targets.replica-app.exec]
command = ["/path/to/sql-pending/examples/php-mysqli/pipe-php", "ssh", "db-host", "php"]
grace_seconds = 60                          # extra time for SSH prompts
not_sent_on_connect_failure = true          # ssh failing to connect proves the plugin never started

[targets.replica-app.exec.params]           # handed to the plugin as given
host = "app-replica.internal"
user = "app_ro"
database = "app"
```

**The password isn't in the config.** The PHP plugin reads it from
`SQLP_PASSWORD` where `php` runs, so here on `db-host`, or gets it from a
[credentials hook](../examples/php-mysqli/README.md#credentials-hooks).

**`read_only` is a read-only session, not a security boundary.** Writes
to temporary tables and statements with implicit commits get past it,
and so do credentials that can write. Arrival checks on read-only targets
are keyword matching. Use database credentials without write privileges.
Until you set `credentials_read_only = true`, the setup screen reminds you.

**Finding `expect`.** `expect.host` is the server's `@@hostname`, which
may differ from the host you connect to. Set it to a guess, send a
harmless request, and approve it. The run fails with
`destination_mismatch`, nothing is sent, and the request's screen shows
where it actually connected.

## Plugins

A target's plugin is a command sql-pending starts for each approved run.
sql-pending writes the run to it as JSON on stdin, and the plugin
reports progress, results and the outcome back over a small protocol.
[PLUGINS.md](PLUGINS.md) describes the protocol and what a plugin must do.
Whether the SQL could have run is decided by sql-pending, from what the plugin reported: "not sent" only on positive
evidence, "may have run" whenever in doubt.

[examples/php-mysqli](../examples/php-mysqli) is a complete plugin for
MySQL and MariaDB, which can run locally or be piped to a remote `php`
over ssh. Credentials come from its params and environment, or from a
hook you write.

[examples/sqlite](../examples/sqlite) runs the SQL on a SQLite file. It needs
only Python, so it is the quickest way to try sql-pending.

## Keys

The footer shows the keys that work, and `?` explains the rest.

| Where | Keys |
|---|---|
| Tasks | `enter` open, `tab` setup, `q` quit |
| A request | `r` run, `x` reject, `i` details, `esc` back |
| While it runs | `esc` then `y` cancel the run, `tab` back to the tasks |
| A result | `s` share the rows, `o` share the outcome only, `e` export them as CSV for yourself, `esc` decide later |
| A pairing request | `p` pair, `b` block |
| A run that **may have run** | `enter` mark it as seen |
| Setup | `enter` open an agent, the blocked keys or a target |

Running asks for a `y`, or for a word: the target's `confirm` word, or its
name for writes. Red on screen means that something went wrong, and
nothing else.

## Files in an instance

| Path | What |
|---|---|
| `config.toml` | Settings and targets |
| `agents.toml` | Paired agents and blocked keys (edit only while stopped) |
| `operations/<token>/` | Each request: `operation.json` (locked in), `state.json`, `results.jsonl` |
| `exports/*.csv` | Results you exported with `e`, as CSV for your own use |
| `out/<token>.txt` | Escaped, `cat`-safe output, all of it, then the transport log (the log is at most 1 MB, and its lines over 64 KB are cut; markers say where) |
| `out/<token>.jsonl` | The raw result lines |
| `audit.jsonl` | One line per event |
| `server.crt`, `server.key` | The server's identity |
| `server.log` | HTTP and TLS errors (capped at 10 MB) |
