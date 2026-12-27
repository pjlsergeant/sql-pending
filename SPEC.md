# sql-pending: spec

> Giving an agent direct access to your database is an insanely bad idea, but it's hella convenient. This is the middle ground.

Agents ask to run SQL over HTTPS. **The approver**, the person running the instance, sees each request in a terminal app (TUI) and decides: run it or reject it. Once it has run they see the result, and decide whether the agent gets the rows or only the outcome. Queries run on the approver's schedule, at the moment they approve, never on the agent's.

An agent's **operator** is whoever set that agent up. They may or may not be the approver.

The agent can ask for anything. The approver is the gate.

---

## 1. Principles

1. **The human is the gate.** Nothing runs without the approver's explicit approval in the TUI. There are no auto-approve rules.
2. **Human schedule.** A query runs when the approver approves it, not when the agent next polls. Agents wait.
3. **What runs is what arrived, where it said.** A request is resolved and locked in on receipt (§4.3): the exact SQL, the target, the timeout and the target's configuration. The approver approves that, and only that runs.
4. **Ask for anything, see everything.** The gate blocks no SQL. It makes risk loud (§8) and demands stronger confirmation for it.
5. **Never pretend to know.** If a write may or may not have happened, everyone is told exactly that (§6.3).
6. **Assume nothing about the caller.** Callers are any HTTPS client with a client certificate. How they store keys, where they run and what they are is their business.
7. **Untrusted text is never interpreted.** Everything from an agent or a database is drawn with control characters made visible.
8. **Every decision is audited.**

### Non-goals

- A general SQL client: no editing queries, no autocomplete, no schema browser.
- Multiple humans per instance. One person approves; run more instances for more people or purposes.
- Approving from anywhere but the TUI (no web dashboard, no phone approvals).
- Hiding metadata from agents. "Don't share" withholds values, not the fact or shape of the outcome (§5.2).
- An LLM reviewer (deferred, §14).

---

## 2. Shape

```
 agent (any HTTPS client, mTLS)          sql-pending instance (one process: TUI + HTTPS)            database
 ─────────────────────────────           ────────────────────────────────────────────            ────────
 GET  /targets          ───────▶  lists the targets this agent may use
 POST /operations       ───────▶  validates, resolves, locks in, stores; returns {type: queued, token}
                                  TUI: bell, title count, optional notify_command
                                  the approver reviews (target, badges, SQL) and decides
                                    approve → transport connects, checks destination,
                                              then sends the SQL  ─────────────────────────▶  target
                                                                  ◀─────────────────────────  rows
 GET  /operations/{t}   ───────▶  queued | approved (+rows or outcome) | rejected | timed_out | failed
```

### Instances

An **instance** is a directory. Everything about it lives inside:

```
~/sql-pending/             default instance; another with --home DIR or SQL_PENDING_HOME
  config.toml              listen address, targets, notify command (§11)
  server.key, server.crt   the instance's TLS identity, created on first start
  agents.toml              paired agents (§3)
  operations/<token>/      one folder per operation: operation.json (locked-in request),
                           state.json, results.jsonl (spool), log.txt
  out/                     human-readable output files (§10)
  exports/                 CSV copies of results the approver exported (§9)
  audit.jsonl              one line per event
  .lock                    one TUI per instance
```

- Folders are mode `700`, files `600`. Created on first start; a new instance gets a default config with no targets, and the TUI says so.
- One process per instance: the TUI hosts the HTTPS listener. Quit the TUI and the listener closes; agents get "connection refused", which the agent guide explains.
- A second TUI on the same directory refuses to start (`flock` on `.lock`). Different directories run side by side, each with its own port.
- Typical deployment: a plain binary, on the approver's own machine or on a server under tmux or similar with the approver attached over SSH.

---

## 3. Agents and pairing

### 3.1 Identity

- The listener requires a TLS client certificate (TLS 1.3). Certificates are not checked against a CA: an agent's identity is the **SHA-256 of its certificate's SubjectPublicKeyInfo** (its key fingerprint), so it can reissue its certificate without re-pairing as long as the key is the same.
- The agent makes its own key. The server never issues, stores or sees private keys.
- The server presents its own self-signed certificate (`server.crt`, created on first start). The TUI and `sql-pending fingerprint` print its fingerprint in the form `curl --pinnedpubkey sha256//…` takes, so callers can pin it. Whether they do is their business.
- **Operations belong to a fingerprint**, not a name. Renaming an agent, or giving its old name to another agent, never moves operations between keys.
- **Authorization is checked on every HTTP request** against the current pairing state, including requests on an already-established connection or a resumed TLS session.
- **Ownership is (fingerprint, `pairing_id`).** Every operation endpoint (GET, DELETE, idempotent POST, and the `409` it can return) looks operations up in the caller's current pairing only. An operation from an earlier pairing, or another agent, is `404`, never `409`, so not even its existence leaks.
- **An operation whose state can't be read at startup** is not shown, but its idempotency key still stands: a POST with that key gets `503 operation_unreadable`, never a second operation.

### 3.2 Pairing

An unpaired client can do exactly one thing: ask to be paired.

```
POST /pair     {"name_hint": "reports agent"}
```

- Any other call from an unpaired client returns `403` with guidance naming its fingerprint: "ask the approver to pair it".
- At most 20 pairing requests wait at once. A further unknown key gets `503 pairing_full` and rings nothing: anyone who can reach the port can make keys.
- The request appears in the TUI as a **PAIR** task with the **full** fingerprint, the `name_hint` (escaped, marked "claimed by the client, not verified"), the remote address and the time. Repeat requests from the same fingerprint update the existing entry; they do not add another or ring again.
- Pairing proves only that the caller holds a key. Before pairing, the approver compares the full fingerprint with one the agent's operator gave them through a channel they trust. The pairing screen says so, and never presents the name hint or address as evidence. The agent guide tells agents to print their fingerprint for their operator.
- The approver **pairs** it, setting a name (pre-filled from the hint; unique per instance), the targets it may use, and its default target. Or they **block** it (`dismissed` in the audit log): its future calls get `403` and never reach the TUI again.
- `pairing = false` in config closes the door: unknown certificates are refused at the TLS handshake.
- Request bodies from unpaired clients are never logged beyond the `name_hint`.

