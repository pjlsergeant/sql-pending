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

Run it as a different user from your agent, or the agent can just read the
credentials itself.

A plugin does the actual connecting. There are examples for MySQL and MariaDB
(PHP) and SQLite (Python). Plugins have to check they've reached the server
you named before they send the agent's SQL.

**Very few connectors are shipped. You're expected to
[write your own](docs/PLUGINS.md), and to think carefully about how it gets
its credentials.** sql-pending only really thinks about SQL for now.

`WRITE`, `DDL`, `NO WHERE` and a few other things get flagged before you
approve. Treat the flags as a hint: they come from scanning the SQL the way
MySQL would read it, so still read the query. If a run gets cut off and the
SQL might have run, you and the agent both get told that.

More: [running it for real](docs/OPERATING.md),
[connecting an agent](docs/AGENT-GUIDE.md),
[writing a plugin](docs/PLUGINS.md), [the full spec](SPEC.md).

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

From a checkout or an unpacked release, with Python 3.11 or later:

```sh
examples/sqlite/demo.sh
```

That starts sql-pending on a throwaway SQLite database, and tells you what to
run in a second terminal to play the agent. It's all deleted when you quit.

## Contributing

Bug reports and feature requests are welcome in the
[issues](https://github.com/pjlsergeant/sql-pending/issues). I'm not taking
pull requests. If you're hacking on your own copy,
[CONTRIBUTING.md](CONTRIBUTING.md) has the build and tests.

## Licence

[MIT](LICENSE), examples included.
