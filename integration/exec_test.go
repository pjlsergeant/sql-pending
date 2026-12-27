//go:build integration

// Integration tests for the exec transport and the example php-mysqli plugin
// against a real database.
//
// Local (php + MariaDB/MySQL on this machine): integration/run-local.sh
// Docker (MySQL 8.4 + a PHP container):        integration/run-docker.sh
//
// Environment:
//
//	SQLP_IT_COMMAND  JSON argv that runs the plugin (default: php examples/php-mysqli/runner.php)
//	SQLP_IT_PIPE     JSON argv that runs php on a script from stdin, for the pipe-php tests (default ["php"])
//	SQLP_IT_HOST, SQLP_IT_PORT  where the plugin finds the database (default 127.0.0.1:3306)
//	SQLP_IT_PASSWORD the test user's password (default sqlp_rw_pw)
package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/transport"
	"github.com/pjlsergeant/sql-pending/internal/transport/execplugin"
)

type sink struct {
	mu   sync.Mutex
	sets [][]transport.Value
	rows [][][]transport.Value
	aff  []int64
}

func (s *sink) ResultSet(c []transport.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sets = append(s.sets, c)
	s.rows = append(s.rows, nil)
	return nil
}

func (s *sink) Row(v []transport.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[len(s.rows)-1] = append(s.rows[len(s.rows)-1], v)
	return nil
}

func (s *sink) Affected(n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aff = append(s.aff, n)
	return nil
}

func argv(t *testing.T, env string, def []any) []any {
	if c := os.Getenv(env); c != "" {
		var argv []any
		if err := json.Unmarshal([]byte(c), &argv); err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		return argv
	}
	return def
}