### 3.3 Changing access

| Change | Effect on that agent's operations |
|---|---|
| **Unpair** | Operations awaiting a decision or awaiting dispatch are rejected (`access_revoked`). Held and finished results are no longer delivered: polls return `403`. A running operation finishes and is recorded; its result is not delivered. |
| **Remove a target** from its list | Its operations on that target awaiting a decision or dispatch are rejected (`access_revoked`). Finished results stay deliverable. |
| **Block** | As unpair, and the fingerprint is refused from then on. |
| **Re-pair** a fingerprint | A fresh pairing. Operations from the earlier pairing stay inaccessible. |

### 3.4 `agents.toml`

```toml
[agents."sha256//q1w2e3…"]
name = "reports-agent"
targets = ["dev-app", "replica-app"]
default_target = "dev-app"
paired_at = 2026-01-05T09:00:00Z
pairing_id = "…"            # new on every pairing; operations record it

[blocked]
fingerprints = ["sha256//…"]
```

Editable from the TUI (rename, change targets, unpair, block, unblock) or by hand while the app is stopped. The app reads it on start and rewrites it atomically on every change.

---

## 4. The HTTP API

All endpoints need a paired client certificate except `POST /pair`. Bodies are JSON. Request bodies are at most 256 KB.

### 4.1 Envelopes

Every response has `type` and `_guidanceForAgents` (a short natural-language paragraph on what to do next, specific to the response). Clients branch on `type` only.

| Endpoint | Success `type` |
|---|---|
| `POST /pair` | `pairing_requested` (with `fingerprint`) |
| `GET /targets` | `targets` (with `targets`, `default_target`) |
| `POST /operations`, `GET`/`DELETE /operations/{t}` | the operation types of §4.5 |
| Any failure: `400`, `403`, `404`, `409`, `413`, `500` | `error`, with `error: {code, message}`; never `data` |

Every response carries `Cache-Control: no-store`.

### 4.2 Targets

```
GET /targets   → 200 {"type": "targets",
                      "targets": [{"name": "dev-app", "description": "Dev app (orders, products)"}],
                      "default_target": "dev-app", "_guidanceForAgents": "…"}
```

Only targets this agent may use. Name and description only: colours, transports, hosts and confirmation settings stay server-side.

### 4.3 Submitting

```
POST /operations
Idempotency-Key: <any string up to 200 chars>       (optional)

{"target": "replica-app", "why": "Count orders this week", "sql": "SELECT …", "timeout": 30}
```

| Field | Required | Rules |
|---|---|---|
| `target` | no | A target this agent may use. Default: the agent's `default_target`. |
| `why` | yes | 1–300 characters, one line, no control characters. Shown above the SQL. |
| `sql` | yes | 1 byte–100 KB of valid UTF-8. Any SQL at all. Control characters other than tab, newline and CR are refused, as are unpaired surrogate escapes. |
| `timeout` | no | Integer seconds, 1–the target's `max_timeout`. Default 10. |

