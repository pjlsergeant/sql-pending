#!/bin/sh
# Try sql-pending on a throwaway SQLite database. Everything lives in one
# temporary directory, which is deleted when you quit.
#   examples/sqlite/demo.sh [PORT]
set -eu
port=${1:-8443}
root=$(cd "$(dirname "$0")/../.." && pwd -P)
python3 -c 'import sqlite3, sys; sys.exit(sys.version_info < (3, 11))' 2>/dev/null ||
	{ echo "demo.sh: needs python3, 3.11 or later" >&2; exit 1; }

dir=$(mktemp -d "${TMPDIR:-/tmp}/sql-pending-demo.XXXXXX")
trap 'rm -rf "$dir"' EXIT
trap 'exit 1' HUP INT TERM
dir=$(cd "$dir" && pwd -P)
mkdir "$dir/bin" "$dir/server"

if [ -f "$root/go.mod" ]; then
	echo "Building sql-pending..."
	(cd "$root" && go build -o "$dir/bin/sql-pending" ./cmd/sql-pending)
else
	cp "$root/sql-pending" "$dir/bin/"
fi

python3 - "$dir" "$root" "$port" <<'PY'
import json, os, pwd, socket, sqlite3, sys
dir, root, port = sys.argv[1:]
db = dir + "/demo.db"
sqlite3.connect(db).executescript("""
  CREATE TABLE orders (id INTEGER PRIMARY KEY, status TEXT);
  INSERT INTO orders (status) VALUES ('open'), ('open'), ('shipped');
""")
q = lambda s: json.dumps(s, ensure_ascii=False)
open(dir + "/server/config.toml", "w").write(f"""\
listen = {q("127.0.0.1:" + port)}

[targets.demo]
description = "Demo orders"
color = "green"
confirm = "key"
read_only = true
transport = "exec"

[targets.demo.expect]
host = {q(socket.gethostname())}
port = 1
user = {q(pwd.getpwuid(os.geteuid()).pw_name)}
schema = {q(db)}

[targets.demo.exec]
command = [{q(root + "/examples/sqlite/runner.py")}]

[targets.demo.exec.params]
database = {q(db)}
""")
PY

sqlp=$dir/bin/sql-pending
key=$("$sqlp" keygen 2>/dev/null)
server_key=$("$sqlp" --home "$dir/server" fingerprint 2>/dev/null)
cat >"$dir/agent" <<END
export PATH="$dir/bin:\$PATH"
export '$key'
export SQL_PENDING_SERVER=127.0.0.1:$port
export SQL_PENDING_SERVER_KEY='$server_key'
export SQL_PENDING_AGENT="$dir/requests"
END

cat <<END

This terminal is you. In a second one, be the agent:

  . $dir/agent
  sql-pending connect --name demo-agent

Pair it here and allow it the demo target. Then ask for something:

  sql-pending ask --target demo --table --why "How many orders are open?" \\
    -e "SELECT status, COUNT(*) AS n FROM orders GROUP BY status"

END
printf 'Copy those, then press enter to start. '
read -r _
"$sqlp" --home "$dir/server"
