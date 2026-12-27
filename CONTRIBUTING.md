# Contributing

Bug reports and feature requests are welcome in the
[issues](https://github.com/pjlsergeant/sql-pending/issues). I'm not taking
pull requests. The rest of this is for working on the code.

```sh
git clone https://github.com/pjlsergeant/sql-pending
cd sql-pending
go build -o sql-pending ./cmd/sql-pending
```

[SPEC.md](SPEC.md) is the full design. If a change alters what it describes,
change it too.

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
