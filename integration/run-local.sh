#!/bin/sh
# Run the integration tests against php and MariaDB/MySQL on this machine.
# Needs: php-cli with mysqli, a running local MariaDB or MySQL, and sudo
# access to load the schema as root. run-docker.sh leaves this machine's
# server alone: prefer it.
set -eu
if [ "${SQLP_IT_LOCAL_OK-}" != 1 ]; then
	cat >&2 <<'EOF'
run-local.sh changes the MariaDB or MySQL server on this machine. As root it
creates the database sqlp_test and the users sqlp_rw@'%' and
sqlp_rw@localhost, whose password is published in schema.sql, and drops all
three when it ends. It stops if any of them already exist. Use it only on a server you don't mind changing:

  SQLP_IT_LOCAL_OK=1 integration/run-local.sh

integration/run-docker.sh runs the same tests in containers.
EOF
	exit 64
fi
cd "$(dirname "$0")"
if sudo mariadb -e 'SELECT 1' >/dev/null 2>&1; then sql=mariadb; else sql=mysql; fi
found=$(sudo $sql -N -e "SELECT schema_name FROM information_schema.schemata WHERE schema_name = 'sqlp_test'
	UNION ALL SELECT CONCAT(user, '@', host) FROM mysql.user WHERE user = 'sqlp_rw'")
if [ -n "$found" ]; then
	echo "run-local.sh: already on this server, so nothing was changed:" $found >&2
	echo "Drop them yourself if they are left over from an earlier run." >&2
	exit 1
fi
trap 'sudo $sql -e "DROP DATABASE IF EXISTS sqlp_test; DROP USER IF EXISTS sqlp_rw@\"%\", sqlp_rw@localhost"' EXIT
sudo $sql <schema.sql
cd ..
go test -tags integration -count=1 ./integration/ "$@"
