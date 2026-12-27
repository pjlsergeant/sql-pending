#!/usr/bin/env python3
"""sql-pending example plugin for the exec transport: runs the SQL on a SQLite
file. See docs/PLUGINS.md for the protocol and README.md in this directory.

Params: database, the path of an existing SQLite file.
"""
import base64
import hashlib
import json
import os
import pwd
import socket
import sqlite3
import sys
import time
import urllib.parse


def status(line):
    sys.stderr.write(line + "\n")
    sys.stderr.flush()


def payload(v):
    return json.dumps(v)  # ASCII only, so always one line


def abort(code, message):
    """Stopped before running any of the SQL: positive evidence it never ran."""
    status("SQLP-ABORTED " + payload({"code": code, "message": message or code}))
    sys.exit(4)


def out(v):
    sys.stdout.write(json.dumps(v) + "\n")


def cell(v):
    if v is None:
        return None
    if isinstance(v, bytes):  # TEXT too: see text_factory
        try:
            return v.decode("utf-8")
        except UnicodeDecodeError:
            return {"b64": base64.b64encode(v).decode("ascii")}
    return repr(v) if isinstance(v, float) else str(v)


class LexesDifferently(Exception):
    pass


def split(sql):
    """Split sql into statements, refusing whatever SQLite and MySQL read
    differently.

    The badges the approver sees come from a scanner that reads SQL as MySQL does. In
    SELECT '\\'; DROP TABLE t; --' it sees one string; SQLite would run the
    DROP. Up to the first difference both agree on where every string and
    comment ends, so refusing at that point is enough.
    """
    stmts, start, i, n, content = [], 0, 0, len(sql), False
    while i < n:
        c = sql[i]
        if c in "'\"`":
            j = i + 1
            while True:
                if j >= n:
                    raise LexesDifferently("an unterminated " + c)
                if sql[j] == "\\" and c != "`":
                    raise LexesDifferently("a backslash in a string (an escape in MySQL, not in SQLite)")
                if sql[j] == c:
                    if sql[j + 1:j + 2] != c:
                        break
                    j += 1
                j += 1
            i, content = j + 1, True
        elif sql.startswith("--", i):
            if i + 2 < n and sql[i + 2] > " ":
                raise LexesDifferently("-- without a space after it (a comment in SQLite, not in MySQL)")
            while i < n and sql[i] != "\n":
                i += 1
        elif sql.startswith("/*", i):
            if sql.startswith(("/*!", "/*M!"), i):
                raise LexesDifferently("an executable comment (SQLite would skip it)")
            end = sql.find("*/", i + 2)
            if end < 0:
                raise LexesDifferently("an unterminated comment")
            i = end + 2
        elif c in "[#$":
            # [name] quotes in SQLite; # is a comment in MySQL; $name(…) is one token in SQLite.
            raise LexesDifferently(c + " outside a string")
        elif c == ";":
            i += 1
            # A CREATE TRIGGER has semicolons of its own; SQLite knows its end.
            if not content or sqlite3.complete_statement(sql[start:i]):
                if content:
                    stmts.append(sql[start:i])
                start, content = i, False
        else:
            content = content or not c.isspace()
            i += 1
    if content:
        stmts.append(sql[start:])
    return stmts


# PRAGMAs that only look. The others can write to the file or change how it is
# written, and the badge scanner doesn't know them.
READ_PRAGMAS = {
    "table_info", "table_xinfo", "table_list", "index_list", "index_info", "index_xinfo",
    "foreign_key_list", "foreign_key_check", "integrity_check", "quick_check", "compile_options",
}


def authorize(action, arg1, arg2, dbname, source):
    # ATTACH opens other files, which the destination check never saw. VACUUM
    # INTO counts as one.
    if action in (sqlite3.SQLITE_ATTACH, sqlite3.SQLITE_DETACH):
        return sqlite3.SQLITE_DENY
    if action == sqlite3.SQLITE_PRAGMA and (arg1 or "").lower() not in READ_PRAGMAS:
        return sqlite3.SQLITE_DENY
    return sqlite3.SQLITE_OK


