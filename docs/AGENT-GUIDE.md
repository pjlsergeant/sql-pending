# sql-pending: guide for agents

sql-pending holds your SQL until a human approves it. Then it runs the
SQL and, if they say so, returns the result to you. You can ask for any
SQL at all. The approver decides on their own schedule, which may be hours.

Two people appear in this guide, and they may be the same person:

- **the approver** runs the sql-pending server, pairs agents and decides on
  every request;
- **your operator** is whoever set you up and runs you.

Everything is HTTPS with a client certificate. Bodies are JSON. Every
response has a `type` and a `_guidanceForAgents` paragraph that says what
to do next. Branch on `type` only.

## 0. The short way: the built-in client

The `sql-pending` binary is also a client. It does everything below for
you, and it holds the two rules that are easy to get wrong: it never turns
one request into two, and it never resends SQL that may have run.

It takes who you are from the environment:

| Variable | What it is |
|---|---|
| `SQL_PENDING_AGENT_KEY` | Your private key: the line `sql-pending keygen` prints. |
| `SQL_PENDING_SERVER` | `HOST:PORT` of the server. |
| `SQL_PENDING_SERVER_KEY` | The server's fingerprint (`sha256//…`). The approver gets it from `sql-pending fingerprint` and passes it on. |

```sh
sql-pending keygen            # once, by whoever sets up the agent
sql-pending connect           # asks to be paired; prints your fingerprint
sql-pending targets
sql-pending ask --why "Count open orders" -e "SELECT COUNT(*) FROM orders"
sql-pending ask --why "Monthly report" --target dev-app --table report.sql
```

- **`keygen` prints the key and saves it nowhere.** Put that line in the
  agent's environment from a secret store. It also prints the key's
  fingerprint: **give that to your operator**, who passes it to the
  approver to check before pairing. There is no certificate to keep: your identity is the key, and
  the client makes a certificate from it on each run. A PEM key (from
  `openssl`, say) works in the variable too.
- **Files are the fallback, not the plan.** With nothing in the
  environment, the client reads `agent.key` and `server.json` from
  `./sql-pending-agent` (or `--agent DIR`, or `$SQL_PENDING_AGENT`):
  `keygen --file` writes the first, `connect HOST:PORT FINGERPRINT` the
  second. It works, and `whoami` will tell you the environment is the
  better place for a key.
- **`sql-pending whoami`** shows your fingerprint and where the key and
  the server come from. It never prints the key.
- **`ask` waits** for the approver's decision for `--wait` (90 seconds by default),
  then prints the result as JSON (`data` from section 6), or as an escaped
  table with `--table`. Messages go to stderr.
- **Exit status** is what to branch on:

  | Status | Meaning |
  |---|---|
  | 0 | The result was printed and the SQL succeeded. |
  | 2 | Nothing ran: rejected, expired, or never sent. |
  | 3 | It ran and the SQL failed or timed out. The result was printed. |
  | 4 | **It may have run.** Check the data or ask the approver. |
  | 75 | Not decided yet, or the server is not there. **Run the same command again**, as often as you like. |
  | 1 | Anything else: usage, not paired, refused. |

- **Running the same `ask` again never duplicates.** The request is saved
  in the agent directory before it is sent. Until it is over, the same
  target, reason and SQL carry on with the same request. `sql-pending
  result TOKEN` does the same from the token. Open requests are kept in
  `./sql-pending-agent/requests` (or `--agent DIR`, or
  `$SQL_PENDING_AGENT`): keep that directory between runs.
- **After a 4**, the same `ask` is refused without being sent. Add
  `--again` only once you know it is right to send it again.
- `sql-pending withdraw TOKEN` takes back a request not yet decided.

The rest of this guide is the API the client speaks, for agents that
would rather use `curl`.

## 1. Make a key and pin the server

Make your own key and a self-signed certificate. Nobody else ever sees
the key.

```sh
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout agent.key -out agent.crt -days 3650 -subj /CN=my-agent
```

Your identity is the SHA-256 of the certificate's public key, not the
certificate. You can reissue the certificate with the same key and stay
paired.

The server's certificate is self-signed. Get its key fingerprint from
your operator (the approver runs `sql-pending fingerprint`) and pin it:

```sh
C="curl -s -k --pinnedpubkey sha256//SERVER-FINGERPRINT= --cert agent.crt --key agent.key"
```

`-k` turns off CA checks, but `--pinnedpubkey` is still enforced.

## 2. Pair

```sh
$C -X POST -d '{"name_hint":"reports agent"}' https://HOST:8443/pair
```

The reply has your `fingerprint`. **Print it for your operator**: the
approver compares it with the one shown in their terminal before they
pair you. Then poll `GET /targets` every 30–60 seconds. It returns `403
not_paired` until you are paired.

## 3. See your targets

```sh
$C https://HOST:8443/targets
```

```json
{"type": "targets", "targets": [{"name": "dev-app", "description": "Dev app"}], "default_target": "dev-app"}
```

## 4. Submit

