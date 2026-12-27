package execplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/transport"
)

func TestNewValidates(t *testing.T) {
	good := map[string]any{
		"command":        []any{"ssh", "host", "plugin"},
		"params":         map[string]any{"db": int64(3), "connection": "replica"},
		"grace_seconds":  int64(5),
		"max_concurrent": int64(2),
	}
	r, err := New("t", good)
	if err != nil {
		t.Fatal(err)
	}
	if r.(*Runner).TrustConnectFailure {
		t.Fatal("trusts connect failures by default")
	}
	if r.MaxConcurrent() != 2 || r.Grace() != 5*time.Second || r.Describe() != "exec ssh host plugin" {
		t.Fatalf("%+v", r)
	}
	if r, err := New("t", map[string]any{"command": []any{"p"}}); err != nil || r.MaxConcurrent() != 1 || r.Grace() != DefaultGrace {
		t.Fatalf("defaults: %+v %v", r, err)
	}
	bad := []map[string]any{
		{},
		{"command": []any{}},
		{"command": []any{"ok", ""}},
		{"command": []any{"ok", int64(1)}},
		{"command": "a string"},
		{"command": []any{"p"}, "params": "x"},
		{"command": []any{"p"}, "grace_seconds": int64(-1)},
		{"command": []any{"p"}, "max_concurrent": int64(0)},
		{"command": []any{"p"}, "connection": "dev"},
		{"command": []any{"p"}, "not_sent_on_connect_failure": "yes"},
	}
	for _, b := range bad {
		if _, err := New("t", b); err == nil {
			t.Errorf("accepted %v", b)
		}
	}
}

