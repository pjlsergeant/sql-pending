package client

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/api"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// ---- A scriptable database ----

type fakeRunner struct{}
type fakeRun struct{ done chan transport.Outcome }

var behave func(transport.Request, transport.Sink) transport.Outcome

var here = transport.Destination{Host: "h", Port: 1, User: "u", Schema: "s"}

func (fakeRunner) MaxConcurrent() int             { return 1 }
func (fakeRunner) Grace() time.Duration           { return time.Minute }
func (fakeRunner) Describe() string               { return "fake" }
func (r *fakeRun) Done() <-chan transport.Outcome { return r.done }
func (r *fakeRun) Cancel()                        {}
func (r *fakeRun) Kill()                          {}
func (fakeRunner) Start(req transport.Request, sink transport.Sink) (transport.Run, error) {
	r := &fakeRun{done: make(chan transport.Outcome, 1)}
	r.done <- behave(req, sink)
	return r, nil
}

func init() {
	transport.Register("clientfake", func(string, map[string]any) (transport.Runner, error) { return fakeRunner{}, nil })
}

func rows(req transport.Request, sink transport.Sink) transport.Outcome {
	sink.ResultSet([]transport.Value{{S: "name"}, {S: "n"}})
	sink.Row([]transport.Value{{S: "gra\x1b[31mce"}, {S: "27"}})
	sink.Row([]transport.Value{{Null: true}, {S: "3"}})
	return transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll, Destination: &here, ReadOnly: req.ReadOnly}
}

func lost(transport.Request, transport.Sink) transport.Outcome {
	return transport.Outcome{Status: transport.StatusFailed, Certainty: transport.MayHaveRun, FailureCode: transport.FailOutcomeUnknown, Message: "contact was lost"}
}

func sqlFails(req transport.Request, _ transport.Sink) transport.Outcome {
	return transport.Outcome{Status: transport.StatusError, Certainty: transport.Completed, Executed: transport.ExecNone, Destination: &here,
		ReadOnly: req.ReadOnly, Error: &transport.SQLError{Code: 1146, Message: "Table 'nope' doesn't exist"}}
}

const cfgText = `
[targets.dev]
description = "Dev db"
color = "green"
confirm = "key"
read_only = false
transport = "clientfake"
[targets.dev.expect]
host = "h"
port = 1
user = "u"
schema = "s"
[targets.dev.clientfake]
`

// ---- Harness ----

type harness struct {
	t      *testing.T
	core   *ops.Core
	addr   string
	pin    string
	dir    string
	now    time.Time
	env    map[string]string
	onWait func() // what the approver does while the agent waits
}

func start(t *testing.T) *harness {
	home := t.TempDir()
	cfg, err := config.Parse([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Pairing = true
	st, _ := ops.OpenStore(home)
	reg, _ := agents.Open(home)
	core, errs := ops.Open(st, cfg, reg)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	cert, fp, err := api.LoadOrCreateCert(home)
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(core, reg, cert, fp, true, io.Discard)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Shutdown(); core.Close() })
	behave = rows
	return &harness{t: t, core: core, addr: l.Addr().String(), pin: fp, dir: filepath.Join(t.TempDir(), "agent"), now: time.Now(), env: map[string]string{}}
}

// run runs the client. Sleeping moves the clock and lets the approver act.
func (h *harness) run(args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = Main(append(args, "--agent", h.dir), Env{Stdin: strings.NewReader(""), Stdout: &o, Stderr: &e,
		Now:    func() time.Time { return h.now },
		Getenv: func(k string) string { return h.env[k] },
		Sleep: func(d time.Duration) {
			h.now = h.now.Add(d + time.Millisecond)
			if h.onWait != nil {
				h.onWait()
			}
			time.Sleep(2 * time.Millisecond)
		}})
	return code, o.String(), e.String()
}