- Unknown keys, duplicate keys and wrong types (`"timeout": "30"`) are refused with `400` and a message saying what was wrong. This catches agent typos; it is not a safety rule.
- **Locking in.** On receipt the server builds the **operation**: the exact `sql` and `why`, the resolved target name, the resolved timeout, the agent's fingerprint and `pairing_id`, the SHA-256 of the request body, and the **target digest** (SHA-256 of the target's canonicalised config table: everything that affects where and how it runs). The operation is written to disk before the response is sent and never changes. The approver reviews the operation; the transport runs the operation.
- **Refused on arrival** (`400`, nothing queued, no bell, audited as `refused`): the field rules above; `target_not_allowed` (not one of the agent's targets); and, for a `read_only = true` target, `read_only_target`: SQL with a WRITE, DDL, WRITES A FILE, UNPARSEABLE or TRANSACTION MODE badge (§8). The guidance names the badge that tripped. **This refusal is advisory, not a security feature:** keyword matching can be fooled. It saves the approver's time; read-only credentials and the read-only session are what protect the target (§7). The guidance, the agent guide and the TUI help all say so.
- **Target changes.** The target digest is compared on startup and again at dispatch (§6.1). If the target's config has changed since the operation was locked in, or the target no longer exists, the operation is rejected (`target_changed` / `target_removed`) and the agent is told to resubmit if it still matters. There is no re-review: a new submission is reviewed against the new config.
- On success: `201 {"type": "queued", "reason": "awaiting_decision", "token", "sha256", "target", "timeout", "expiresAt", "retryAfterMs": 5000, "_guidanceForAgents"}`.
- **Idempotency.** The key is stored with the operation, created atomically with it, and lives as long as the operation's record. Same agent + same key + same body hash returns `200` with the operation's **current state envelope without `data`** (never results: those come only from `GET`, §4.6). Same key, different body: `409`.
- **Authorization and creation are one step**, under the state lock (§4.5): an unpair or target removal that happens at the same moment either wins (the POST is refused) or loses (the operation exists and is then rejected by it). There is no in-between.
- Tokens are random 128-bit values (hex). They are not secrets: an agent can only read its own operations; any other token returns `404`.

### 4.4 Polling and withdrawing

```
GET    /operations/{token}
DELETE /operations/{token}   → 200 {"type": "rejected", "error": {"code": "withdrawn"}, …}
```

Agents poll, respecting `retryAfterMs` and backing off (5s up to 60s). The guide says an operation can stay queued for hours: the approver decides on their own schedule; do not resubmit.

`DELETE` only succeeds while the operation is `awaiting_decision`. In any other state it returns `409` as an `error` envelope (`not_withdrawable`) naming the current state, and never `data`.

### 4.5 States

Internally an operation is in exactly one state. All transitions go through one lock and are written to disk before anyone is told about them, so competing actions (approve vs withdraw vs expiry vs unpair) have exactly one winner.

| Internal state | Public envelope | Notes |
|---|---|---|
| `awaiting_decision` | `queued`, `reason: "awaiting_decision"` | Withdrawable. Expires (§4.7). |
| `awaiting_dispatch` | `queued`, `reason: "approved_waiting"` | The approver approved; waiting for a transport slot. Not withdrawable, does not expire. |
| `running` | `queued`, `reason: "running"` | Recorded on disk **before** the transport sends any SQL. |
| `held` | `queued`, `reason: "held"` | Ran; the approver has not decided whether to share. |
| `done` | `approved` | With rows or outcome (§4.6). |
| `rejected` | `rejected` | `error.code`: `human_denied` (the approver's reason in `error.userMessage` if given), `withdrawn`, `access_revoked`, `target_changed`, `target_removed`. |
| `expired` | `timed_out` | The approver did not decide in time. Resubmit if it still matters. |
| `failed` | `failed` | See §6.3 for codes. Never used for a SQL error. |

- **Restart.** Before the queue is shown or the listener opens, every unfinished operation is reconciled: rejected `access_revoked` if its pairing is gone or the target is no longer the agent's (e.g. `agents.toml` edited while stopped), rejected `target_changed` / `target_removed` if its target digest no longer matches. Then `awaiting_dispatch` reverts to `awaiting_decision`, marked "approval lost on restart": the approver approves again, so a run never starts without them present. `running` becomes `failed` / `outcome_unknown` (§6.3).
- **Access changes** while the app runs (§3.3) apply under the same lock, and dispatch re-checks access as well as the digest, so an approval can't slip a run past an unpair.
- **Hold and failure.** Under hold, a run that ends with a SQL error is held like any other (the error message can quote data). A run that ends `failed` (it never got to a result) goes straight to `failed`: there is nothing to hold.

### 4.6 Results

`GET /operations/{token}` is the **only** way results leave the server.

When the approver shares the rows:

```json
{
  "type": "approved",
  "token": "…",
  "data": {
    "shared": true,
    "status": "ok",
    "target": "replica-app",
    "duration_ms": 412,
    "results": [
      {"columns": ["status", "n"], "rows": [["open", "5"], [null, {"b64": "/w=="}]],
       "row_count": 2, "affected_rows": null}
    ],
    "error": null,
    "truncated": false
  },
  "_guidanceForAgents": "…"
}
```

- `status`: `ok`, `error` (the SQL failed; `error` is `{"code": <MySQL error number>, "message": …}`, and `results` holds what earlier statements returned), or `timeout` (stopped at the timeout and confirmed stopped, or told to stop while every statement completed anyway, which `executed: "all"` shows; if the transport could not confirm, the operation is `failed` / `outcome_unknown` instead).
- `executed`: how much of the SQL took effect, independent of `status`: `all` (every statement completed), `partial` (some statements completed before an error, timeout or stop, and their effects stand), or `none` (the first statement failed). `partial` comes with guidance that earlier statements' changes are **not** rolled back unless the SQL used its own transaction, and that the agent must not resubmit the batch without checking.
- One entry in `results` per statement that produced a result set or an affected-row count.
- Values are strings exactly as the database sent them, or `null`. Bytes that are not valid UTF-8 are `{"b64": "…"}`. Column names follow the same rule. The API carries raw data, JSON-escaped; the visible-escape treatment of §9 is for the terminal and `.txt` files only.
- **Size.** The whole `data` object, as serialised, is at most 10 MB. Everything counts: column lists, rows, error text. Result sets are emitted in order, rows in order; the first item (row, or a whole result set's header) that would cross the limit and everything after it are dropped, `truncated: true`, and each result set keeps its true `row_count` (result sets dropped entirely are counted in `results_omitted`). A single value is never split. An error message is cut to 4 KB. The full output stays in `out/` for the approver.
- The connection banner (user, host, schema) is never sent. The agent learns which target ran the query, not where the target lives.

When the approver does not share the rows (**outcome only**, §5.1):

```json
{"type": "approved", "token": "…",
 "data": {"shared": false, "status": "error", "target": "replica-app", "duration_ms": 412,
          "row_counts": [2], "affected_rows": [null], "error": {"code": 1146}},
 "_guidanceForAgents": "…"}
```

No values, no column names, no error message text (a MySQL error message can quote data). The agent does learn the status, error number, row counts and timing. That is deliberate (§1 non-goals): the confirmation screen for these decisions states exactly what the agent will learn.

### 4.7 Delivery and lifetimes

- A `queued` operation in `awaiting_decision` expires `queue_expiry` (default 24h) after submission. Polls then return `timed_out`; the TUI lists it under finished requests as `expired`. Other states never expire.
- **First delivery.** The first `GET` that returns `data` records `first_delivered_at` in `state.json` (and a `delivered` audit line) **before** writing the response body. It is set once and never extended, whether that response completes or not, and whatever concurrent polls do.
- For `refetch_window` (default 1h) after `first_delivered_at`, `GET` returns the same `data` again, e.g. after a dropped connection. After that: `{"type": "approved", "consumed": true}` without `data`. The files stay for the approver.
- Nothing is pruned automatically.

### 4.8 The client

The binary is also the agent's side of this API: `keygen`, `connect`, `whoami`, `targets`, `ask`, `result`, `withdraw` (AGENT-GUIDE §0). It adds no API of its own. It exists so that these rules are kept in one place rather than by each agent.

**Identity comes from the environment.**

- The key is `SQL_PENDING_AGENT_KEY`, the server `SQL_PENDING_SERVER`, and its pinned fingerprint `SQL_PENDING_SERVER_KEY`.
- `keygen` prints a new key (base64 of PKCS#8, one line; PEM is accepted too) with its fingerprint, and saves it nowhere.
- No certificate is kept. Identity is the key (§3.1), so the client self-signs one on each run.
- Files are the fallback. With nothing in the environment, the client reads `agent.key` and `server.json` from the agent directory (`--agent`, `$SQL_PENDING_AGENT`, default `./sql-pending-agent`). Only `keygen --file` and `connect HOST:PORT FINGERPRINT` write them. `keygen --file` never replaces a key, and `connect` never makes one.
- `whoami` says where the key and the server come from, and never prints the key.
- A server whose key is not the pinned one is refused before anything is sent. Redirects are not followed.

**One request stays one request.**

- `ask` saves the request, with its idempotency key, in `requests/` in the agent directory before sending it.
- Until that request is over, the same `--target`, reason, SQL and `--timeout` as typed, from the same agent key to the same server address, carry on with it. (Naming the default target, or the default timeout, is a different request from leaving it out: the client doesn't know the defaults.) That holds after a crash, a kill, an unanswered POST or a closed server.
- A lock per request keeps two runs of the same `ask` from both sending it. The second exits 75.
- When the request is over its record is removed, so asking the same thing later is a new request. A refusal retires a key only when it answers that key's very first send. After a kill or an unanswered send, a refused request keeps its record and key: the earlier send may have got through.
- Records are written so as to survive a power loss before anything is sent.
- Only a record that is plainly absent means there was no request. One that can't be read, or isn't whole, stops the command.
- A token is acted on only by the agent key, and against the server, that made its request. Tokens are 32 hex digits and nothing else is taken for one.

**SQL that may have run is not sent again unasked.**

- After `failed` with any certainty but `not_sent`, the record stays, marked. The same `ask` is then refused (exit 4) without contacting the server, until `--again` is given.
- A `404` for a request the client knows it made is treated the same way. That is what a request from an earlier pairing gets, and whether it ran is not known.
- The mark goes only when the request that `--again` sends exists, not when that is refused.
- **Not covered:** a POST whose reply was lost, retried only after the same key was unpaired and paired again, is a new request to the server (idempotency keys are per pairing). The client cannot tell.

**Waiting.** `ask` and `result` wait `--wait` (default 90 seconds, to fit inside an agent's tool call) and then exit 75. The command's first call gets 10 seconds even so, and no call is started once the time is up. Nothing is lost by being stopped at any point.

**Output.** The result goes to stdout as the `data` object, or with `--table` as tables escaped as for a terminal (§9). Everything else goes to stderr, with server text escaped.

| Exit | Meaning |
|---|---|
| 0 | The result was printed and the SQL succeeded. |
| 1 | Usage, configuration, or a refusal. |
| 2 | Nothing ran. |
| 3 | The SQL failed or timed out; the result was printed. |
| 4 | It may have run. |
| 75 | Not decided yet, or no server. |

---

## 5. The approver's decisions

### 5.1 Keys

Deciding takes two steps: whether it runs, then what the agent gets. So no agent gets a result before the approver has had it on screen. That is not a promise that they read every row: sharing sends the whole result (up to the limit of §4.6), including rows further down than they scrolled.

| When | Key | Decision | Effect |
|---|---|---|---|
| Before | `r` | **Run** | Run and hold. The approver sees the result; the agent keeps seeing `queued` / `held`. |
| Before | `x` | **Reject** | Optional one-line reason. The agent gets `rejected` / `human_denied`. |
| After | `s` | **Share rows** | The agent gets the rows. Refused until the TUI has read them and can show them. |
| After | `o` | **Outcome only** | The agent gets the outcome only (§4.6). |
| After | `esc` | **Later** | It stays on the task list, held. |

The core also has the decisions `respond` (run, then share) and `dont_share` (run, then outcome only), and operations recorded with them stay valid. The TUI doesn't offer them.

**May have run.** A failed run whose certainty is not `not_sent` stays at the top of the task list until the approver marks it as seen (`enter` on its screen). That is recorded in `state.json` and the audit log (`acknowledged`), so a restart doesn't bring it back. It changes nothing for the agent.

**Keys meant for another screen.** A key does only what the approver could see it would do:

- **Quiet period.** When the screen changes without the approver asking, keys are ignored until they have paused for 0.7 seconds, and a line says so. That covers the open task changing state (help closes if it was up), a dialog closing because its request moved on, help closing, the rows finishing loading, the terminal becoming big enough again, and opening a may-have-run task.
- **Sharing.** `s` shares only while a row of values is on screen and the rows are not scrolled sideways. A result so big that not one row fits in the viewer can't be shared from the screen at all. Headings and counts don't count; a result with no rows needs its start on screen. Otherwise `s` scrolls to the first row and must be pressed again.
- **Cancelling.** `esc` on a running task asks first, since it means "back" everywhere else.
- **Text fields.** The key that opens one, still held, is not typed into it.

### 5.2 Confirmation

`r` and `o` open a confirmation bound to that operation's token. `o` always takes `y`: it runs nothing and sends no values, so the levels below are for `r`. `s` does not: the rows it sends are on screen. If the operation changes state while the dialog is open (withdrawn, expired, revoked), the dialog closes with a message and nothing runs.

- For `r`, the target's `confirm` level applies: `key` (press `y`) or `word:<word>` (type it, Enter).
- Stronger confirmation (§8): any operation with a WRITE, DDL, UNPARSEABLE or EXECUTABLE COMMENT badge needs the target's confirm word, or the target's name when `confirm = "key"`.
- While the dialog has a text field, printable keys only edit it. Enter with the wrong word clears it and runs nothing. A paste never counts as Enter.
- The dialog names the target and repeats the badges. For `o` it names the agent and says: "The agent will learn: whether it succeeded, the MySQL error number if any, row counts and how long it took. Not any values or messages."

A run that ends `failed` is not retried. The agent may submit again; the approver decides again.

---

## 6. Running

### 6.1 Sequence

1. Approve → `awaiting_dispatch` (on disk).
2. When the transport has a free slot (§12), under the state lock: access and the target digest are checked again (a failure rejects the operation as in §4.5). Otherwise → `running` (on disk).
3. The transport connects and **checks the destination before sending any SQL** (§12): where it actually connected must match the target's `expect` settings. A mismatch ends the run as `failed` / `destination_mismatch`, with nothing sent.
4. The transport sends the SQL and streams results into the operation's spool (§6.2).
5. The outcome is recorded; the core re-checks the reported destination against `expect` as a second safeguard. A mismatch found **here** means the SQL may have run in the wrong place: the operation is `failed` / `wrong_destination` with certainty `may_have_run`, the TUI shows the actual destination on its alarm screen, and no rows are delivered.
6. → `held` or `failed` (`done` for the core's `respond` and `dont_share`).

### 6.2 Results on disk

- Transports stream result sets and rows to a sink the core provides, which appends them to `operations/<token>/results.jsonl`. Memory use does not grow with the result size; the TUI viewer and the API read from the spool.
- If the spool or any record cannot be written (e.g. disk full), the core cancels the run at once and records the operation as `failed` / `outcome_unknown` (the SQL may already have run), with a loud error in the TUI. State and audit writes are attempted regardless. (A run with proof that nothing was sent stays "not sent": it had no results to lose.)
- There is no row or size cap on what the approver keeps; the API limit of §4.6 is separate.

### 6.3 Failure codes and certainty

Every finished run records whether the SQL was **not sent**, **completed**, or **may have run**. Failures:

| Code | Meaning | Certainty |
|---|---|---|
| `transport_error` | Could not connect / authenticate / start (e.g. SSH refused) | not sent |
| `destination_mismatch` | The transport found, before sending, that it was connected somewhere other than the target's `expect` | not sent |
| `wrong_destination` | The core's second check found a mismatch after the run | may have run |
| `cancelled` | The approver cancelled, and the transport has positive evidence the SQL never reached the database | not sent |
| `outcome_unknown` | Cancelled, crashed, timed out without confirmation, or lost contact without positive evidence either way; or results could not be stored | may have run |

**"Not sent" needs positive evidence**, e.g. SSH failed to authenticate, or the remote side reported stopping before it sent the query. Losing contact is never evidence: the far end may already hold the SQL. When the transport can say more, it does (e.g. "no contact was ever made; very likely not run"), but the certainty stays `may_have_run`.
| `internal_error` | A bug | stated per case |

`outcome_unknown` and `wrong_destination` are loud everywhere: a red task at the top of the TUI's list until the approver has seen it (§5.1), a warning in the window title, and guidance to the agent saying the SQL **may have run, possibly partly**, so it must not resubmit a write without checking the data or asking the approver. The same warning accompanies `executed: "partial"` (§4.6). Nothing is ever retried automatically, including after a restart.

The agent guide tells agents that multi-statement writes should carry their own `START TRANSACTION; … COMMIT;`: if a run is then cut off, MySQL rolls the uncommitted work back. The app never adds a transaction itself: what runs is what arrived.

---

## 7. Targets

A **target** is a named database destination the approver defines in an instance's config. Agents see only its name and description.

```toml
[targets.replica-app]
description = "Production replica of app"   # shown to agents
color = "blue"                    # marker beside its name in the TUI: name, #rrggbb or ANSI number
label = "PROD REPLICA app"        # its name in the TUI; default: the target name
confirm = "word:replica"          # required: "key" (press y) or "word:<word>"
read_only = true                  # required: true or false, no default
max_timeout = 120                 # optional, seconds, default 120
transport = "exec"                # the only transport (§12)

[targets.replica-app.expect]      # required: where a run must actually connect
host = "app-replica.example.com"
port = 3306
user = "app_ro"
schema = "app"

[targets.replica-app.exec]        # the transport's own settings, opaque to the core
command = ["/opt/plugins/mysql-plugin"]
[targets.replica-app.exec.params] # opaque to the transport too: handed to the plugin
database = "app"
```

- `confirm`, `read_only` and `expect` have no defaults: a target missing any of them is a config error.
- `expect` is what makes a misconfigured target (say, a "replica" whose credentials actually point at the primary) fail before running anything. Every field the transport can report must be given.
- **`read_only` means a read-only session**, nothing more. With `read_only = true` the transport opens a read-only transaction, so ordinary writes fail in the database. It does not stop everything: MySQL still allows writes to temporary tables, some statements end the transaction with an implicit commit, and a session setting is only as strong as the credentials behind it. **The real boundary is database credentials without write privileges.** The TUI says this: the target's screen recommends read-only credentials, and setup lists each `read_only = true` target with that recommendation, until its config sets `credentials_read_only = true` (the approver's statement that they have done so; the app cannot check it).
- `color` is a small marker, never a warning. Red is allowed but a poor choice: everywhere else in the TUI it means that something went wrong (§9).
- Unknown keys in config are errors. Config errors are all reported at once at startup, and the app refuses to start.

---

## 8. Badges

The gate reads each request with a MySQL-aware tokenizer (strings with backslash escapes and doubled quotes, `` `identifiers` ``, `--`, `#` and `/* */` comments) and shows loud badges above the SQL. On a writable target badges never block; they decide how strong the confirmation is (§5.2). On a read-only target some of them refuse the request on arrival, as an advisory convenience (§4.3). Either way they err on the loud side.

The tokenizer assumes MySQL's default lexing (backslash escapes on, `"` as a string quote). Transports must run the SQL under matching settings (for the exec transport, its plugins must; docs/PLUGINS.md): the example php-mysqli plugin pins the session `sql_mode` to remove `NO_BACKSLASH_ESCAPES` and `ANSI_QUOTES` before sending the operation's SQL, and the connection character set to `utf8mb4`. SQL that changes `sql_mode` itself gets the SESSION CHANGE and UNPARSEABLE badges, since the statements after it may lex differently.

| Badge | When (keywords outside strings, identifiers and ordinary comments) |
|---|---|
| **WRITE** | INSERT, UPDATE, DELETE, REPLACE, LOAD, CALL, HANDLER, DO, or FOR UPDATE / FOR SHARE, anywhere in a statement (so `WITH … DELETE` counts) |
| **DDL** | CREATE, ALTER, DROP, TRUNCATE, RENAME, GRANT, REVOKE, anywhere in a statement |
| **MULTIPLE STATEMENTS (n)** | More than one statement |
| **NO WHERE** | An UPDATE or DELETE statement with no WHERE |
| **EXECUTABLE COMMENT** | `/*! … */`, which the server runs as SQL, or `/*M! … */`, which MariaDB does. Its contents are also checked for the badges above. |
| **WRITES A FILE** | INTO OUTFILE / INTO DUMPFILE |
| **SESSION CHANGE** | SET, USE, LOCK, UNLOCK |
| **TRANSACTION MODE** | START TRANSACTION, BEGIN, COMMIT, ROLLBACK, XA, SAVEPOINT, SET … TRANSACTION, or setting `transaction_read_only` / `tx_read_only` |
| **UNPARSEABLE** | Unterminated string, identifier or comment: what runs may not be what it looks like |

A request with none of the badges that suggest a change shows a calm **READ** chip instead. Badges are amber, NO WHERE the loudest; none is red. Whether the target is read-only is in the request's header, not a badge.

A keyword match is enough: a column named `update` in backticks is not matched, but an unquoted one is, and that is acceptable noise.

---

## 9. The TUI

A list of tasks in front, one screen per task, and setup behind Tab.

```
 sql-pending                                                          3 to do

 ▶ ⚠ CHECK   claude → dev-app                 MAY HAVE RUN                 4m
   SHARE?    claude → replica-app             ✓ 5 rows                     2m
   APPROVE   claude → dev-app                 ⚠ WRITE                     now

 ── done today ───────────────────────────────────────────────────────────────
   ✓ shared    claude → replica-app            12 rows                  15:40
   ✗ rejected  claude → dev-app                WRITE                    15:22

  enter  open    tab  setup    ?  help    q  quit
```

```
 ‹ tasks                                                               3 of 3
 ▌ DEV app  dev-app                                               ⚠ CAN WRITE

 claude  “Reset the active flag”

  ⚠ WRITE   ⚠ NO WHERE   every row

   SQL
   UPDATE users
   SET is_active = 0

  r  Run    x  Reject    i  details    esc  back
```

- **The list** has a row for everything unfinished: **APPROVE** (awaiting a decision), **SHARE?** (held), **PAIR**, **RUNNING** (spinner and elapsed time), **WAITING** (approved, no free slot yet), and **CHECK** (may have run, §5.1). Problems come first, then CHECK, then the rest by arrival, oldest first; a request keeps its place as it goes from APPROVE to RUNNING to SHARE?. Below are the last 20 finished requests, today's apart from earlier ones, which open too.
- **The cursor follows the task, not the row.** What arrives or finishes never puts another task under it. No screen opens or closes by itself; the open task's screen shows its new state in place. The one exception is a dialog whose operation has changed state (§5.2).
- **A request's screen:** the target's marker and label, READ-ONLY or CAN WRITE, the agent, `why`, badges, then the SQL in full: wrapped, scrollable, simple syntax highlighting, never truncated. A line that carries on is marked `↳`, and a count says how many lines are out of view. `i` shows the details: times, limit, destination, plugin, token, body hash.
- **While running:** spinner, elapsed time, timeout, the transport's progress hint (e.g. "waiting for SSH"). `Esc` asks, then cancels the run, and `Tab` leaves it running. Other tasks can be dealt with meanwhile.
- **After a run:** what happened, any SQL error and warnings, and the rows, which scroll both ways (at most 32 MB; the output file has everything). Nothing has been sent to the agent yet, and the screen says so.
- **Setup:** which agent may use which target, the blocked keys, the targets, and the server's address and key. An agent's screen changes its targets, renames, unpairs or blocks it. A target's screen is read-only: targets change only in `config.toml`.
- **Problems** (a state, audit or access change that could not be saved) are a red row at the top of the list, which opens all of them. They stay until the next start.
- **Red** is for problems and for runs that may have run, and nothing else. Every colour comes with a word or a symbol, so the screens read the same under `NO_COLOR`. (A target whose `color` is red still gets a red marker.)
- **Escaping:** all text from agents and databases (names, hints, `why`, SQL, results, error messages, logs) is drawn with C0/C1 controls, DEL, invalid UTF-8, bidi controls, and zero-width and other invisible characters replaced by visible escapes, written as `^[`, `\x9b` or `\u202e`. Escapes are drawn in a distinct style (reverse video), so literal text that merely looks like an escape (an actual backslash and `x9b` in the data) is drawn plainly and can be told apart.
- **Notification:** the window title is `(N) sql-pending`, N being the tasks that need the approver, or `⚠ sql-pending` while a run that may have run is unseen. Each new request or new pairing request rings the terminal bell once.
- The footer has the main keys that work now, and `?` explains the rest. `q` on the list quits, asking first if a run is in flight. `ctrl+c` does the same from any screen; nothing is decided by it, and whatever was being typed is dropped. Below 60×16 the TUI asks for more room and decides nothing.

### Notify command

Optional, per instance:

```toml
notify_command = ["curl", "-s", "-d", "@-", "https://ntfy.example/sql-pending"]
```

Run (argument list, no shell) on each new request or new pairing request, with a short message on stdin: instance, agent name (or "unpaired"), target, token prefix. Never SQL, `why`, name hints or results. Fire-and-forget: a 10-second limit, failures shown in the status line, never blocking.

---

## 10. Records

### Audit log

`audit.jsonl`, one line per event: `received`, `pair_requested`, `paired`, `dismissed`, `unpaired`, `approved` (with the decision: respond / hold / don't share), `refused`, `run_started`, `run` (status, certainty, rows, duration, banner, output path), `shared`, `withheld`, `rejected` (code and reason), `withdrawn`, `expired`, `delivered`, `acknowledged` (the approver has seen that a run may have run), `exported` (the approver took a CSV copy; with the files). Each line has time, token, agent name, fingerprint and pairing id, target, target digest and body SHA-256; `received` also has `why` and the SQL. Written with `O_APPEND` and synced.

An approval, a share or withhold, an acknowledgement, and an access change that grants or edits (pair, targets, rename, unblock) happen only once their audit line is written; if the change then can't be saved, a `…_not_recorded` line corrects it. Taking access away (unpair, block, dismiss) never waits: it applies at once, anything that couldn't be written is reported loudly, and `agents.toml` is retried until it is saved.

### Exports

`e` on a result, before or after it is shared, writes its rows as CSV. It is the approver's own copy: nothing is sent, the request doesn't change, and the audit log gets an `exported` line.

- **Where:** `exports/<time>-<agent>-<target>-<token prefix>.csv`, mode 0600, one file per result set (numbered when there are several).
- **Whole files only:** every file is written whole before any is renamed into place, so no partial file ever appears. Exporting a result again writes the same bytes, so it never harms an earlier copy. If a rename fails partway through several result sets, the files already in place stay, and the error and the audit line (`incomplete`) say so.
- **Not exact:** NULL becomes an empty cell (a lone one is written `""`, so no row is lost). `out/<token>.jsonl` remains the exact copy.
- **Formulas:** values and column names can be an agent's doing, so a cell a spreadsheet would run gets a leading apostrophe. That is a cell which, after any leading spaces or invisible characters, starts with `=` or `@`, or with `+` or `-` and is not a plain number; or which starts with a tab or carriage return.

### Output files

For each run, `out/<token>.txt` (escaped, safe to `cat`) and `out/<token>.jsonl` (the raw result lines):

```
# token: 3f9a…   agent: reports-agent   target: replica-app (PROD REPLICA app)
# sha256: 8c1e…   target digest: 77ab…
# banner: replica app app_ro@app-replica.example.com:3306/app
# ran: 2026-01-05T09:12:34Z  duration: 0.41s  status: ok  certainty: completed  rows: 2  decision: hold
# why: Count orders this week
# sql:
#   SELECT status, COUNT(*) AS n, …
+--------+---+
| status | n |
...
# transport log (complete, escaped):
#   ...
```

---

## 11. Config

`<home>/config.toml`, created on first start:

```toml
listen = "127.0.0.1:8443"     # widen on purpose, e.g. "0.0.0.0:8443"
pairing = true                # false: unknown client certificates are refused at the handshake
queue_expiry = "24h"
refetch_window = "1h"
# notify_command = ["…"]

# [targets.<name>] … (§7); none by default
```

Unknown keys are errors. All errors are reported together.

---

## 12. Transports

A **transport** gets one approved operation to a database and brings results back. The core knows nothing about how.

### 12.1 Interface

```go
type Transport interface {
    // Configure validates the target's transport table and returns a runner for it.
    Configure(target string, table map[string]any) (Runner, error)
}

type Runner interface {
    MaxConcurrent() int           // runs of this target's transport in flight at once
    Grace() time.Duration         // extra time beyond the timeout before the core kills the run
    // Start begins a run and returns at once. The core owns the Run handle.
    Start(req Request, sink Sink) (Run, error)
}

type Run interface {
    Done() <-chan Outcome         // delivers exactly one Outcome
    Cancel()                      // ask the run to stop (the approver pressed Esc)
    Kill()                        // stop now: kill every process the run started; must return
                                  // within seconds whatever state the transport is in
}

type Request struct {
    SQL      string
    Timeout  time.Duration
    ReadOnly bool
    Expect   Destination          // from the target's [expect] table
    Progress func(string)         // short hints for the TUI, e.g. "waiting for SSH"
}

type Sink interface {             // the core's spool (§6.2)
    ResultSet(columns []Value) error
    Row(values []Value) error
    Affected(n int64) error
}

type Outcome struct {
    Status      string            // ok | error | timeout | failed
    Certainty   string            // not_sent | completed | may_have_run
    FailureCode string            // §6.3, when Status is failed
    Destination Destination       // where it actually connected, as reported by the far end
    ReadOnly    bool              // the session really was read-only
    Error       *SQLError         // the SQL failed: number + message
    Log         string            // complete transport log, for the output file (capped at 1 MB)
}
```

Rules for every transport:

- **Destination before SQL.** After connecting and before sending any of the operation's SQL, the transport compares where it actually is (as reported by the database server, not as configured) with `Request.Expect`. On mismatch it sends nothing and returns `failed` / `destination_mismatch` / `not_sent`.
- **Read-only.** For `ReadOnly`, the transport opens a read-only session and reports `ReadOnly: true` only if the database confirmed it. The core treats a read-only target's outcome without that confirmation as `failed` / `outcome_unknown`, and delivers no rows.
- **Certainty.** `not_sent` only if the transport knows no SQL from the operation reached the database. Anything in doubt is `may_have_run`.
- **Cancellation.** `Cancel` must stop the run and everything it started, and the Outcome reports whether the database confirmed the stop.
- **Hard deadline.** The core calls `Kill` on a run that outlives `timeout + Grace()`, or that has not delivered an Outcome within a few seconds of `Cancel`. From that moment the core decides the outcome itself (`outcome_unknown`, unless the transport had already reported positive `not_sent` evidence), closes the sink so late rows are discarded, ignores any Outcome that arrives later, and frees the transport slot only once `Kill` has returned.
- Transports are registered by name in code. A target names one and gives it its own config table, validated at startup.

### 12.2 `exec`

The only transport. sql-pending ships no database code: each target's `command` names a **plugin**, a program the approver provides, and the exec transport runs it once per approved run. The protocol and a plugin's obligations are in `docs/PLUGINS.md`; `examples/php-mysqli` is a complete plugin for MySQL and MariaDB, kept outside the binary.

- Runs `command` (an argument list, never a shell string) in its own process group, and writes one JSON request to its stdin: protocol version, target name, the SQL and its SHA-256, the timeout, the read-only flag, `expect`, and the target's opaque `params` table. The SQL never appears on a command line.
- The plugin reports on stderr (`SQLP-HELLO`, `SQLP-DEST {json}`, `SQLP-SESSION {json}`, `SQLP-WARN`, `SQLP-ABORTED`, `SQLP-SENDING`, `SQLP-ERROR`, `SQLP-DONE`) and streams JSON Lines results on stdout into the sink. One output line (one row) may be at most 64 MB. Other stderr lines go to the log (capped at 1 MB).
- **Certainty is decided here, not by the plugin.** `not_sent` only on positive evidence: the plugin printed a well-formed `SQLP-ABORTED` before `SQLP-SENDING` and exited 4; the command could not be started; or, only for targets that set `not_sent_on_connect_failure = true` (the command is an ssh or docker wrapper that starts the plugin remotely), the plugin never said `SQLP-HELLO` and the last stderr line is a recognised ssh or docker failure (refused, unresolvable, authentication, no such container) with exit 255 or 1. A malformed terminal protocol line is never evidence: the run is `may_have_run`. Everything else after the process started, including a cancel before `SQLP-HELLO`, is `may_have_run`, with a note when no contact was ever made. The core also re-checks the reported destination and read-only confirmation (§12.1).
- Cancel sends SIGTERM to the process group; `Kill` sends SIGKILL. Killing a local ssh does not prove the remote side stopped, so after `SQLP-SENDING` a cancel is `may_have_run`, unless the plugin still delivers a well-formed outcome (DONE with exit 0 and matching results, or an SQL error or timeout with its exit status): then the cancel lost the race, and the outcome stands.
- A result set the failure cut off partway (no `result_end` before `SQLP-ERROR`) is marked unfinished; its rows stay in the approver's output file and are never delivered to the agent.
- Settings: `command` (required), `grace_seconds` (default 60, for SSH prompts such as a touch or a passphrase), `max_concurrent` (default 1), `not_sent_on_connect_failure` (default false), `params` (optional table).
- Run slots are per target. Targets whose runs mustn't overlap (two runs' SSH prompts can't be told apart) share a target-level `concurrency_group`; a group runs at most the smallest `max_concurrent` of its members. Progress hints: "starting the plugin", "plugin started; checking destination", "running".
- The target digest covers the config, `params` included, but not the plugin's own code.

---

## 13. Testing

- **Request validation:** table-driven: every field rule, unknown and duplicate keys, wrong types, size limits, idempotency (including that a repeated POST never returns `data`).
- **State machine:** every transition and every race: approve vs withdraw, approve vs expiry, approve vs unpair, poll during a run; exactly one winner each time. Restart from every state.
- **Locking in:** a request that omits target and timeout keeps its resolved values when the agent's default changes; an edited target config rejects queued and approved-waiting operations as `target_changed`, at startup and at dispatch.
- **Read-only refusals:** each refusing badge on a `read_only = true` target, and that the same SQL is queued normally on a writable target.
- **Certainty:** every failure path of the exec transport maps to the right certainty; nothing reports `not_sent` without positive evidence; a batch whose second statement fails reports `executed: "partial"`.
- **Delivery:** first delivery recorded before the body; refetch window; consumed; 10 MB truncation; outcome-only responses carry no values, column names or messages.
- **Badges:** table-driven over the tokenizer, including keywords hidden in strings and comments, `WITH … DELETE`, `;` inside literals, backslash escapes, `/*!` contents.
- **Escaping:** snapshot tests with ANSI/OSC sequences, C1 controls, bidi and zero-width characters, XSS-style payloads, and literal escape-looking text.
- **API:** handler tests with real mTLS: unpaired clients can only pair; agents can't see each other's tokens; unpairing takes effect on an open connection; every envelope type.
- **Plugin transit:** SQL with quotes, backslashes, `$`, `<<<`, `?>`, NUL and CR reaches the example plugin byte for byte, both on stdin and embedded by `pipe-php`, checked by a hook that echoes the SQL back without a database.
- **Integration:** the example plugin against a real database (local, or `docker compose` with MySQL 8.4 and a PHP container): a full run; destination mismatch sends nothing; read-only session (an `UPDATE` hidden from the badge scanner, sent straight to the transport, fails in MySQL on a `read_only = true` target); a write and a multi-statement batch on a `read_only = false` target; timeout of a long first statement in a batch; cancel before `SQLP-HELLO`, after `SQLP-ABORTED` and after `SQLP-SENDING`.

---

## 14. Deferred

- **LLM reviewer.** Automatic advisory review of each request by an LLM (first idea: via a hosted-model API key), shown on the request's screen. It would never see results, never approve, and its output would be escaped and labelled as opinion. Not designed yet.
- **More plugins.** E.g. PostgreSQL. New ways to reach a database are plugins, not transports.