func example(t *testing.T, file string) string {
	abs, err := filepath.Abs(filepath.Join("..", "examples", "php-mysqli", file))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func command(t *testing.T) []any {
	return argv(t, "SQLP_IT_COMMAND", []any{"php", example(t, "runner.php")})
}

func params() map[string]any {
	port, _ := strconv.Atoi(envOr("SQLP_IT_PORT", "3306"))
	return map[string]any{
		"host": envOr("SQLP_IT_HOST", "127.0.0.1"), "port": int64(port), "user": "sqlp_rw", "database": "sqlp_test",
		"password_env": "SQLP_IT_PASSWORD",
	}
}

func runnerWith(t *testing.T, cmd []any) transport.Runner {
	t.Helper()
	if cmd == nil {
		cmd = command(t)
	}
	r, err := execplugin.New("it", map[string]any{"command": cmd, "params": params(), "grace_seconds": int64(5)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func runner(t *testing.T) transport.Runner { return runnerWith(t, nil) }

func run(t *testing.T, r transport.Runner, req transport.Request, during func(transport.Run)) (transport.Outcome, *sink) {
	t.Helper()
	s := &sink{}
	if req.Timeout == 0 {
		req.Timeout = 10 * time.Second
	}
	x, err := r.Start(req, s)
	if err != nil {
		t.Fatal(err)
	}
	if during != nil {
		during(x)
	}
	select {
	case o := <-x.Done():
		return o, s
	case <-time.After(req.Timeout + r.Grace() + 30*time.Second):
		x.Kill()
		t.Fatal("run never finished")
	}
	return transport.Outcome{}, nil
}

var (
	destOnce sync.Once
	dest     transport.Destination
)

// expect discovers the real destination by asking for a wrong one: which
// also checks that a mismatch stops the run before any SQL is sent.
func expect(t *testing.T) transport.Destination {
	destOnce.Do(func() {
		o, s := run(t, runner(t), transport.Request{
			SQL: "UPDATE prices SET price = -1", Expect: transport.Destination{Host: "nowhere", Port: 1, User: "x", Schema: "y"},
		}, nil)
		if o.Status != transport.StatusFailed || o.Certainty != transport.NotSent || o.FailureCode != transport.FailDestinationMismatch {
			t.Fatalf("mismatch probe: %+v\nlog:\n%s", o, o.Log)
		}
		if len(s.sets)+len(s.aff) != 0 || o.Destination == nil {
			t.Fatalf("mismatch probe sent SQL or reported no destination: %+v", o)
		}
		dest = *o.Destination
		t.Logf("destination: %s", dest)
	})
	if dest.Host == "" {
		t.Fatal("no destination")
	}
	return dest
}

func scalar(t *testing.T, sql string) string {
	t.Helper()
	o, s := run(t, runner(t), transport.Request{SQL: sql, Expect: expect(t), ReadOnly: true}, nil)
	if o.Status != transport.StatusOK || len(s.rows) != 1 || len(s.rows[0]) != 1 {
		t.Fatalf("scalar %q: %+v\n%s", sql, o, o.Log)
	}
	return s.rows[0][0][0].S
}

func TestMain(m *testing.M) {
	os.Setenv("SQLP_IT_PASSWORD", envOr("SQLP_IT_PASSWORD", "sqlp_rw_pw"))
	os.Exit(m.Run())
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func TestHostileValuesArriveExactly(t *testing.T) {
	o, s := run(t, runner(t), transport.Request{
		SQL: "SELECT id, label, note FROM samples ORDER BY id", Expect: expect(t), ReadOnly: true,
	}, nil)
	if o.Status != transport.StatusOK || o.Certainty != transport.Completed || o.Executed != transport.ExecAll || !o.ReadOnly {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	rows := s.rows[0]
	if len(rows) != 3 || rows[1][1].S != "<script>alert(1)</script>\x1b[2J" || rows[1][2].S != "\xff\x00\xfe" || !rows[0][2].Null {
		t.Fatalf("values changed in transit: %#v", rows)
	}
	if rows[2][1].S != "C1\u009b31m" {
		t.Fatalf("C1 value: %q", rows[2][1].S)
	}
}

func TestReadOnlySessionStopsWrites(t *testing.T) {
	before := scalar(t, "SELECT price FROM prices WHERE category = 'books'")
	o, _ := run(t, runner(t), transport.Request{
		SQL: "UPDATE prices SET price = 0 WHERE category = 'books'", Expect: expect(t), ReadOnly: true,
	}, nil)
	if o.Status != transport.StatusError || o.Error == nil || o.Error.Code != 1792 || o.Executed != transport.ExecNone {
		t.Fatalf("write on a read-only session: %+v\n%s", o, o.Log)
	}
	if got := scalar(t, "SELECT price FROM prices WHERE category = 'books'"); got != before {
		t.Fatalf("price changed from %s to %s", before, got)
	}
}

func TestWritableTargetWritesAndReportsPartial(t *testing.T) {
	r := runner(t)
	defer run(t, r, transport.Request{SQL: "UPDATE prices SET price = 100 WHERE category = 'books'; UPDATE prices SET price = 50 WHERE category = 'toys'", Expect: expect(t)}, nil)

	o, s := run(t, r, transport.Request{SQL: "UPDATE prices SET price = 110 WHERE category = 'books'", Expect: expect(t)}, nil)
	if o.Status != transport.StatusOK || len(s.aff) != 1 || s.aff[0] != 1 || o.ReadOnly {
		t.Fatalf("write: %+v %+v\n%s", o, s, o.Log)
	}
	o, s = run(t, r, transport.Request{
		SQL:    "UPDATE prices SET price = 120 WHERE category = 'books';\nSELECT * FROM no_such_table;\nUPDATE prices SET price = 0 WHERE category = 'toys'",
		Expect: expect(t),
	}, nil)
	if o.Status != transport.StatusError || o.Executed != transport.ExecPartial || o.Error.Code != 1146 {
		t.Fatalf("partial batch: %+v\n%s", o, o.Log)
	}
	if scalar(t, "SELECT price FROM prices WHERE category = 'books'") != "120" || scalar(t, "SELECT price FROM prices WHERE category = 'toys'") != "50" {
		t.Fatal("partial batch: first statement should have committed and the third never run")
	}
}

func TestMultipleResultSetsOnReadOnly(t *testing.T) {
	o, s := run(t, runner(t), transport.Request{
		SQL: "SELECT 1 AS a; SELECT 'x' AS b, NULL AS c", Expect: expect(t), ReadOnly: true,
	}, nil)
	if o.Status != transport.StatusOK || len(s.sets) != 2 || s.rows[1][0][0].S != "x" || !s.rows[1][0][1].Null {
		t.Fatalf("%+v %+v\n%s", o, s, o.Log)
	}
}

func TestTimeoutIsEnforcedAndConfirmed(t *testing.T) {
	start := time.Now()
	o, _ := run(t, runner(t), transport.Request{
		SQL: "SELECT SLEEP(20)", Expect: expect(t), ReadOnly: true, Timeout: 2 * time.Second,
	}, nil)
	if o.Status != transport.StatusTimeout || o.Certainty != transport.Completed {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	if d := time.Since(start); d > 12*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestTimeoutOfLongFirstStatementInWritableBatch(t *testing.T) {
	o, _ := run(t, runner(t), transport.Request{
		// In a WHERE, a killed SLEEP is an error, as other statements are.
		SQL: "SELECT 1 FROM prices WHERE SLEEP(20); UPDATE prices SET price = 0", Expect: expect(t), Timeout: 2 * time.Second,
	}, nil)
	if o.Status != transport.StatusTimeout || o.Executed != transport.ExecNone {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	if scalar(t, "SELECT price FROM prices WHERE category = 'toys'") == "0" {
		t.Fatal("the statement after the timeout ran")
	}
}

// MySQL's SELECT SLEEP returns normally when killed, so the batch goes on:
// each later statement must be stopped too, and what ran reported.
func TestTimeoutWhenAStatementSurvivesTheKill(t *testing.T) {
	r := runner(t)
	defer run(t, r, transport.Request{SQL: "UPDATE prices SET price = 100 WHERE category = 'books'", Expect: expect(t)}, nil)
	start := time.Now()
	o, s := run(t, r, transport.Request{
		SQL:    strings.Repeat("SELECT SLEEP(20); ", 6) + "UPDATE prices SET price = 7 WHERE category = 'books'",
		Expect: expect(t), Timeout: 2 * time.Second,
	}, nil)
	if o.Status != transport.StatusTimeout || o.Certainty != transport.Completed {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("took %v: only the first statement was stopped", d)
	}
	want := transport.ExecNone
	if scalar(t, "SELECT price FROM prices WHERE category = 'books'") == "7" {
		want = transport.ExecAll
	} else if len(s.rows) > 0 && len(s.rows[0]) > 0 { // MariaDB sends the columns before the kill
		want = transport.ExecPartial
	}
	if o.Executed != want {
		t.Fatalf("executed is %s, want %s\n%s", o.Executed, want, o.Log)
	}
}

func TestCancelAfterSending(t *testing.T) {
	o, _ := run(t, runner(t), transport.Request{SQL: "SELECT SLEEP(20)", Expect: expect(t), ReadOnly: true, Timeout: 30 * time.Second},
		func(x transport.Run) { time.Sleep(2 * time.Second); x.Cancel() })
	if o.Status != transport.StatusFailed || o.Certainty != transport.MayHaveRun || o.FailureCode != transport.FailOutcomeUnknown {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	if !strings.Contains(o.Message, "after the SQL was sent") {
		t.Fatalf("message: %s", o.Message)
	}
}

func TestCancelBeforeContactIsStillUnknown(t *testing.T) {
	cmd := append([]any{"sh", "-c", `sleep 10; exec "$0" "$@"`}, command(t)...)
	o, _ := run(t, runnerWith(t, cmd), transport.Request{SQL: "SELECT 1", Expect: expect(t)},
		func(x transport.Run) { time.Sleep(500 * time.Millisecond); x.Cancel() })
	if o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "no contact was made") {
		t.Fatalf("%+v", o)
	}
}

func TestMissingCredentialsIsNotSent(t *testing.T) {
	if os.Getenv("SQLP_IT_COMMAND") != "" {
		t.Skip("the password lives in the container's environment")
	}
	cmd := append([]any{"env", "-u", "SQLP_IT_PASSWORD"}, command(t)...)
	o, _ := run(t, runnerWith(t, cmd), transport.Request{SQL: "SELECT 1", Expect: expect(t)}, nil)
	if o.Certainty != transport.NotSent || o.FailureCode != transport.FailTransport || !strings.Contains(o.Message, "password not set") {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
}

func TestServerErrorAbove3000IsAConfirmedSQLError(t *testing.T) {
	o, _ := run(t, runner(t), transport.Request{
		SQL:    "CREATE TEMPORARY TABLE chk (a INT CHECK (a > 0)); INSERT INTO chk VALUES (1); INSERT INTO chk VALUES (-1)",
		Expect: expect(t),
	}, nil)
	if o.Status != transport.StatusError || o.Certainty != transport.Completed || o.Executed != transport.ExecPartial || o.Error == nil || o.Error.Code < 3000 {
		t.Fatalf("%+v %+v\n%s", o, o.Error, o.Log)
	}
}

// pipe-php embeds the request and a credentials hook in the script it pipes
// to php: the route for a database host where nothing is installed.
func TestPipedWithHook(t *testing.T) {
	hook := filepath.Join(t.TempDir(), "hook.php")
	p, _ := json.Marshal(params())
	os.WriteFile(hook, []byte(`<?php
function sqlp_credentials(array $params): array
{
    $p = json_decode('`+string(p)+`', true);
    return ['host' => $p['host'], 'port' => $p['port'], 'user' => $p['user'], 'database' => $p['database'],
        'password' => getenv('SQLP_IT_PASSWORD')];
}
`), 0o600)
	cmd := append([]any{example(t, "pipe-php"), "--with", hook}, argv(t, "SQLP_IT_PIPE", []any{"php"})...)
	o, s := run(t, runnerWith(t, cmd), transport.Request{
		SQL: "SELECT id, label, note FROM samples ORDER BY id", Expect: expect(t), ReadOnly: true,
	}, nil)
	if o.Status != transport.StatusOK || !o.ReadOnly || len(s.rows) != 1 || s.rows[0][1][2].S != "\xff\x00\xfe" {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	// A failing plugin's exit status survives the pipe: a clean abort is still not_sent.
	o, _ = run(t, runnerWith(t, cmd), transport.Request{SQL: "SELECT 1", Expect: transport.Destination{Host: "elsewhere", Port: 1, User: "u", Schema: "s"}}, nil)
	if o.Certainty != transport.NotSent || o.FailureCode != transport.FailDestinationMismatch {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
}
