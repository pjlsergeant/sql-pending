#!/bin/sh
# Run the integration tests against MySQL 8.4, with the example plugin in a
# PHP container. Needs docker compose.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
compose="$here/docker-compose.yml"
case $compose in *'"'* | *'\'*) echo "run-docker.sh: the checkout path must not contain quotes or backslashes" >&2; exit 64 ;; esac
docker compose -f "$compose" up -d --build --wait
trap 'docker compose -f "$compose" down -v' EXIT
cd "$here/.."
SQLP_IT_COMMAND='["docker","compose","-f","'"$compose"'","exec","-T","php","php","/plugin/runner.php"]' \
SQLP_IT_PIPE='["docker","compose","-f","'"$compose"'","exec","-T","php","php"]' \
SQLP_IT_HOST=mysql \
  go test -tags integration -count=1 ./integration/ "$@"