func TestBuildRequest(t *testing.T) {
	r, _ := New("replica-app", map[string]any{"command": []any{"p"}, "params": map[string]any{"db": int64(3)}})
	sql := "SELECT '\x00\u202e' -- \n"
	b, err := r.(*Runner).BuildRequest(transport.Request{
		SQL: sql, Timeout: 1500 * time.Millisecond, ReadOnly: true,
		Expect: transport.Destination{Host: "h", Port: 1, User: "u", Schema: "s"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got Request
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(sql))
	if got.Protocol != 1 || got.Target != "replica-app" || got.SQL != sql || got.SQLSHA256 != hex.EncodeToString(sum[:]) ||
		got.TimeoutSeconds != 2 || !got.ReadOnly || got.Expect.Host != "h" || got.Params["db"] != float64(3) {
		t.Fatalf("%+v", got)
	}
	if _, err := r.(*Runner).BuildRequest(transport.Request{SQL: "", Timeout: time.Second}); err == nil {
		t.Fatal("empty SQL accepted")
	}
	if _, err := r.(*Runner).BuildRequest(transport.Request{SQL: "SELECT '\xff'", Timeout: time.Second}); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

// TestMain doubles as setsid(1), which macOS doesn't have.
func TestMain(m *testing.M) {
	if os.Getenv("SQLP_TEST_SETSID") == "" {
		os.Exit(m.Run())
	}
	os.Unsetenv("SQLP_TEST_SETSID")
	path, err := exec.LookPath(os.Args[1])
	if err == nil {
		_, err = syscall.Setsid()
	}
	if err == nil {
		err = syscall.Exec(path, os.Args[1:], os.Environ())
	}
	fmt.Fprintln(os.Stderr, "setsid:", err)
	os.Exit(1)
}

// setsidFunc defines setsid for a test's sh script.
func setsidFunc(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return "setsid() { exec env SQLP_TEST_SETSID=1 '" + exe + "' \"$@\"; }\n"
}

type memSink struct{ rows [][]transport.Value }

func (m *memSink) ResultSet([]transport.Value) error { return nil }
func (m *memSink) Row(v []transport.Value) error     { m.rows = append(m.rows, v); return nil }
func (m *memSink) Affected(int64) error              { return nil }

// A plugin written in sh: it hands the request back as one cell, so the
// test sees exactly what arrived on stdin.
func TestStartDeliversRequestAndReadsProtocol(t *testing.T) {
	if _, err := exec.LookPath("base64"); err != nil {
		t.Skip("no base64")
	}
	script := `echo SQLP-HELLO >&2
req=$(base64 | tr -d '\n')
echo SQLP-SENDING >&2
printf '{"type":"result","columns":["req"]}\n{"type":"row","values":[{"b64":"%s"}]}\n{"type":"result_end","rows":1}\n' "$req"
echo 'SQLP-DONE {"statements":1,"executed":"all"}' >&2`
	r, err := New("t", map[string]any{"command": []any{"sh", "-c", script}, "params": map[string]any{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	x, err := r.Start(transport.Request{SQL: "SELECT 1", Timeout: 5 * time.Second}, sink)
	if err != nil {
		t.Fatal(err)
	}
	var o transport.Outcome
	select {
	case o = <-x.Done():
	case <-time.After(20 * time.Second):
		x.Kill()
		t.Fatal("never finished")
	}
	if o.Status != transport.StatusOK || o.Certainty != transport.Completed || len(sink.rows) != 1 {
		t.Fatalf("%+v\n%s", o, o.Log)
	}
	var got Request
	if err := json.Unmarshal([]byte(sink.rows[0][0].S), &got); err != nil || got.SQL != "SELECT 1" || got.Params["k"] != "v" {
		t.Fatalf("plugin got %q (%v)", sink.rows[0][0].S, err)
	}
}

func TestMissingCommandIsNotSent(t *testing.T) {
	r, _ := New("t", map[string]any{"command": []any{"/nonexistent/plugin"}})
	x, err := r.Start(transport.Request{SQL: "SELECT 1", Timeout: time.Second}, &memSink{})
	if err != nil {
		t.Fatal(err)
	}
	o := <-x.Done()
	if o.Certainty != transport.NotSent || o.FailureCode != transport.FailTransport {
		t.Fatalf("%+v", o)
	}
}

func TestPluginThatSaysNothingMayHaveRun(t *testing.T) {
	r, _ := New("t", map[string]any{"command": []any{"sh", "-c", "cat >/dev/null; exit 0"}})
	x, _ := r.Start(transport.Request{SQL: "SELECT 1", Timeout: time.Second}, &memSink{})
	o := <-x.Done()
	if o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "without a result") {
		t.Fatalf("%+v", o)
	}
}

// A child that holds stdout open after the plugin exits gets its pipes cut;
// the run is then not trusted, however well it reported and whatever its
// exit status.
func TestOutputHeldOpenIsNotTrusted(t *testing.T) {
	old := DrainTime
	DrainTime = 300 * time.Millisecond
	defer func() { DrainTime = old }()
	scripts := map[string]string{
		"done, exit 0": `cat >/dev/null
echo SQLP-HELLO >&2
echo SQLP-SENDING >&2
echo '{"type":"affected","rows":1}'
echo 'SQLP-DONE {"statements":1,"executed":"all"}' >&2
sleep 30 &
exit 0`,
		"abort, exit 4": setsidFunc(t) + `cat >/dev/null
echo SQLP-HELLO >&2
echo 'SQLP-ABORTED {"code":"transport_error","message":"x"}' >&2
setsid sleep 5 &
sleep 0.5 # let it leave the group
exit 4`,
	}
	for name, script := range scripts {
		r, _ := New("t", map[string]any{"command": []any{"sh", "-c", script}})
		x, _ := r.Start(transport.Request{SQL: "SELECT 1", Timeout: 5 * time.Second}, &memSink{})
		select {
		case o := <-x.Done():
			if o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "held open") {
				t.Errorf("%s: %+v", name, o)
			}
		case <-time.After(20 * time.Second):
			x.Kill()
			t.Fatalf("%s: never finished", name)
		}
	}
}

type slowSink struct{ memSink }

func (s *slowSink) Row(v []transport.Value) error {
	time.Sleep(time.Second)
	return s.memSink.Row(v)
}

// Storing rows slowly after the plugin exits is not "held open": only time
// spent waiting for data counts.
func TestSlowSinkIsNotHeldOpen(t *testing.T) {
	old := DrainTime
	DrainTime = 300 * time.Millisecond
	defer func() { DrainTime = old }()
	script := `cat >/dev/null
echo SQLP-HELLO >&2
echo SQLP-SENDING >&2
printf '{"type":"result","columns":["a"]}\n{"type":"row","values":["1"]}\n{"type":"row","values":["2"]}\n{"type":"result_end","rows":2}\n'
echo 'SQLP-DONE {"statements":1,"executed":"all"}' >&2`
	r, _ := New("t", map[string]any{"command": []any{"sh", "-c", script}})
	x, _ := r.Start(transport.Request{SQL: "SELECT 1", Timeout: 5 * time.Second}, &slowSink{})
	if o := <-x.Done(); o.Status != transport.StatusOK {
		t.Fatalf("%+v", o)
	}
}

// A plugin that never reads a large request, leaves a descendant holding
// its pipes and aborts: the deadline runs from its exit, not after a stalled
// stdin copy, so a descendant that lets go after one DrainTime but before
// two still makes the abort untrusted.
func TestUnreadStdinDoesNotDelayTheDeadline(t *testing.T) {
	old := DrainTime
	DrainTime = time.Second
	defer func() { DrainTime = old }()
	script := setsidFunc(t) + `echo SQLP-HELLO >&2
echo 'SQLP-ABORTED {"code":"transport_error","message":"x"}' >&2
exec 3<&0 # sh gives background jobs /dev/null as stdin, so keep the pipe on fd 3
setsid sleep 2 <&3 &
sleep 0.5 # let it leave the group
exit 4`
	r, _ := New("t", map[string]any{"command": []any{"sh", "-c", script}})
	x, _ := r.Start(transport.Request{SQL: "SELECT '" + strings.Repeat("x", 200<<10) + "'", Timeout: 5 * time.Second}, &memSink{})
	if o := <-x.Done(); o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "held open") {
		t.Fatalf("%+v", o)
	}
}

// Output trickling in after exit doesn't reset the drain deadline: it's the
// total waiting that counts.
func TestTricklingOutputIsHeldOpen(t *testing.T) {
	old := DrainTime
	DrainTime = 300 * time.Millisecond
	defer func() { DrainTime = old }()
	script := setsidFunc(t) + `cat >/dev/null
echo SQLP-HELLO >&2
echo 'SQLP-ABORTED {"code":"transport_error","message":"x"}' >&2
setsid sh -c 'for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18; do sleep 0.15; echo tick >&2; done' >/dev/null & # only stderr held
sleep 0.5 # let it leave the group
exit 4`
	r, _ := New("t", map[string]any{"command": []any{"sh", "-c", script}})
	x, _ := r.Start(transport.Request{SQL: "SELECT 1", Timeout: 5 * time.Second}, &memSink{})
	if o := <-x.Done(); o.Certainty != transport.MayHaveRun || !strings.Contains(o.Message, "held open") {
		t.Fatalf("%+v", o)
	}
}

func TestMissingCommandIsReportedBesideOtherErrors(t *testing.T) {
	_, err := New("t", map[string]any{"command_dir": "/x"})
	if err == nil || !strings.Contains(err.Error(), "command is required") || !strings.Contains(err.Error(), "command_dir") {
		t.Fatalf("got %v", err)
	}
}
