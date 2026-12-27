<?php
// sql-pending example plugin for the exec transport: runs the SQL on MySQL or
// MariaDB through mysqli. See docs/PLUGINS.md for the protocol and README.md
// in this directory for how to run it.
//
// The request arrives as JSON on stdin, or, when a wrapper (pipe-php) has
// embedded it, in the constant SQLP_REQUEST_B64 so the whole plugin can be
// piped to a remote php with nothing written to disk there.
//
// Credentials come from the sqlp_credentials(array $params): array hook if a
// wrapper defined one (see pipe-php --with); otherwise from params: host,
// port, user, database, and the password from the environment variable named
// by password_env (default SQLP_PASSWORD).
//
// stderr protocol: SQLP-HELLO, SQLP-DEST {json}, SQLP-SESSION {json},
// SQLP-WARN <text>, SQLP-ABORTED {json} (stopped before sending the SQL),
// SQLP-SENDING, SQLP-ERROR {json}, SQLP-DONE {json}.
// stdout: JSON Lines of results.
ini_set('display_errors', 'stderr');
ini_set('log_errors', '0');
error_reporting(E_ALL);
fwrite(STDERR, "SQLP-HELLO\n");

const SQLP_WATCHDOG = <<<'SQLP_WATCHDOG_END'
$ctl = @fopen('php://fd/3', 'r');
if (!is_resource($ctl) || !class_exists('mysqli') || !function_exists('stream_select')) {
    exit(1); // no READY: the main script refuses to send the SQL
}
$probe = [$ctl];
$none = null;
if (@stream_select($probe, $none, $none, 0) === false) {
    exit(1);
}
fwrite(STDOUT, "READY\n");
$deadline = microtime(true) + $c['timeout'];
while (($usec = (int) ceil(($deadline - microtime(true)) * 1000000)) > 0) {
    $r = [$ctl];
    $w = $e = null;
    if (@stream_select($r, $w, $e, intdiv($usec, 1000000), $usec % 1000000) > 0) {
        $line = fgets($ctl);
        if ($line === "done\n") {
            exit(0); // the main script finished: nothing to do
        }
        if ($line === false) {
            break; // the main script died mid-query: kill its query now
        }
    }
}
mysqli_report(MYSQLI_REPORT_ERROR | MYSQLI_REPORT_STRICT);
try {
    // Thread ids only mean something on the server they came from, and a name
    // or proxy with several servers behind it can lead somewhere else.
    // Few tries, soon given up: the query is running past its timeout.
    $giveUp = microtime(true) + 10;
    for ($try = 1; ; $try++) {
        $k = mysqli_init();
        $k->options(MYSQLI_OPT_CONNECT_TIMEOUT, 10);
        $k->real_connect($c['host'], $c['user'], $c['password'], $c['schema'], $c['port']);
        $at = $k->query('SELECT @@hostname, @@port')->fetch_row();
        if ((string) $at[0] === $c['server_host'] && (int) $at[1] === $c['server_port']) {
            break;
        }
        $k->close();
        if ($try === 5 || microtime(true) > $giveUp) {
            throw new RuntimeException('connected to ' . $at[0] . ':' . $at[1] . ', not the server running the query');
        }
    }
    $k->query('KILL QUERY ' . (int) $c['thread']);
    fwrite(STDOUT, "KILLED\n");
    fwrite(STDERR, 'SQLP-WARN timeout passed or the run was cut off; sent KILL QUERY ' . (int) $c['thread'] . "\n");
    $killed = true;
    // KILL QUERY stops one statement. If it landed between two, or on one
    // that returns normally when killed (SLEEP), the rest of the batch runs
    // on: repeat it until the main script says the batch is over. Without a
    // main script to say so, stop once the thread is gone or after 10 s.
    $orphan = false;
    for ($giveUp = microtime(true) + 10; !$orphan || microtime(true) < $giveUp; ) {
        if ($orphan) {
            usleep(250000);
        } else {
            $r = [$ctl];
            $w = $e = null;
            if (@stream_select($r, $w, $e, 0, 250000) > 0) {
                if (fgets($ctl) === "done\n") {
                    exit(0);
                }
                $orphan = true;
                $giveUp = microtime(true) + 10;
            }
        }
        $k->query('KILL QUERY ' . (int) $c['thread']);
    }
} catch (Throwable $e) {
    if (!empty($killed)) {
        // The first KILL was answered for above; this is a repeat.
        if ($e->getCode() !== 1094) {
            fwrite(STDERR, 'SQLP-WARN could not repeat KILL QUERY ' . (int) $c['thread'] . ': later statements may still be running: ' . str_replace(["\r", "\n"], ' ', $e->getMessage()) . "\n");
        }
    } elseif ($e->getCode() === 1094) {
        fwrite(STDOUT, "GONE\n");
    } else {
        fwrite(STDOUT, "KILL_FAILED\n");
        fwrite(STDERR, 'SQLP-WARN timed out, and KILL QUERY ' . (int) $c['thread'] . ' failed: the query may still be running: ' . str_replace(["\r", "\n"], ' ', $e->getMessage()) . "\n");
    }
}
SQLP_WATCHDOG_END;