def prepare():
    """Everything before the SQL. Any failure here is an abort."""
    req = json.loads(sys.stdin.buffer.read().decode("utf-8"))
    if req.get("protocol") != 1:
        abort("internal_error", "unsupported protocol version")
    sql, timeout, expect = req["sql"], req["timeout_seconds"], req["expect"]
    if hashlib.sha256(sql.encode("utf-8")).hexdigest() != req["sql_sha256"]:
        abort("internal_error", "SQL in the request does not match its SHA-256")
    read_only = req["read_only"] is not False
    path = req["params"].get("database")
    if not isinstance(path, str) or not path:
        abort("transport_error", "no database in the target's params")

    # rw, not rwc: never create a file. ro binds ATTACHed files as well.
    uri = "file:" + urllib.parse.quote(os.path.abspath(path)) + "?mode=" + ("ro" if read_only else "rw")
    try:
        db = sqlite3.connect(uri, uri=True, isolation_level=None, timeout=min(timeout, 5))
        db.execute("SELECT count(*) FROM sqlite_master").fetchone()  # really a database?
    except sqlite3.Error as e:
        abort("transport_error", "could not open %s: %s" % (path, e))

    dest = {
        "host": socket.gethostname(),
        "port": 1,  # SQLite has none
        "user": pwd.getpwuid(os.geteuid()).pw_name,
        "schema": next(r[2] for r in db.execute("PRAGMA database_list") if r[1] == "main"),
    }
    status("SQLP-DEST " + payload(dest))
    if any(dest[k] != expect.get(k) for k in dest):
        abort("destination_mismatch", "opened %s, expected %s" % (payload(dest), payload(expect)))

    if read_only:
        db.execute("PRAGMA query_only = ON")
        if db.execute("PRAGMA query_only").fetchone()[0] != 1:
            abort("transport_error", "could not make the session read-only")
    status("SQLP-SESSION " + payload({"read_only": read_only, "version": sqlite3.sqlite_version}))

    try:
        stmts = split(sql)
    except LexesDifferently as e:
        abort("transport_error", "refused: this SQL has %s, so its badges may not show what SQLite would run" % e)
    db.text_factory = bytes
    db.set_authorizer(authorize)
    return db, stmts, timeout


def run(db, stmts, timeout):
    done = 0
    start = db.total_changes

    def fail(kind, code, message):
        sys.stdout.flush()
        executed = "none" if done == 0 else "partial"
        if kind == "sql" and done == 0 and db.total_changes != start:
            # The statement failed after changing rows. They may stand
            # (INSERT OR FAIL) or have been undone (a trigger's, rolled
            # back): the count can't tell. "none" may be false, and
            # "partial" means whole statements completed, so: not known.
            kind, message = "unknown", "%s (the statement failed after changing rows; they may stand)" % message
        status("SQLP-ERROR " + payload({"kind": kind, "code": code, "message": message or "unknown error",
                                        "statement": done, "executed": executed}))
        sys.exit({"sql": 2, "timeout": 3, "unknown": 5}[kind])

    deadline = time.monotonic() + timeout
    db.set_progress_handler(lambda: time.monotonic() > deadline, 1000)
    for stmt in stmts:
        if time.monotonic() > deadline:
            fail("timeout", sqlite3.SQLITE_INTERRUPT, "the timeout passed between two statements")
        try:
            before = db.total_changes
            cur = db.execute(stmt)
            if cur.description is None:
                # rowcount is -1 for a write behind WITH. changes() counts
                # as rowcount does, but keeps an earlier statement's number
                # when this one wrote nothing (DDL), so ask only if it did.
                rows = cur.rowcount
                if rows < 0:
                    rows = db.execute("SELECT changes()").fetchone()[0] if db.total_changes != before else 0
                out({"type": "affected", "rows": rows})
            else:
                out({"type": "result", "columns": [cell(d[0]) for d in cur.description]})
                n = 0
                for row in cur:
                    out({"type": "row", "values": [cell(v) for v in row]})
                    n += 1
                out({"type": "result_end", "rows": n})
        except sqlite3.Error as e:
            code = getattr(e, "sqlite_errorcode", 0) or 0
            if code & 0xFF == sqlite3.SQLITE_INTERRUPT:
                fail("timeout", code, str(e))
            # After an I/O error SQLite can't always say what reached the file.
            fail("unknown" if code & 0xFF in (sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CORRUPT) else "sql", code, str(e))
        done += 1
    if db.in_transaction:
        status("SQLP-WARN the SQL left a transaction open: rolled back")
        db.rollback()
    sys.stdout.flush()
    status("SQLP-DONE " + payload({"statements": done, "executed": "all"}))


def main():
    status("SQLP-HELLO")
    try:
        db, stmts, timeout = prepare()
    except Exception as e:
        abort("internal_error", "%s: %s" % (type(e).__name__, e))
    status("SQLP-SENDING")
    try:
        run(db, stmts, timeout)
    except Exception as e:
        status("SQLP-ERROR " + payload({"kind": "unknown", "message": "%s: %s" % (type(e).__name__, e)}))
        sys.exit(5)


if __name__ == "__main__":
    main()
