# SQLite plugin

Runs approved SQL on a SQLite file. It needs Python 3.11 or later and nothing
else, which makes it handy for trying sql-pending without a database server.
The [main README](../../README.md#try-it) has a walkthrough that uses it.

`/path/to/sql-pending` below stands for your checkout of this repository.

```toml
[targets.playground]
description = "Playground SQLite database"
color = "green"
confirm = "key"
read_only = false
transport = "exec"

[targets.playground.expect]
host = "my-machine"              # what `hostname` prints
port = 1                         # SQLite has no port: always 1
user = "me"                      # what `id -un` prints for the user running sql-pending
schema = "/data/playground.db"   # the file's full path, symlinks resolved

[targets.playground.exec]
command = ["/path/to/sql-pending/examples/sqlite/runner.py"]
[targets.playground.exec.params]
database = "/data/playground.db"
```

- The file must exist: the plugin never creates one.
- With `read_only = true` it opens the file read-only (`mode=ro`, plus
  `PRAGMA query_only`), so writes fail whatever the SQL does.
- `ATTACH`, `VACUUM INTO` and every `PRAGMA` that can change something are
  refused as "not authorized": sql-pending's badges don't know them.
- **SQL that MySQL and SQLite read differently is refused before it runs**:
  a backslash in a string, `--` with no space after it, `[name]`, `#`, `$` and
  `/*! … */`. The badges read SQL the way MySQL does, and could otherwise
  miss a write.
- At the timeout the running statement is interrupted. Statements before it
  stand, unless the SQL opened a transaction it didn't commit.