// Valid UTF-8? By PCRE, which php always has, unlike mbstring.
function sqlpUtf8(string $s): bool
{
    return preg_match('//u', $s) === 1;
}

// One line, safe to show in a terminal: C0 controls and DEL become \xNN, as do
// C1 controls in valid UTF-8, or every non-ASCII byte when it isn't UTF-8.
function sqlpEscape(string $text): string
{
    $unsafe = sqlpUtf8($text)
        ? '/[\x00-\x1F\x7F]|\xC2[\x80-\x9F]/'
        : '/[\x00-\x1F\x7F-\xFF]/';
    return preg_replace_callback($unsafe, static function (array $match): string {
        $shown = '';
        foreach (unpack('C*', $match[0]) as $byte) {
            $shown .= sprintf('\x%02X', $byte);
        }
        return $shown;
    }, $text);
}

function sqlpJson(array $v): string
{
    return json_encode($v, JSON_THROW_ON_ERROR | JSON_UNESCAPED_SLASHES | JSON_INVALID_UTF8_SUBSTITUTE);
}

function sqlpWarn(string $message): void
{
    fwrite(STDERR, 'SQLP-WARN ' . sqlpEscape($message) . "\n");
}

// Stopped before sending the SQL: positive evidence it never ran.
function sqlpAbort(string $code, string $message): never
{
    // Discard anything buffered (a credentials hook's stray output, say):
    // exit would flush it to stdout, unread, where results belong.
    while (ob_get_level() > 0) {
        ob_end_clean();
    }
    fwrite(STDERR, 'SQLP-ABORTED ' . sqlpJson(['code' => $code, 'message' => $message]) . "\n");
    exit(4);
}

function sqlpOut(array $line): void
{
    fwrite(STDOUT, json_encode($line, JSON_THROW_ON_ERROR | JSON_UNESCAPED_SLASHES) . "\n");
}

// A cell is null, a UTF-8 string, or {"b64": …} for bytes that are not UTF-8.
function sqlpCell(mixed $v): mixed
{
    if ($v === null) {
        return null;
    }
    $s = (string) $v;
    return sqlpUtf8($s) ? $s : ['b64' => base64_encode($s)];
}

set_error_handler(function (int $no, string $msg, string $file, int $line): bool {
    throw new ErrorException($msg, 0, $no, $file, $line);
});

