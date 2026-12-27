# sql-pending

> Giving an agent direct access to your DB is an insanely bad idea, but it's
> hella convenient. This is the middle ground.

Agents send SQL over HTTPS. sql-pending holds each request in a terminal
UI until a human approves it, then runs it through a plugin and
returns the result, or only the outcome, or nothing, as the human
decides.

- **Agents** pair with their own client key, see only target names and
  descriptions, and poll for results. The same binary is their client:
  `sql-pending keygen` prints a key for the agent's environment, then
  `sql-pending connect` and `sql-pending ask --why "…" -e "SELECT …"`.
  Or they can use `curl`. See [docs/AGENT-GUIDE.md](docs/AGENT-GUIDE.md).
- **The approver**, the person running sql-pending, has a list of tasks.
  You open a request and see where it would run, who asks and why, loud
  badges (WRITE, DDL, NO WHERE, …) and the full SQL, then run it (`r`) or
  reject it (`x`). Once it has run you see the result first, and share the
  rows (`s`) or only the outcome (`o`). The agent gets nothing until then.
- **Targets** are database destinations you define, each with a
  plugin that connects to the database and an expected destination that
  is checked before any SQL is sent. See [docs/PLUGINS.md](docs/PLUGINS.md).

[SPEC.md](SPEC.md) is the full design.

## Security model

sql-pending is only a gate if it is the agent's only way to the database.

- **Keep the agent away from the server's account.** The user running
  sql-pending can read its results, the database credentials its plugins
  use and any SSH agent they connect through. An agent with a shell as that
  same user can go around the approval, or read results you didn't share.
  Run the agent as another user, in a container or VM without those files,
  or on another machine.
- **Don't give the agent database credentials** or another route in.
- **Check fingerprints.** Anyone who can reach the port can ask to be
  paired. Compare the full fingerprint with one you got from whoever runs
  the agent, some other way than through sql-pending.
- **It listens on `127.0.0.1` until you change `listen`.** For an agent
  elsewhere, an SSH tunnel or a private network is safer than opening the
  port to everyone. `pairing = false` turns unknown keys away once your
  agents are paired.
- **SQL and full results stay on disk** in the instance directory until you
  delete them. Nothing is pruned automatically.

## Requirements

- Linux or macOS. It doesn't build on Windows.
- Go 1.27.5 or later, only if you build it yourself. Go 1.21 and later
  fetch that version by themselves.
- A terminal of at least 60 columns by 16 rows.
- Whatever your plugin needs: Python 3.11 for the SQLite example, PHP 8.1
  with mysqli for the MySQL one.

## Install

Download the archive for your system from the
[releases page](https://github.com/pjlsergeant/sql-pending/releases), check
it against `checksums.txt`, and unpack it. It holds the `sql-pending`
binary, the documentation and the example plugins.

The macOS binaries aren't notarized. If macOS refuses to open one you
downloaded with a browser, clear the mark the browser left:
`xattr -d com.apple.quarantine sql-pending`.

Or build the latest release with Go. This installs only the binary, so get
the example plugins from an archive or a checkout:

```sh
go install github.com/pjlsergeant/sql-pending/cmd/sql-pending@latest
```

`sql-pending version` prints what you have.

## Try it

This runs everything on one machine with a throwaway SQLite file. It shows
how the pieces fit, not how to keep an agent out (see above).

```sh
git clone https://github.com/pjlsergeant/sql-pending
cd sql-pending
go build -o sql-pending ./cmd/sql-pending
```

Or unpack a release and work in its directory instead.

Make a small database, and an instance with one target that uses it:

```sh
mkdir -p ~/sql-pending-demo
python3 - ~/sql-pending-demo/demo.db <<'EOF'
import sqlite3, sys
sqlite3.connect(sys.argv[1]).executescript("""
  CREATE TABLE orders (id INTEGER PRIMARY KEY, status TEXT);
  INSERT INTO orders (status) VALUES ('open'), ('open'), ('shipped');
""")
EOF

db="$(cd ~/sql-pending-demo && pwd -P)/demo.db"
cat > ~/sql-pending-demo/config.toml <<EOF
listen = "127.0.0.1:8443"

[targets.demo]
description = "Demo orders"
color = "green"
confirm = "key"
read_only = true
transport = "exec"

[targets.demo.expect]
host = "$(hostname)"
port = 1
user = "$(id -un)"
schema = "$db"

[targets.demo.exec]
command = ["$PWD/examples/sqlite/runner.py"]

[targets.demo.exec.params]
database = "$db"
EOF

./sql-pending --home ~/sql-pending-demo
```

That is your side, the approver's. Leave it open. In a second terminal, in
the same directory, be the agent:

```sh
export "$(./sql-pending keygen)"
export SQL_PENDING_SERVER=127.0.0.1:8443
export SQL_PENDING_SERVER_KEY="$(./sql-pending --home ~/sql-pending-demo fingerprint | head -n 1)"
./sql-pending connect --name demo-agent
```

A pairing task appears in the first terminal. Press `enter` to open it,
compare the fingerprint with the one `connect` printed, and press `p`. Then
`tab` to the target, `space` to allow it, `d` to make it the default, and
`enter` to pair. Now ask for something:

```sh
./sql-pending ask --table --why "How many orders are open?" \
  -e "SELECT status, COUNT(*) AS n FROM orders GROUP BY status"
```

In the first terminal, open the request with `enter`, run it with `r` and
`y`, look at the rows, and share them with `s`, which sends them at once. The agent's command
prints them. If it gave up waiting first, run the same command again: it
picks up the same request.

To clean up, quit with `q` and delete `~/sql-pending-demo` and
`./sql-pending-agent`.

## Run it for real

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

## Plugins

A target's plugin is a command sql-pending starts for each approved run.
sql-pending writes the run to it as JSON on stdin, and the plugin
reports progress, results and the outcome back over a small protocol.
[docs/PLUGINS.md](docs/PLUGINS.md) describes the protocol and what a
plugin must do. Whether the SQL could have run is decided by
sql-pending, from what the plugin reported: "not sent" only on positive
evidence, "may have run" whenever in doubt.

[examples/php-mysqli](examples/php-mysqli) is a complete plugin for
MySQL and MariaDB, which can run locally or be piped to a remote `php`
over ssh. Credentials come from its params and environment, or from a
hook you write.

[examples/sqlite](examples/sqlite) runs the SQL on a SQLite file. It needs
only Python, so it is the quickest way to try sql-pending.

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

## Tests

```sh
go test -race ./...                 # unit tests
integration/run-docker.sh           # the MySQL plugin against MySQL 8.4 + a PHP container, removed afterwards
```

`integration/run-local.sh` runs the same tests on a MariaDB or MySQL server
already on your machine. Use it only with a server you don't mind changing:
as root, it creates a database and users with a well-known password, and
drops them at the end. It stops if any of them already exist.

## Releasing

```sh
git tag v0.1.0
git push origin v0.1.0
```

The tag starts the release workflow: it runs all the tests, then
`scripts/build-release.sh`, and publishes the archives. A tag with a hyphen,
such as `v0.2.0-rc1`, becomes a pre-release.

## Licence

[MIT](LICENSE), examples included.
