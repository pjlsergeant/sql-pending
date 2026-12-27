# php-mysqli: an example plugin

Runs SQL on MySQL or MariaDB through PHP's mysqli. It follows
[docs/PLUGINS.md](../../docs/PLUGINS.md):

- it checks the destination before sending anything;
- it pins `sql_mode` (no `NO_BACKSLASH_ESCAPES` or `ANSI_QUOTES`, so the SQL
  lexes the way sql-pending's badge scanner read it) and `utf8mb4`;
- on read-only targets, it runs the SQL inside a read-only transaction and
  rolls it back;
- it runs the SQL with `multi_query`, streaming rows unbuffered;
- a watchdog process issues `KILL QUERY` at the timeout, after checking that
  its own connection reached the same server, and repeats it until the batch
  has stopped. The statement it stops normally fails, which ends the batch. If
  it returns normally instead (MySQL's `SELECT SLEEP(…)` does) or finishes
  just before the kill, a quick statement after it can still run. The outcome
  then says which statements completed.

It needs PHP 8.1 or later, with mysqli and `proc_open`.

`/path/to/sql-pending` below stands for your checkout of this repository.

## Running it where PHP is

```toml
[targets.dev-app.exec]
command = ["php", "/path/to/sql-pending/examples/php-mysqli/runner.php"]

[targets.dev-app.exec.params]
host = "127.0.0.1"
port = 3306
user = "app_ro"
database = "app"
password_env = "DEV_DB_PASSWORD"   # read from the plugin's environment; default SQLP_PASSWORD
```

## Running it on another machine: `pipe-php`

`pipe-php` builds one script out of the request, any hook files and
`runner.php`, and pipes it to a command that runs `php` on its stdin. Nothing
needs to be installed on the far side, nothing is written to disk there, and
the SQL never appears on a command line.

```toml
command = ["/path/to/sql-pending/examples/php-mysqli/pipe-php",
           "ssh", "db-host", "docker", "exec", "-i", "app", "php"]
not_sent_on_connect_failure = true   # ssh or docker failing to connect proves php never started
```

PHP reads its whole script before running it, so the far side holds the SQL
as soon as `php` starts. That's why sql-pending reports "not sent" only on
positive evidence.

## Credentials hooks

To get credentials some other way (an application's own config files, say),
write a hook and pass it with `--with`:

```php
<?php
function sqlp_credentials(array $params): array
{
    // $params is the target's [exec.params] table.
    // Call sqlpAbort('transport_error', '…') to refuse before connecting.
    return ['host' => …, 'port' => …, 'user' => …, 'password' => …, 'database' => …];
}
```

```toml
command = ["/path/to/sql-pending/examples/php-mysqli/pipe-php", "--with", "/path/to/my-credentials.php",
           "ssh", "db-host", "php"]
```

A hook file starts with `<?php` and has no closing `?>` and no `declare()`.
Files it `require`s share the scope of the function that requires them, so
require them from a small helper function if their variables might clash
with yours.

When running `runner.php` directly, the same hook can be loaded with
`php -d auto_prepend_file=/path/to/my-credentials.php runner.php`.