$sqlpSent = false;
try {
    $raw = defined('SQLP_REQUEST_B64') ? base64_decode(SQLP_REQUEST_B64, true) : stream_get_contents(STDIN);
    if (!is_string($raw)) {
        sqlpAbort('internal_error', 'could not read the request');
    }
    $req = json_decode($raw, true, 16, JSON_THROW_ON_ERROR);
    if (($req['protocol'] ?? null) !== 1) {
        sqlpAbort('internal_error', 'unsupported protocol version');
    }
    $sqlpSql = $req['sql'] ?? null;
    $timeout = $req['timeout_seconds'] ?? null;
    $expect = $req['expect'] ?? null;
    $params = $req['params'] ?? [];
    if (!is_string($sqlpSql) || $sqlpSql === '' || !is_int($timeout) || $timeout < 1 || !is_array($expect) || !is_array($params)) {
        sqlpAbort('internal_error', 'malformed request');
    }
    if (!hash_equals((string) ($req['sql_sha256'] ?? ''), hash('sha256', $sqlpSql))) {
        sqlpAbort('internal_error', 'SQL in the request does not match its SHA-256');
    }
    $readOnlyWanted = ($req['read_only'] ?? true) !== false;
    set_time_limit($timeout + 30);

    // Credentials.
    if (function_exists('sqlp_credentials')) {
        ob_start();
        $cred = sqlp_credentials($params);
        $noise = ob_get_clean();
        if ($noise !== '') {
            // Not quoted: it may hold secrets.
            sqlpWarn('the credentials hook printed ' . strlen($noise) . ' bytes of output, discarded unread');
        }
    } else {
        $passVar = (string) ($params['password_env'] ?? 'SQLP_PASSWORD');
        $password = getenv($passVar);
        if ($password === false || $password === '') {
            sqlpAbort('transport_error', "password not set: export $passVar");
        }
        $cred = ['host' => $params['host'] ?? null, 'port' => $params['port'] ?? 3306, 'user' => $params['user'] ?? null,
            'password' => $password, 'database' => $params['database'] ?? null];
    }
    if (!is_array($cred)) {
        sqlpAbort('transport_error', 'the credentials hook returned no credentials');
    }
    foreach (['host', 'port', 'user', 'password', 'database'] as $k) {
        if (!isset($cred[$k]) || $cred[$k] === '') {
            sqlpAbort('transport_error', "no $k in the credentials");
        }
    }
    $host = (string) $cred['host'];
    $port = (int) $cred['port'];
    $username = (string) $cred['user'];
    $password = (string) $cred['password'];
    $database = (string) $cred['database'];

    // Connect.
    if (!extension_loaded('mysqli')) {
        sqlpAbort('transport_error', 'needs the mysqli extension');
    }
    mysqli_report(MYSQLI_REPORT_ERROR | MYSQLI_REPORT_STRICT);
    try {
        $db = mysqli_init();
        $db->options(MYSQLI_OPT_CONNECT_TIMEOUT, 10);
        $db->real_connect((string) $host, (string) $username, (string) $password, (string) $database, (int) $port);
        $db->set_charset('utf8mb4');
    } catch (mysqli_sql_exception $e) {
        sqlpAbort('transport_error', 'connect failed: ' . $e->getMessage());
    }

    // Destination check, before any of the operation's SQL.
    $d = $db->query('SELECT CURRENT_USER() AS u, @@hostname AS h, @@port AS p, DATABASE() AS s')->fetch_assoc();
    $at = strrpos((string) $d['u'], '@');
    $dest = [
        'host' => (string) $d['h'],
        'port' => (int) $d['p'],
        'user' => $at === false ? (string) $d['u'] : substr((string) $d['u'], 0, $at),
        'schema' => (string) $d['s'],
    ];
    fwrite(STDERR, 'SQLP-DEST ' . sqlpJson($dest) . "\n");
    if ($dest['host'] !== (string) $expect['host'] || $dest['port'] !== (int) $expect['port']
        || $dest['user'] !== (string) $expect['user'] || $dest['schema'] !== (string) $expect['schema']) {
        sqlpAbort('destination_mismatch', 'connected to ' . $dest['user'] . '@' . $dest['host'] . ':' . $dest['port'] . '/' . $dest['schema']
            . ', expected ' . $expect['user'] . '@' . $expect['host'] . ':' . $expect['port'] . '/' . $expect['schema']);
    }

    // Lex like the badge scanner: backslash escapes on, " quotes strings.
    $modes = array_filter(explode(',', (string) $db->query('SELECT @@session.sql_mode')->fetch_row()[0]),
        fn($m) => $m !== '' && !in_array(strtoupper($m), ['NO_BACKSLASH_ESCAPES', 'ANSI_QUOTES', 'ANSI'], true));
    $db->query("SET SESSION sql_mode = '" . $db->real_escape_string(implode(',', $modes)) . "'");

    $readOnly = false;
    if ($readOnlyWanted) {
        $db->query('SET SESSION TRANSACTION READ ONLY');
        $db->query('START TRANSACTION READ ONLY');
        $readOnly = (string) $db->query('SELECT @@session.transaction_read_only')->fetch_row()[0] === '1';
        if (!$readOnly) {
            sqlpAbort('transport_error', 'could not make the session read-only');
        }
    }
    try {
        // A fallback for the watchdog, so later than it: a SLEEP that this
        // limit stops returns normally, and would pass for a finished query.
        $db->query('SET SESSION MAX_EXECUTION_TIME = ' . (($timeout + 5) * 1000));
    } catch (mysqli_sql_exception $e) {
        sqlpWarn('no MAX_EXECUTION_TIME (' . $e->getMessage() . ')');
    }
    $s = $db->query('SELECT @@session.time_zone, @@system_time_zone, VERSION(), @@session.sql_mode')->fetch_row();
    fwrite(STDERR, 'SQLP-SESSION ' . sqlpJson([
        'read_only' => $readOnly, 'time_zone' => (string) $s[0], 'system_time_zone' => (string) $s[1],
        'version' => (string) $s[2], 'sql_mode' => (string) $s[3], 'thread' => $db->thread_id,
    ]) . "\n");

    // Watchdog: a separate process that KILLs the query at the timeout,
    // since multi_query() blocks this one. Credentials go over a pipe.
    $watchdog = null;
    $pipes = [];
    if (!function_exists('proc_open')) {
        sqlpAbort('transport_error', 'proc_open is unavailable, so the timeout cannot be enforced; nothing was run');
    }
    try {
        $c = ['host' => (string) $host, 'port' => (int) $port, 'user' => (string) $username, 'password' => (string) $password,
            'schema' => (string) $database, 'thread' => $db->thread_id, 'timeout' => $timeout,
            'server_host' => $dest['host'], 'server_port' => $dest['port']];
        $watchdog = proc_open([PHP_BINARY], [0 => ['pipe', 'r'], 1 => ['pipe', 'w'], 2 => STDERR, 3 => ['pipe', 'r']], $pipes);
    } catch (Throwable $e) {
        sqlpAbort('transport_error', 'could not start the watchdog (' . $e->getMessage() . '); nothing was run');
    }
    if (!is_resource($watchdog)) {
        sqlpAbort('transport_error', 'could not start the watchdog; nothing was run');
    }
    fwrite($pipes[0], "<?php\n\$c = " . var_export($c, true) . ";\n" . SQLP_WATCHDOG);
    fclose($pipes[0]);
    $r = [$pipes[1]];
    $w = $e = null;
    if (@stream_select($r, $w, $e, 10) < 1 || fgets($pipes[1]) !== "READY\n") {
        proc_terminate($watchdog, 9);
        sqlpAbort('transport_error', 'the watchdog did not start; nothing was run');
    }

    // Run the SQL as given.
    fwrite(STDERR, "SQLP-SENDING\n");
    $sqlpSent = true;
    $started = microtime(true);
    $done = 0; // statements that completed
    $failure = null;
    try {
        $db->multi_query($sqlpSql);
        do {
            $res = $db->use_result();
            if ($res instanceof mysqli_result) {
                sqlpOut(['type' => 'result', 'columns' => array_map(fn($f) => sqlpCell($f->name), $res->fetch_fields())]);
                $n = 0;
                while (($row = $res->fetch_row()) !== null) {
                    sqlpOut(['type' => 'row', 'values' => array_map('sqlpCell', $row)]);
                    $n++;
                }
                $res->free();
                sqlpOut(['type' => 'result_end', 'rows' => $n]);
            } else {
                sqlpOut(['type' => 'affected', 'rows' => $db->affected_rows]);
            }
            $done++;
        } while ($db->more_results() && $db->next_result());
    } catch (mysqli_sql_exception $e) {
        $failure = $e;
    }
    $duration = microtime(true) - $started;

    $killed = '';
    try {
        // The watchdog may already have exited (after a KILL QUERY): a
        // broken pipe here must not hide its answer.
        @fwrite($pipes[3], "done\n");
        @fclose($pipes[3]);
    } catch (Throwable $e) {
    }
    $killed = trim((string) stream_get_contents($pipes[1]));
    fclose($pipes[1]);
    proc_close($watchdog);
    if ($readOnlyWanted) {
        try {
            $db->query('ROLLBACK');
        } catch (Throwable $e) {
        }
    }

    $executed = $failure === null ? 'all' : ($done === 0 ? 'none' : 'partial');
    if ($failure === null && ($killed !== '' || $duration >= $timeout)) {
        // Some statements (SLEEP, for one) return normally when killed, and
        // the SQL may have finished just before the KILL. Either way every
        // statement completed, which "executed" says. The same goes when the
        // watchdog failed and MAX_EXECUTION_TIME did the stopping.
        fwrite(STDERR, 'SQLP-ERROR ' . sqlpJson([
            'kind' => 'timeout', 'code' => 0, 'message' => 'the timeout passed, but every statement completed; results may be incomplete',
            'statement' => $done, 'executed' => $executed, 'duration' => $duration,
        ]) . "\n");
        exit(3);
    }
    if ($failure === null) {
        fwrite(STDERR, 'SQLP-DONE ' . sqlpJson(['statements' => $done, 'executed' => $executed, 'duration' => $duration]) . "\n");
        exit(0);
    }
    $code = $failure->getCode();
    $timedOut = $code === 3024 || ($code === 1317 && $killed === 'KILLED');
    // Client errors (2000-2999, e.g. 2006 gone away, 2013 lost connection)
    // and the server dropping the connection mean its answer never arrived:
    // what ran is unknown. Every other code is the server's own answer.
    $dropped = [0, 1053, 1927, 4031];
    $kind = $timedOut ? 'timeout' : (($code >= 2000 && $code <= 2999) || in_array($code, $dropped, true) ? 'unknown' : 'sql');
    fwrite(STDERR, 'SQLP-ERROR ' . sqlpJson([
        'kind' => $kind, 'code' => $code, 'message' => $failure->getMessage(),
        'statement' => $done, 'executed' => $executed, 'duration' => $duration,
    ]) . "\n");
    exit($kind === 'timeout' ? 3 : ($kind === 'sql' ? 2 : 5));
} catch (Throwable $e) {
    if (!$sqlpSent) {
        sqlpAbort('internal_error', get_class($e) . ': ' . $e->getMessage());
    }
    fwrite(STDERR, 'SQLP-ERROR ' . sqlpJson(['kind' => 'unknown', 'code' => 0, 'message' => get_class($e) . ': ' . $e->getMessage()]) . "\n");
    exit(5);
}