// keyed gives the agent a key and a server the usual way: in its environment.
func (h *harness) keyed() {
	h.t.Helper()
	code, out, errs := h.run("keygen")
	name, value, ok := strings.Cut(strings.TrimSpace(out), "=")
	if code != ExitOK || !ok || name != EnvKey || !strings.Contains(errs, "saved nowhere") {
		h.t.Fatalf("keygen: %d %q %q", code, out, errs)
	}
	h.env[EnvKey], h.env[EnvServer], h.env[EnvPin] = value, h.addr, h.pin
}

// paired connects an agent and has the approver pair it.
func (h *harness) paired() {
	h.t.Helper()
	h.keyed()
	code, out, errs := h.run("connect", "--name", "tester")
	if code != ExitOK {
		h.t.Fatalf("connect: %d %s", code, errs)
	}
	if err := h.core.PairAgent(strings.TrimSpace(out), fmt.Sprintf("tester%d", len(h.core.Snapshot().Agents)), []string{"dev"}, "dev"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) items() []ops.Item { return h.core.Snapshot().Items }

func (h *harness) pending() []string {
	names, _ := filepath.Glob(filepath.Join(h.dir, "requests", "*.json"))
	return names
}

// approveAll is an approver who approves whatever is waiting.
func (h *harness) approveAll() {
	for _, it := range h.items() {
		if it.St.State == ops.AwaitingDecision {
			h.core.Approve(it.Op.Token, ops.Respond)
		}
	}
}

// ---- Tests ----

func TestIdentityComesFromTheEnvironment(t *testing.T) {
	h := start(t)
	h.keyed()
	if _, err := os.Stat(h.dir); err == nil {
		t.Fatal("keygen wrote something to disk")
	}
	code, out, errs := h.run("connect", "--name", "tester")
	fp := strings.TrimSpace(out)
	if code != ExitOK || !strings.HasPrefix(fp, "sha256//") || !strings.Contains(errs, "Give the fingerprint above to the approver") ||
		!strings.Contains(errs, "Key from     $"+EnvKey) {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if p := h.core.Snapshot().Pairing; len(p) != 1 || p[0].Fingerprint != fp || p[0].NameHint != "tester" {
		t.Fatalf("%+v", p)
	}
	if code, _, errs := h.run("targets"); code != ExitError || !strings.Contains(errs, "not_paired") {
		t.Fatalf("unpaired targets: %d %q", code, errs)
	}
	h.core.PairAgent(fp, "tester", []string{"dev"}, "dev")
	if code, out, _ := h.run("targets"); code != ExitOK || out != "dev\tDev db  (default)\n" {
		t.Fatalf("%d %q", code, out)
	}
	// The same key is the same agent, run after run, with no certificate kept.
	if code, _, errs := h.run("connect"); code != ExitOK || !strings.Contains(errs, "Already paired") {
		t.Fatalf("%d %q", code, errs)
	}
	code, out, _ = h.run("whoami")
	if code != ExitOK || !strings.Contains(out, "Fingerprint  "+fp) || !strings.Contains(out, "$"+EnvServer) || strings.Contains(out, h.env[EnvKey]) {
		t.Fatalf("%d %q", code, out)
	}
	if names, _ := filepath.Glob(filepath.Join(h.dir, "agent.*")); len(names) != 0 {
		t.Fatalf("identity on disk: %v", names)
	}
	// PEM, as openssl writes it, is a key too.
	der, _ := base64.StdEncoding.DecodeString(h.env[EnvKey])
	h.env[EnvKey] = strings.ReplaceAll(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "\n", `\n`)
	if code, out, errs := h.run("whoami"); code != ExitOK || !strings.Contains(out, fp) {
		t.Fatalf("PEM key: %d %q %q", code, out, errs)
	}
}

func TestFilesWorkWhenTheEnvironmentHasNothing(t *testing.T) {
	h := start(t)
	if code, _, errs := h.run("connect", h.addr, h.pin); code != ExitError || !strings.Contains(errs, "sql-pending keygen") {
		t.Fatalf("connect made up a key: %d %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "server.json")); err == nil {
		t.Fatal("something was written before there was a key")
	}
	code, out, errs := h.run("keygen", "--file")
	key := filepath.Join(h.dir, "agent.key")
	if code != ExitOK || out != "" || !strings.Contains(errs, key) || !strings.Contains(errs, "better kept in the environment") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if info, err := os.Stat(key); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	if code, _, errs := h.run("keygen", "--file"); code != ExitError || !strings.Contains(errs, "not replaced") {
		t.Fatalf("keygen replaced a key: %d %q", code, errs)
	}
	code, out, errs = h.run("connect", h.addr, h.pin)
	if code != ExitOK || !strings.Contains(errs, "Key from     "+key) {
		t.Fatalf("%d %q", code, errs)
	}
	h.core.PairAgent(strings.TrimSpace(out), "tester", []string{"dev"}, "dev")
	if code, out, _ := h.run("targets"); code != ExitOK || !strings.HasPrefix(out, "dev\t") {
		t.Fatalf("%d %q", code, out)
	}
}

func TestAWrongServerKeyIsRefusedBeforeAnythingIsSent(t *testing.T) {
	h := start(t)
	h.paired()
	h.env[EnvPin] = "sha256//" + strings.Repeat("A", 43) + "="
	code, _, errs := h.run("ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s")
	if code != ExitError || !strings.Contains(errs, "not the server you were given") || len(h.items()) != 0 {
		t.Fatalf("%d %q, %d requests", code, errs, len(h.items()))
	}
}

func TestAskWaitsAndPrintsTheResult(t *testing.T) {
	h := start(t)
	h.paired()
	h.onWait = h.approveAll
	code, out, errs := h.run("ask", "--why", "count them", "-e", "SELECT name, n FROM t")
	if code != ExitOK {
		t.Fatalf("%d %q", code, errs)
	}
	var d resultData
	if err := json.Unmarshal([]byte(out), &d); err != nil || !d.Shared || d.Status != "ok" || len(d.Results) != 1 || len(d.Results[0].Rows) != 2 {
		t.Fatalf("%v %s", err, out)
	}
	if strings.Contains(out, "\x1b") {
		t.Fatal("a raw escape reached stdout")
	}
	if len(h.pending()) != 0 || len(h.items()) != 1 {
		t.Fatalf("left behind: %v, %d requests", h.pending(), len(h.items()))
	}
	if it := h.items()[0]; it.Op.Why != "count them" || it.Op.SQL != "SELECT name, n FROM t" || it.Op.Target != "dev" {
		t.Fatalf("%+v", it.Op)
	}
}

func TestTablesAreEscaped(t *testing.T) {
	h := start(t)
	h.paired()
	h.onWait = h.approveAll
	code, out, _ := h.run("ask", "--why", "w", "-e", "SELECT 1", "--table")
	want := "name         n\n-----------  --\ngra^[[31mce  27\nNULL         3\n(2 rows)\n"
	if code != ExitOK || out != want {
		t.Fatalf("%d %q, want %q", code, out, want)
	}
}

func TestAskingAgainNeverDuplicates(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s"}
	for i := 0; i < 3; i++ {
		if code, out, errs := h.run(args...); code != ExitWaiting || out != "" || !strings.Contains(errs, "Still waiting") {
			t.Fatalf("round %d: %d %q %q", i, code, out, errs)
		}
	}
	if len(h.items()) != 1 || len(h.pending()) != 1 {
		t.Fatalf("%d requests, %d saved", len(h.items()), len(h.pending()))
	}
	tok := h.items()[0].Op.Token
	// `result` carries on with the same one.
	if code, _, _ := h.run("result", tok, "--wait", "0s"); code != ExitWaiting {
		t.Fatal(code)
	}
	if err := h.core.Reject(tok, "not today"); err != nil {
		t.Fatal(err)
	}
	code, _, errs := h.run(args...)
	if code != ExitNotRun || !strings.Contains(errs, "The approver rejected it.") || !strings.Contains(errs, "not today") {
		t.Fatalf("%d %q", code, errs)
	}
	// It is over, so asking the same thing now is a new request.
	if code, _, _ := h.run(args...); code != ExitWaiting || len(h.items()) != 2 {
		t.Fatalf("%d, %d requests", code, len(h.items()))
	}
}

func TestMayHaveRunIsNotSentAgainUnlessAskedTo(t *testing.T) {
	h := start(t)
	h.paired()
	behave = lost
	h.onWait = h.approveAll
	args := []string{"ask", "--why", "w", "-e", "UPDATE t SET a = 1 WHERE id = 2"}
	code, out, errs := h.run(args...)
	if code != ExitMayHave || out != "" || !strings.Contains(errs, "MAY HAVE RUN") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if code, _, errs := h.run(args...); code != ExitMayHave || !strings.Contains(errs, "It was not sent again") || len(h.items()) != 1 {
		t.Fatalf("%d %q, %d requests", code, errs, len(h.items()))
	}
	behave = rows
	if code, _, errs := h.run(append(args, "--again")...); code != ExitOK || len(h.items()) != 2 {
		t.Fatalf("%d %q, %d requests", code, errs, len(h.items()))
	}
	if len(h.pending()) != 0 {
		t.Fatalf("left behind: %v", h.pending())
	}
}

func TestASQLErrorIsPrintedAndExitsThree(t *testing.T) {
	h := start(t)
	h.paired()
	behave = sqlFails
	h.onWait = h.approveAll
	code, out, errs := h.run("ask", "--why", "w", "-e", "SELECT * FROM nope")
	if code != ExitSQLError || !strings.Contains(out, `"status": "error"`) || !strings.Contains(errs, "error 1146") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
}

func TestARequestTheServerNeverGotIsSentOnceLater(t *testing.T) {
	h := start(t)
	h.paired()
	// A port nothing listens on: the approver's terminal is closed.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	h.env[EnvServer] = dead
	args := []string{"ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s"}
	code, _, errs := h.run(args...)
	if code != ExitWaiting || !strings.Contains(errs, "will not be sent twice") || len(h.pending()) != 1 {
		t.Fatalf("%d %q %v", code, errs, h.pending())
	}
	// It opens again at the same address (a record is per server address).
	h.forward(t, dead)
	h.run(args...)
	h.run(args...)
	if len(h.items()) != 1 || len(h.pending()) != 1 {
		t.Fatalf("%d requests, %d records", len(h.items()), len(h.pending()))
	}
	// A refusal after a send that got no answer doesn't retire the key:
	// the first send may have got through, whatever this answer says.
	l, _ = net.Listen("tcp", "127.0.0.1:0")
	dead = l.Addr().String()
	l.Close()
	h.env[EnvServer] = dead
	args = []string{"ask", "--why", "w", "-e", "SELECT 2", "--target", "nope", "--wait", "0s"}
	h.run(args...)
	h.forward(t, dead)
	if code, _, errs := h.run(args...); code != ExitError || len(h.pending()) != 2 {
		t.Fatalf("%d %q %v", code, errs, h.pending())
	}
}

// forward makes addr reach the server, as if it had opened there.
func (h *harness) forward(t *testing.T, addr string) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", h.addr)
			if err != nil {
				in.Close()
				continue
			}
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
}

func TestUsageMistakes(t *testing.T) {
	h := start(t)
	if code, _, errs := h.run("ask", "--why", "w", "-e", "SELECT 1"); code != ExitError || !strings.Contains(errs, "sql-pending keygen") {
		t.Fatalf("%d %q", code, errs)
	}
	h.paired()
	if code, _, errs := h.run("ask", "-e", "SELECT 1"); code != ExitError || !strings.Contains(errs, "say why") {
		t.Fatalf("%d %q", code, errs)
	}
	if code, _, errs := h.run("ask", "--why", "w"); code != ExitError || !strings.Contains(errs, "empty") {
		t.Fatalf("%d %q", code, errs)
	}
	if code, _, errs := h.run("ask", "--why", "w", "-e", "SELECT 1", "--target", "nope", "--wait", "0s"); code != ExitError || len(h.pending()) != 0 {
		t.Fatalf("a refused request was kept: %d %q %v", code, errs, h.pending())
	}
}

func TestARecordThatCannotBeTrustedStopsTheAsk(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "UPDATE t SET a = 1 WHERE id = 2", "--wait", "0s"}
	h.run(args...)
	rec := h.pending()[0]
	os.WriteFile(rec, []byte("{not json"), 0o600)
	if code, _, errs := h.run(args...); code != ExitError || !strings.Contains(errs, "can't be used") || len(h.items()) != 1 {
		t.Fatalf("%d %q, %d requests", code, errs, len(h.items()))
	}
}

func TestTwoRunsOfOneAskDoNotBothSend(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s"}
	h.run(args...)
	rec := h.pending()[0]
	// Another run is at work on this request: it holds the lock, and for the
	// worst case its record is not there yet.
	held, err := os.OpenFile(strings.TrimSuffix(rec, ".json")+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	os.Remove(rec)
	if code, _, errs := h.run(args...); code != ExitWaiting || !strings.Contains(errs, "Another run") || len(h.items()) != 1 {
		t.Fatalf("%d %q, %d requests", code, errs, len(h.items()))
	}
}

func TestAMayHaveRunMarkSurvivesA404AndAFailedAgain(t *testing.T) {
	h := start(t)
	h.paired()
	behave = lost
	h.onWait = h.approveAll
	args := []string{"ask", "--why", "w", "-e", "UPDATE t SET a = 1 WHERE id = 2"}
	if code, _, _ := h.run(args...); code != ExitMayHave {
		t.Fatal(code)
	}
	tok := h.items()[0].Op.Token
	// `result` on it says so, and the mark stays.
	if code, _, _ := h.run("result", tok); code != ExitMayHave || len(h.pending()) != 1 {
		t.Fatalf("%d %v", code, h.pending())
	}
	// Unpaired and paired again, the server no longer admits to the request.
	fp := h.items()[0].Op.Fingerprint
	h.core.Unpair(fp, false)
	if code, _, _ := h.run(append(args, "--again")...); code != ExitError {
		t.Fatalf("an unpaired --again: %d", code)
	}
	if code, _, errs := h.run(args...); code != ExitMayHave || !strings.Contains(errs, "It was not sent again") {
		t.Fatalf("a refused --again cleared the mark: %d %q", code, errs)
	}
	h.core.PairAgent(fp, "tester", []string{"dev"}, "dev")
	if code, _, errs := h.run(args...); code != ExitMayHave || len(h.items()) != 1 {
		t.Fatalf("after re-pairing: %d %q, %d requests", code, errs, len(h.items()))
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	plain := 0
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { plain++ }))
	defer elsewhere.Close()
	redirecting := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirecting.Close()
	h := start(t)
	h.keyed()
	h.env[EnvServer] = strings.TrimPrefix(redirecting.URL, "https://")
	h.env[EnvPin] = agents.Fingerprint(redirecting.Certificate())
	code, _, errs := h.run("ask", "--why", "w", "-e", "SELECT 'secret'", "--wait", "0s")
	if plain != 0 || code != ExitError || !strings.Contains(errs, "not a sql-pending reply") {
		t.Fatalf("followed %d redirects: %d %q", plain, code, errs)
	}
}

func TestOnlyATokenIsAToken(t *testing.T) {
	h := start(t)
	h.paired()
	for _, bad := range []string{"../../etc/passwd", "\x1b[2Jabc", "ABCDEF0123456789abcdef0123456789"} {
		if code, _, errs := h.run("result", bad); code != ExitError || !strings.Contains(errs, "not a request token") {
			t.Fatalf("%q: %d %q", bad, code, errs)
		}
	}
}

func TestAnotherAgentsSameAskIsAnotherRequest(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s"}
	h.run(args...)
	first := h.env[EnvKey]
	// A second agent, sharing the directory: its ask is its own, with its
	// own idempotency key, and the first agent's record is untouched.
	h.paired()
	if h.env[EnvKey] == first {
		t.Fatal("the same key twice")
	}
	if code, _, errs := h.run(args...); code != ExitWaiting || len(h.items()) != 2 || len(h.pending()) != 2 {
		t.Fatalf("%d %q, %d requests, %d records", code, errs, len(h.items()), len(h.pending()))
	}
	h.env[EnvKey] = first
	if h.run(args...); len(h.items()) != 2 {
		t.Fatalf("the first agent sent it again: %d requests", len(h.items()))
	}
}

func TestWithdrawClearsItsRecord(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s"}
	h.run(args...)
	tok := h.items()[0].Op.Token
	if code, _, errs := h.run("withdraw", tok); code != ExitOK || len(h.pending()) != 0 {
		t.Fatalf("%d %q %v", code, errs, h.pending())
	}
	if h.run(args...); len(h.items()) != 2 {
		t.Fatal("asking again after withdrawing was not a new request")
	}
}

func TestASavedTokenMustBeAToken(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "SELECT 1", "--wait", "0s"}
	h.run(args...)
	rec := h.pending()[0]
	data, _ := os.ReadFile(rec)
	tok := h.items()[0].Op.Token
	os.WriteFile(rec, bytes.Replace(data, []byte(tok), []byte(`../targets\u001b[2J`), 1), 0o600)
	code, _, errs := h.run(args...)
	if code != ExitError || !strings.Contains(errs, "can't be used") || strings.Contains(errs, "\x1b") {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestCells(t *testing.T) {
	for in, want := range map[string]string{`null`: "NULL", `"a\tb"`: "a^Ib", `{"b64":"YWJj"}`: "b64:YWJj"} {
		if got := cell(json.RawMessage(in)); got != want {
			t.Errorf("cell(%s) = %q, want %q", in, got, want)
		}
	}
	if got := cell(json.RawMessage(`{"b64":"YWJj\r\n"}`)); strings.ContainsAny(got, "\r\n") {
		t.Errorf("a line break got through: %q", got)
	}
}

func TestARequestTheServerDisownsIsNotForgotten(t *testing.T) {
	h := start(t)
	h.paired()
	args := []string{"ask", "--why", "w", "-e", "UPDATE t SET a = 1 WHERE id = 2", "--wait", "0s"}
	h.run(args...)
	tok, fp := h.items()[0].Op.Token, h.items()[0].Op.Fingerprint
	// Another agent sharing the directory can't touch it.
	mine := h.env[EnvKey]
	h.paired()
	if code, _, _ := h.run("result", tok, "--wait", "0s"); code != ExitError || len(h.pending()) != 1 {
		t.Fatalf("another agent's result: %d, %d records", code, len(h.pending()))
	}
	h.env[EnvKey] = mine
	// Paired afresh, the server disowns the request. Its outcome is unknown.
	h.core.Unpair(fp, false)
	h.core.PairAgent(fp, "again", []string{"dev"}, "dev")
	if code, _, errs := h.run(args...); code != ExitMayHave || !strings.Contains(errs, "NOT KNOWN") {
		t.Fatalf("%d %q", code, errs)
	}
	if code, _, errs := h.run(args...); code != ExitMayHave || !strings.Contains(errs, "It was not sent again") || len(h.items()) != 1 {
		t.Fatalf("%d %q, %d requests", code, errs, len(h.items()))
	}
}

func TestOneHugeValueDoesNotPadEveryRow(t *testing.T) {
	big := strings.Repeat("x", 500)
	var d resultData
	json.Unmarshal([]byte(`{"results":[{"columns":["a","b"],"rows":[["`+big+`","1"],["y","2"]]}]}`), &d)
	var b bytes.Buffer
	tables(&b, &d)
	if lines := strings.Split(b.String(), "\n"); len(lines[3]) > 90 {
		t.Fatalf("a short row was padded to %d", len(lines[3]))
	}
}

func TestANegativeTimeoutIsRefused(t *testing.T) {
	h := start(t)
	h.paired()
	if code, _, errs := h.run("ask", "--why", "w", "-e", "SELECT 1", "--timeout", "-5", "--wait", "0s"); code != ExitError || !strings.Contains(errs, "--timeout") || len(h.items()) != 0 {
		t.Fatalf("%d %q", code, errs)
	}
}
