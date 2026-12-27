# sql-pending

Giving an agent direct access to your DB is an insanely bad idea, but it's
hella convenient. This is the middle ground: the agent asks to run some SQL,
and nothing runs until you say so.

The agent runs:

```console
$ sql-pending ask --table --why "How many orders are open?" \
    -e "SELECT status, COUNT(*) AS n FROM orders GROUP BY status"
```

You get this:

![sql-pending asking for approval: the agent, its reason, the target, a READ flag and the SQL, with keys to run or reject it](docs/img/request.svg)

Optionally examine the output before returning it to the agent:

![The result: two rows, not yet sent to the agent, with keys to share the rows or only the outcome](docs/img/result.svg)

Press `s` and the agent gets the rows.

## Why

Agents are much more useful when they have access to the database, but what
kind of insane person gives their agent access to a database?

A read-only user doesn't fix it. The agent can still exfiltrate anything it
can read, and a dumb enough `SELECT` can bring the whole thing down. So I
want to see each query before it runs, and the results before they go
anywhere. I use it with Claude, but anything that can run a command or make
an HTTPS request will work.

## How it works

sql-pending is a terminal app that's also an HTTPS server. Agents send it
requests, using the same binary or plain `curl`. You pair each agent once and
pick which targets (databases) it can ask for. It only sees their names and
descriptions.

Each agent has its own key and proves who it is on every connection (mutual
TLS), so you know which one is asking, and it can only fetch its own results.
Agents pin the server's key too, so they know they're talking to you. It
listens on localhost by default, which works well over an SSH tunnel when the
agent is on another machine. The database side can go over SSH as well.

A plugin does the actual connecting. There are examples for MySQL and MariaDB
(PHP) and SQLite (Python), or you can write your own. Plugins have to check
they've reached the server you named before they send the agent's SQL.

`WRITE`, `DDL`, `NO WHERE` and a few other things get flagged before you
approve. Treat the flags as a hint: they come from scanning the SQL the way
MySQL would read it, so still read the query. If a run gets cut off and the
SQL might have run, you and the agent both get told that.

More: [running it for real](docs/OPERATING.md),
[connecting an agent](docs/AGENT-GUIDE.md),
[writing a plugin](docs/PLUGINS.md), [the full spec](SPEC.md).

## Security model

This only works if it's the agent's only way to the database. Don't give the
agent database credentials, or any other route in.

**Don't run the agent as the same user as sql-pending.** That user can read
the saved results, the credentials your plugins use, and any SSH agent they
connect through. An agent with a shell there can skip the approval, or read
results you didn't share. Use another user, another machine, or a container or
VM without those files.

Also:

- Anyone who can reach the port can ask to pair. Compare the full fingerprint
  with one you got from whoever runs the agent, and not through sql-pending.
- It listens on `127.0.0.1` unless you change `listen`. For a remote agent, use
  an SSH tunnel or a private network rather than opening the port to everyone.
  Once your agents are paired, `pairing = false` turns unknown keys away.
- `read_only` on a target is a read-only session, and SQL can get around it.
  Use a database user that can't write.
- SQL and full results stay on disk in the instance directory until you delete
  them.

## What's missing

- There are very few built-in connectors: the two example plugins are it. For
  anything else, you're expected to [write your own](docs/PLUGINS.md).
- It only really thinks about SQL for now.

## Install

Download the archive for your system from the
[releases page](https://github.com/pjlsergeant/sql-pending/releases), check
it against `checksums.txt`, and unpack it. The example plugins are in there
too.

The macOS binaries aren't notarized. If macOS refuses to open one you
downloaded with a browser, clear the mark the browser left:
`xattr -d com.apple.quarantine sql-pending`.

Or with Go, which gets you the binary but not the example plugins:

```sh
go install github.com/pjlsergeant/sql-pending/cmd/sql-pending@latest
```

### Requirements

- Linux or macOS. It doesn't build on Windows.
- Go 1.21 or later to build it. It'll fetch the 1.27.5 toolchain itself.
- A terminal of at least 60 columns by 16 rows.
- Whatever your plugin needs: Python 3.11 for the SQLite example, PHP 8.1
  with mysqli for the MySQL one.

## Try it

This runs everything as one user on one machine with a throwaway SQLite file,
so it isn't secure. It's just for trying it out.

If you unpacked a release, work in its directory and skip this bit:

```sh
git clone https://github.com/pjlsergeant/sql-pending
cd sql-pending
go build -o sql-pending ./cmd/sql-pending
```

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

Leave that running. In a second terminal, same directory, pretend to be the
agent:

```sh
export "$(./sql-pending keygen)"
export SQL_PENDING_AGENT=~/sql-pending-demo/agent
export SQL_PENDING_SERVER=127.0.0.1:8443
export SQL_PENDING_SERVER_KEY="$(./sql-pending --home ~/sql-pending-demo fingerprint | head -n 1)"
./sql-pending connect --name demo-agent
```

A pairing request turns up in the first terminal:

1. `enter` opens it. Check the fingerprint matches the one `connect` printed.
2. `p` to pair, then `tab` to the target, `space` to allow it and `d` to make
   it the default.
3. `enter` to finish.

Now ask for something:

```sh
./sql-pending ask --table --why "How many orders are open?" \
  -e "SELECT status, COUNT(*) AS n FROM orders GROUP BY status"
```

Back in the first terminal, `enter` opens the request, `r` then `y` runs it,
and `s` sends the rows to the agent straight away. If `ask` gives up waiting,
run it again. It picks up the same request.

To clean up, quit with `q` and delete `~/sql-pending-demo`.

## Contributing

Bug reports and feature requests are welcome in the
[issues](https://github.com/pjlsergeant/sql-pending/issues). I'm not taking
pull requests. If you're hacking on your own copy,
[CONTRIBUTING.md](CONTRIBUTING.md) has the build and tests.

## Licence

[MIT](LICENSE), examples included.