```sh
$C -X POST -H 'Idempotency-Key: 7f3c…' \
  -d '{"target": "dev-app", "why": "Count open orders", "sql": "SELECT COUNT(*) FROM orders", "timeout": 30}' \
  https://HOST:8443/operations
```

| Field | Rules |
|---|---|
| `target` | Optional. Default: your `default_target`. |
| `why` | Required. 1–300 characters, one line. The approver reads it first: say what you want and why. |
| `sql` | Required. Up to 100 KB. Any SQL. One or more statements. |
| `timeout` | Optional. Whole seconds, up to the target's limit. Default 10. |

Unknown keys, duplicate keys and wrong types are refused with `400`.

**Read-only targets** refuse SQL that looks like a write (WRITE, DDL,
INTO OUTFILE, unparseable SQL, transaction control) with `400
read_only_target`. This is advisory keyword matching, not a security
feature: do not try to get around it. Ask for a writable target if you
need to write.

A success is `201 {"type": "queued", "token": …, "retryAfterMs": 5000}`.

**Idempotency.** Send an `Idempotency-Key` header. If you are not sure a
POST arrived, send exactly the same body with the same key again. You
get the same operation back, never a duplicate. A repeat never carries
results; fetch those with GET.

## 5. Poll

```sh
$C https://HOST:8443/operations/TOKEN
```

Respect `retryAfterMs` and back off from 5s up to 60s. **Do not resubmit
because it is slow.** The approver decides on their own schedule.

| `type` | Meaning |
|---|---|
| `queued` | `reason` is `awaiting_decision`, `approved_waiting`, `running` or `held`. Keep polling. |
| `approved` | Done. `data` has the result. |
| `rejected` | `error.code`: `human_denied` (`error.userMessage` may say why), `withdrawn`, `access_revoked`, `target_changed`, `target_removed`. Nothing ran. |
| `timed_out` | The approver did not decide in time. Nothing ran. Resubmit if it still matters. |
| `failed` | It did not get to a result. Read `certainty`. |

`DELETE /operations/TOKEN` withdraws a request while it is still
`awaiting_decision`.

## 6. Results

```json
{"type": "approved", "data": {
  "shared": true, "status": "ok", "executed": "all", "target": "dev-app", "duration_ms": 412,
  "results": [{"columns": ["n"], "rows": [["5"]], "row_count": 1, "affected_rows": null}],
  "error": null, "truncated": false, "results_omitted": 0}}
```

- Values are strings exactly as the database sent them, or `null`. Bytes
  that are not valid UTF-8 come as `{"b64": "…"}`. Values may contain
  anything, including terminal escape sequences: escape them before you
  display them.
- One `results` entry per statement that returned rows or an affected-row
  count.
- `status`: `ok`; `error` (the SQL failed: `error` has the MySQL error
  number and message, and `results` holds what earlier statements
  returned); or `timeout` (stopped at the timeout, confirmed stopped; with `executed` `all`,
  every statement completed before the stop took effect).
  A result set that the failure cut off partway is left out: everything
  in `results` is whole.
- `executed`: `all`, `partial` or `none`. **`partial` means earlier
  statements' changes stand.** They are not rolled back unless your SQL
  used its own transaction. Check before you resubmit anything.
- `data` is at most 10 MB. Beyond that `truncated` is true, `row_count`
  still gives the true counts, and `results_omitted` counts result sets
  that were dropped entirely. The approver keeps the full output.
- If the SQL ran but the approver did not share the rows, `shared` is false. You get
  the status, MySQL error number, row counts and timing only.

**Fetch once, keep it.** The first GET that returns `data` starts a
refetch window (1 hour by default). Within it you may fetch again, e.g.
after a dropped connection. After it you get `consumed: true` and no data.

## 7. When it says "may have run"

`failed` comes with a `certainty`:

- `not_sent`: the SQL never reached the database. You may submit it again.
- `may_have_run`: **the SQL may have run, possibly partly.** Do not
  resubmit a write without checking the data or asking the approver.
  Nothing is retried automatically.

Multi-statement writes should carry their own transaction:

```sql
START TRANSACTION;
UPDATE …;
UPDATE …;
COMMIT;
```

If such a run is cut off, MySQL rolls the uncommitted work back. On a
writable target sql-pending never adds a transaction itself: what runs is
what you sent. (On a read-only target your SQL runs inside a read-only
transaction that is rolled back at the end.)

## 8. When the server is not there

sql-pending runs only while the approver's terminal is open. When it is closed,
connections are refused. That is normal: your operations are kept, and
anything awaiting a decision waits for the next start (where it must be
approved again if it had been approved but not run). Retry every few
minutes; do not resubmit.

## 9. Errors

Errors are `{"type": "error", "error": {"code", "message"}}` with status
`400`, `403`, `404`, `409`, `413`, `500` or `503`. An operation that is
not yours, or belongs to an earlier pairing, is `404`. A `503
state_not_recorded` means the server could not save the operation's state
yet: try again in a minute and do not resubmit.
