package ops

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/escape"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// ---- A scriptable transport ----

var behave atomic.Value // func(transport.Request, transport.Sink, *fakeRun)

type fakeRunner struct {
	grace time.Duration
	max   int
}

func (f *fakeRunner) MaxConcurrent() int   { return f.max }
func (f *fakeRunner) Grace() time.Duration { return f.grace }
func (f *fakeRunner) Describe() string     { return "fake" }

func (f *fakeRunner) Start(req transport.Request, sink transport.Sink) (transport.Run, error) {
	r := &fakeRun{done: make(chan transport.Outcome, 1), cancelled: make(chan struct{})}
	fn := behave.Load().(func(transport.Request, transport.Sink, *fakeRun))
	go fn(req, sink, r)
	return r, nil
}

type fakeRun struct {
	done       chan transport.Outcome
	cancelOnce sync.Once
	cancelled  chan struct{}
	killed     atomic.Bool
}

func (r *fakeRun) Done() <-chan transport.Outcome { return r.done }
func (r *fakeRun) Cancel()                        { r.cancelOnce.Do(func() { close(r.cancelled) }) }
func (r *fakeRun) Kill()                          { r.killed.Store(true) }

func init() {
	transport.Register("fake", func(target string, table map[string]any) (transport.Runner, error) {
		f := &fakeRunner{max: 1}
		if g, ok := table["grace"].(int64); ok {
			f.grace = time.Duration(g) * time.Second
		}
		if m, ok := table["max"].(int64); ok {
			f.max = int(m)
		}
		return f, nil
	})
	behave.Store(okRun)
}

var here = transport.Destination{Host: "h", Port: 1, User: "u", Schema: "s"}

func okWith(rows [][]transport.Value) func(transport.Request, transport.Sink, *fakeRun) {
	return func(req transport.Request, sink transport.Sink, r *fakeRun) {
		sink.ResultSet([]transport.Value{{S: "a"}, {S: "b"}})
		for _, row := range rows {
			sink.Row(row)
		}
		r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll,
			Destination: &here, ReadOnly: req.ReadOnly, Duration: 5 * time.Millisecond}
	}
}

var okRun = okWith([][]transport.Value{{{S: "1"}, {Null: true}}, {{S: "\xff"}, {S: "x"}}})

const testConfig = `
queue_expiry = "1h"
refetch_window = "1h"
[targets.dev]
description = "Dev"
color = "green"
confirm = "key"
read_only = false
max_timeout = 60
transport = "fake"
[targets.dev.expect]
host = "h"
port = 1
user = "u"
schema = "s"
[targets.dev.fake]
grace = 0
[targets.ro]
description = "Replica"
color = "red"
confirm = "word:replica"
read_only = true
transport = "fake"
[targets.ro.expect]
host = "h"
port = 1
user = "u"
schema = "s"
[targets.ro.fake]
grace = 0
`

type env struct {
	t     *testing.T
	home  string
	core  *Core
	reg   *agents.Registry
	clock *fakeClock
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, home: t.TempDir(), clock: &fakeClock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}}
	e.open(testConfig)
	if err := e.core.PairAgent("fpA", "alpha", []string{"dev", "ro"}, "dev"); err != nil {
		t.Fatal(err)
	}
	if err := e.core.PairAgent("fpB", "beta", []string{"dev"}, "dev"); err != nil {
		t.Fatal(err)
	}
	behave.Store(okRun)
	return e
}

func (e *env) open(cfgText string) {
	e.t.Helper()
	if e.core != nil {
		e.core.Close()
	}
	cfg, err := config.Parse([]byte(cfgText))
	if err != nil {
		e.t.Fatal(err)
	}
	st, err := OpenStore(e.home)
	if err != nil {
		e.t.Fatal(err)
	}
	e.reg, err = agents.Open(e.home)
	if err != nil {
		e.t.Fatal(err)
	}
	var errs []error
	e.core, errs = openWithClock(st, cfg, e.reg, e.clock.now)
	if len(errs) > 0 {
		e.t.Fatal(errs)
	}
	e.t.Cleanup(e.core.Close)
}

func openWithClock(st *Store, cfg *config.Config, reg *agents.Registry, now func() time.Time) (*Core, []error) {
	saved := defaultNow
	defaultNow = now
	defer func() { defaultNow = saved }()
	return Open(st, cfg, reg)
}

func body(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	return b
}

func (e *env) submit(fp string, m map[string]any) Response {
	return e.core.Submit(fp, body(m), "")
}

func (e *env) queue(fp, target, sql string) string {
	e.t.Helper()
	m := map[string]any{"why": "test", "sql": sql}
	if target != "" {
		m["target"] = target
	}
	r := e.submit(fp, m)
	if r.Status != 201 {
		e.t.Fatalf("submit: %d %+v %+v", r.Status, r.Envelope, r.Envelope.Error)
	}
	return r.Envelope.Token
}

// wait polls until the operation leaves the running states.
func (e *env) wait(token string) State {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		e.core.mu.Lock()
		st := e.core.ops[token].St
		e.core.mu.Unlock()
		if st.State != AwaitingDispatch && st.State != Running {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatal("operation never finished")
	return State{}
}

type data struct {
	Shared    bool   `json:"shared"`
	Status    string `json:"status"`
	Executed  string `json:"executed"`
	Truncated bool   `json:"truncated"`
	Omitted   int    `json:"results_omitted"`
	Results   []struct {
		Columns  []json.RawMessage   `json:"columns"`
		Rows     [][]json.RawMessage `json:"rows"`
		RowCount *int64              `json:"row_count"`
		Affected *int64              `json:"affected_rows"`
	} `json:"results"`
	RowCounts []any           `json:"row_counts"`
	Error     json.RawMessage `json:"error"`
}

func decode(t *testing.T, raw json.RawMessage) data {
	t.Helper()
	var d data
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return d
}

// ---- Tests ----

func TestFullRunAndDelivery(t *testing.T) {
	e := newEnv(t)
	tok := e.queue("fpA", "", "SELECT a, b FROM t")
	if r := e.core.Get("fpA", tok); r.Envelope.Type != "queued" || r.Envelope.Reason != "awaiting_decision" || r.Envelope.Target != "dev" {
		t.Fatalf("%+v", r.Envelope)
	}
	if err := e.core.Approve(tok, Respond); err != nil {
		t.Fatal(err)
	}
	if st := e.wait(tok); st.State != Done || !*st.Shared {
		t.Fatalf("%+v", st)
	}
	r := e.core.Get("fpA", tok)
	d := decode(t, r.Envelope.Data)
	if r.Envelope.Type != "approved" || !d.Shared || d.Status != "ok" || len(d.Results) != 1 || *d.Results[0].RowCount != 2 {
		t.Fatalf("%+v %s", r.Envelope, r.Envelope.Data)
	}
	if string(d.Results[0].Rows[0][1]) != "null" || string(d.Results[0].Rows[1][0]) != `{"b64":"/w=="}` {
		t.Fatalf("values: %s", r.Envelope.Data)
	}
	// first_delivered_at is on disk.
	var st State
	readJSON(filepath.Join(e.home, "operations", tok, "state.json"), &st)
	if st.FirstDeliveredAt == nil {
		t.Fatal("first delivery not recorded")
	}
	// Refetch inside the window: same data; outside: consumed.
	e.clock.add(30 * time.Minute)
	if r := e.core.Get("fpA", tok); r.Envelope.Data == nil {
		t.Fatal("refetch failed")
	}
	e.clock.add(31 * time.Minute)
	if r := e.core.Get("fpA", tok); r.Envelope.Data != nil || !r.Envelope.Consumed {
		t.Fatalf("not consumed: %+v", r.Envelope)
	}
	// Output files exist and are escaped.
	txt, err := os.ReadFile(filepath.Join(e.home, "out", tok+".txt"))
	if err != nil || !strings.Contains(string(txt), `\xff`) || !strings.Contains(string(txt), "| a ") {
		t.Fatalf("%v\n%s", err, txt)
	}
}

func TestOwnershipAndPairing(t *testing.T) {
	e := newEnv(t)
	tok := e.queue("fpA", "dev", "SELECT 1")
	if r := e.core.Get("fpB", tok); r.Status != 404 {
		t.Fatalf("other agent saw it: %d", r.Status)
	}
	if r := e.core.Get("fpZ", tok); r.Status != 403 || r.Envelope.Error.Code != "not_paired" || !strings.Contains(r.Envelope.Guidance, "fpZ") {
		t.Fatalf("unpaired: %+v", r)
	}
	if r := e.core.Withdraw("fpB", tok); r.Status != 404 {
		t.Fatalf("other agent withdrew: %d", r.Status)
	}
	// Re-pairing makes earlier operations invisible, and unpairing revoked them.
	e.core.Unpair("fpA", false)
	e.core.PairAgent("fpA", "alpha", []string{"dev"}, "dev")
	if r := e.core.Get("fpA", tok); r.Status != 404 {
		t.Fatalf("old pairing's operation visible: %d", r.Status)
	}
	if e.core.ops[tok].St.State != Rejected || e.core.ops[tok].St.Code != AccessRevoked {
		t.Fatalf("%+v", e.core.ops[tok].St)
	}
	if r := e.core.Targets("fpB"); r.Status != 200 || len(*r.Envelope.Targets) != 1 || (*r.Envelope.Targets)[0].Name != "dev" {
		t.Fatalf("%+v", r.Envelope)
	}
}

func TestPairingRequests(t *testing.T) {
	e := newEnv(t)
	if r := e.core.Pair("fpN", []byte(`{"name_hint":"new"}`), "1.2.3.4:5"); r.Status != 202 || r.Envelope.Fingerprint != "fpN" {
		t.Fatalf("%+v", r)
	}
	if a := e.core.TakeAlerts(); len(a) != 1 || a[0].Kind != "pairing" {
		t.Fatalf("%+v", a)
	}
	e.core.Pair("fpN", []byte(`{"name_hint":"new"}`), "1.2.3.4:5")
	if a := e.core.TakeAlerts(); len(a) != 0 {
		t.Fatalf("repeat rang: %+v", a)
	}
	e.core.Dismiss("fpN")
	if r := e.core.Pair("fpN", []byte(`{}`), ""); r.Status != 403 {
		t.Fatalf("dismissed could pair: %+v", r)
	}
	if r := e.core.Targets("fpN"); r.Envelope.Error.Code != "blocked" {
		t.Fatalf("%+v", r)
	}
}

func TestReadOnlyRefusal(t *testing.T) {
	e := newEnv(t)
	for _, sql := range []string{"UPDATE x SET a=1", "DROP TABLE x", "SELECT 1 INTO OUTFILE '/tmp/x'", "SELECT 'oops", "START TRANSACTION"} {
		r := e.submit("fpA", map[string]any{"target": "ro", "why": "w", "sql": sql})
		if r.Status != 400 || r.Envelope.Error.Code != "read_only_target" || !strings.Contains(r.Envelope.Error.Message, "advisory") {
			t.Errorf("%q: %+v", sql, r.Envelope)
		}
		if r := e.submit("fpA", map[string]any{"target": "dev", "why": "w", "sql": sql}); r.Status != 201 {
			t.Errorf("%q on writable: %+v", sql, r.Envelope)
		}
	}
	if r := e.submit("fpA", map[string]any{"target": "ro", "why": "w", "sql": "SELECT 1; SELECT 2"}); r.Status != 201 {
		t.Errorf("multiple statements refused: %+v", r.Envelope)
	}
}

func TestSubmitRules(t *testing.T) {
	e := newEnv(t)
	if r := e.submit("fpB", map[string]any{"target": "ro", "why": "w", "sql": "SELECT 1"}); r.Envelope.Error.Code != "target_not_allowed" {
		t.Fatalf("%+v", r.Envelope)
	}
	if r := e.submit("fpA", map[string]any{"target": "dev", "why": "w", "sql": "SELECT 1", "timeout": 61}); r.Status != 400 {
		t.Fatalf("over max_timeout: %+v", r.Envelope)
	}
	// Locking in: target and timeout resolved at submission.
	r := e.submit("fpA", map[string]any{"why": "w", "sql": "SELECT 1"})
	if r.Envelope.Target != "dev" || r.Envelope.Timeout != 10 || r.Envelope.ExpiresAt == nil {
		t.Fatalf("%+v", r.Envelope)
	}
	e.core.SetTargets("fpA", []string{"dev", "ro"}, "ro")
	if op := e.core.ops[r.Envelope.Token]; op.Target != "dev" || op.St.State != AwaitingDecision {
		t.Fatalf("default change moved it: %+v", op)
	}
	// Idempotency.
	b := body(map[string]any{"why": "w", "sql": "SELECT 2"})
	r1 := e.core.Submit("fpA", b, "k1")
	r2 := e.core.Submit("fpA", b, "k1")
	if r1.Status != 201 || r2.Status != 200 || r1.Envelope.Token != r2.Envelope.Token {
		t.Fatalf("%+v %+v", r1, r2)
	}
	if r := e.core.Submit("fpA", body(map[string]any{"why": "w", "sql": "SELECT 3"}), "k1"); r.Status != 409 {
		t.Fatalf("%+v", r)
	}
	if r := e.core.Submit("fpB", b, "k1"); r.Status != 201 {
		t.Fatalf("another agent's key collided: %+v", r)
	}
	e.core.Approve(r1.Envelope.Token, Respond)
	e.wait(r1.Envelope.Token)
	if r := e.core.Submit("fpA", b, "k1"); r.Status != 200 || r.Envelope.Type != "approved" || r.Envelope.Data != nil {
		t.Fatalf("idempotent repeat returned data: %+v", r.Envelope)
	}
	if e.core.ops[r1.Envelope.Token].St.FirstDeliveredAt != nil {
		t.Fatal("idempotent repeat counted as delivery")
	}
}

func TestWithdrawAndExpiry(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	if r := e.core.Withdraw("fpA", a); r.Envelope.Type != "rejected" || r.Envelope.Error.Code != Withdrawn {
		t.Fatalf("%+v", r.Envelope)
	}
	if err := e.core.Approve(a, Respond); !isStale(err) {
		t.Fatalf("approved a withdrawn request: %v", err)
	}
	b := e.queue("fpA", "dev", "SELECT 1")
	e.clock.add(61 * time.Minute)
	if r := e.core.Get("fpA", b); r.Envelope.Type != "timed_out" {
		t.Fatalf("%+v", r.Envelope)
	}
	if err := e.core.Approve(b, Respond); !isStale(err) {
		t.Fatalf("approved an expired request: %v", err)
	}
	c := e.queue("fpA", "dev", "SELECT 1")
	behave.Store(func(req transport.Request, s transport.Sink, r *fakeRun) {
		<-r.cancelled
		r.done <- transport.Outcome{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailCancelled}
	})
	e.core.Approve(c, Respond)
	if r := e.core.Withdraw("fpA", c); r.Status != 409 || r.Envelope.Error.Code != "not_withdrawable" || r.Envelope.Data != nil {
		t.Fatalf("%+v", r)
	}
	e.core.Cancel(c)
	if st := e.wait(c); st.State != Failed || st.Run.Certainty != transport.NotSent {
		t.Fatalf("%+v", st)
	}
}

func isStale(err error) bool {
	var s *ErrStale
	return errors.As(err, &s)
}

func TestRacesHaveOneWinner(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 50; i++ {
		tok := e.queue("fpA", "dev", "SELECT 1")
		var wg sync.WaitGroup
		var approved, withdrawn atomic.Bool
		wg.Add(3)
		go func() { defer wg.Done(); approved.Store(e.core.Approve(tok, Respond) == nil) }()
		go func() { defer wg.Done(); withdrawn.Store(e.core.Withdraw("fpA", tok).Status == 200) }()
		go func() { defer wg.Done(); e.core.Get("fpA", tok) }()
		wg.Wait()
		if approved.Load() == withdrawn.Load() {
			t.Fatalf("approve %v, withdraw %v", approved.Load(), withdrawn.Load())
		}
		st := e.wait(tok)
		if withdrawn.Load() && st.State != Rejected || approved.Load() && st.State != Done {
			t.Fatalf("%+v", st)
		}
	}
	// approve vs unpair
	tok := e.queue("fpB", "dev", "SELECT 1")
	var wg sync.WaitGroup
	var approved atomic.Bool
	wg.Add(2)
	go func() { defer wg.Done(); approved.Store(e.core.Approve(tok, Respond) == nil) }()
	go func() { defer wg.Done(); e.core.Unpair("fpB", false) }()
	wg.Wait()
	st := e.wait(tok)
	if approved.Load() && st.State != Done && !(st.State == Rejected && st.Code == AccessRevoked) {
		t.Fatalf("%+v", st)
	}
	if !approved.Load() && st.Code != AccessRevoked {
		t.Fatalf("%+v", st)
	}
}

func TestHoldShareWithhold(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT a")
	e.core.Approve(a, Hold)
	if st := e.wait(a); st.State != Held {
		t.Fatalf("%+v", st)
	}
	if r := e.core.Get("fpA", a); r.Envelope.Reason != "held" || r.Envelope.Data != nil {
		t.Fatalf("%+v", r.Envelope)
	}
	e.core.Release(a, false)
	r := e.core.Get("fpA", a)
	raw := string(r.Envelope.Data)
	d := decode(t, r.Envelope.Data)
	if d.Shared || len(d.Results) != 0 || len(d.RowCounts) != 1 || strings.Contains(raw, `"a"`) || strings.Contains(raw, "columns") {
		t.Fatalf("withheld leaked: %s", raw)
	}

	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		sink.ResultSet([]transport.Value{{S: "secret_col"}})
		sink.Row([]transport.Value{{S: "secret"}})
		r.done <- transport.Outcome{Status: transport.StatusError, Certainty: transport.Completed, Executed: transport.ExecPartial,
			Destination: &here, Error: &transport.SQLError{Code: 1146, Message: "Table 'secret' doesn't exist"}}
	})
	b := e.queue("fpA", "dev", "SELECT a")
	e.core.Approve(b, DontShare)
	e.wait(b)
	r = e.core.Get("fpA", b)
	raw = string(r.Envelope.Data)
	if strings.Contains(raw, "secret") || !strings.Contains(raw, `"code":1146`) || !strings.Contains(r.Envelope.Guidance, "NOT rolled back") {
		t.Fatalf("don't-share leaked or lost: %s / %s", raw, r.Envelope.Guidance)
	}
}

func TestCoreChecksDestinationAndReadOnly(t *testing.T) {
	e := newEnv(t)
	elsewhere := transport.Destination{Host: "primary", Port: 1, User: "u", Schema: "s"}
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		sink.ResultSet([]transport.Value{{S: "a"}})
		r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Destination: &elsewhere, ReadOnly: true}
	})
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Respond)
	if st := e.wait(a); st.State != Failed || st.Code != transport.FailWrongDestination || st.Run.Certainty != transport.MayHaveRun {
		t.Fatalf("%+v", st)
	}
	if r := e.core.Get("fpA", a); r.Envelope.Data != nil || !strings.Contains(r.Envelope.Guidance, "MAY HAVE RUN") {
		t.Fatalf("%+v", r.Envelope)
	}
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Destination: &here, ReadOnly: false}
	})
	b := e.queue("fpA", "ro", "SELECT 1")
	e.core.Approve(b, Respond)
	if st := e.wait(b); st.State != Failed || st.Code != transport.FailOutcomeUnknown {
		t.Fatalf("unconfirmed read-only delivered: %+v", st)
	}
}

func TestHardDeadlineKills(t *testing.T) {
	e := newEnv(t)
	var run atomic.Pointer[fakeRun]
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) { run.Store(r) }) // never finishes
	a := e.queue("fpA", "dev", "SELECT SLEEP(100)")
	e.core.mu.Lock()
	e.core.ops[a].Operation.Timeout = 1
	e.core.mu.Unlock()
	e.core.Approve(a, Respond)
	st := e.wait(a)
	if st.State != Failed || st.Code != transport.FailOutcomeUnknown || !run.Load().killed.Load() {
		t.Fatalf("%+v", st)
	}
	// The slot was freed: the next one runs.
	behave.Store(okRun)
	b := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(b, Respond)
	if st := e.wait(b); st.State != Done {
		t.Fatalf("%+v", st)
	}
}

func TestCancelNotAcknowledgedIsKilled(t *testing.T) {
	e := newEnv(t)
	e.core.cancelWait = 100 * time.Millisecond
	var run atomic.Pointer[fakeRun]
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) { run.Store(r) })
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Respond)
	for run.Load() == nil {
		time.Sleep(time.Millisecond)
	}
	e.core.Cancel(a)
	if st := e.wait(a); st.Code != transport.FailOutcomeUnknown || !run.Load().killed.Load() {
		t.Fatalf("%+v", st)
	}
}

// Targets have their own slots unless they share a concurrency group.
func TestSlotsPerTargetAndGroup(t *testing.T) {
	for _, mode := range []string{"own", "shared", "group named like a target"} {
		shared := mode == "shared"
		e := newEnv(t)
		switch mode {
		case "shared":
			cfg := strings.Replace(testConfig, "[targets.dev.expect]", "concurrency_group = \"ssh\"\n[targets.dev.expect]", 1)
			cfg = strings.Replace(cfg, "[targets.ro.expect]", "concurrency_group = \"ssh\"\n[targets.ro.expect]", 1)
			e.open(cfg)
		case "group named like a target":
			// dev's group "ro" is not target ro's own slots.
			e.open(strings.Replace(testConfig, "[targets.dev.expect]", "concurrency_group = \"ro\"\n[targets.dev.expect]", 1))
		}
		release := make(chan struct{})
		behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
			<-release
			okRun(req, sink, r)
		})
		a := e.queue("fpA", "dev", "SELECT 1")
		b := e.queue("fpA", "ro", "SELECT 1")
		c := e.queue("fpA", "dev", "SELECT 2")
		e.core.Approve(a, Respond)
		e.core.Approve(b, Respond)
		e.core.Approve(c, Respond)
		wantB := "running"
		if shared {
			wantB = "approved_waiting"
		}
		if r := e.core.Get("fpA", b); r.Envelope.Reason != wantB {
			t.Fatalf("shared=%v: b is %+v", shared, r.Envelope)
		}
		if r := e.core.Get("fpA", c); r.Envelope.Reason != "approved_waiting" {
			t.Fatalf("shared=%v: c is %+v", shared, r.Envelope)
		}
		close(release)
		for _, tok := range []string{a, b, c} {
			if st := e.wait(tok); st.State != Done {
				t.Fatalf("%+v", st)
			}
		}
		behave.Store(okRun)
	}
}

func TestRestartReconciles(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		select {
		case <-release:
		case <-r.cancelled:
		}
	})
	running := e.queue("fpA", "dev", "SELECT 1")
	waiting := e.queue("fpA", "dev", "SELECT 2")
	queued := e.queue("fpA", "dev", "SELECT 3")
	changed := e.queue("fpA", "ro", "SELECT 4")
	e.core.Approve(running, Respond)
	e.core.Approve(waiting, Respond)
	// Simulate a crash: write the running state as it stands, then reopen
	// without letting the run finish.
	snapshot := func(tok string) State {
		e.core.mu.Lock()
		defer e.core.mu.Unlock()
		return e.core.ops[tok].St
	}
	if snapshot(running).State != Running || snapshot(waiting).State != AwaitingDispatch {
		t.Fatal("setup")
	}
	crashed := filepath.Join(e.home, "operations", running, "state.json")
	before, _ := os.ReadFile(crashed)
	close(release)
	e.core.Close()
	os.WriteFile(crashed, before, 0o600)
	e.core = nil

	e.open(strings.Replace(testConfig, `description = "Replica"`, `description = "Replica (edited)"`, 1))
	got := func(tok string) State { return e.core.ops[tok].St }
	if st := got(running); st.State != Failed || st.Code != transport.FailOutcomeUnknown {
		t.Fatalf("running: %+v", st)
	}
	if st := got(waiting); st.State != AwaitingDecision || !st.ApprovalLost {
		t.Fatalf("waiting: %+v", st)
	}
	if st := got(queued); st.State != AwaitingDecision || st.ApprovalLost {
		t.Fatalf("queued: %+v", st)
	}
	if st := got(changed); st.State != Rejected || st.Code != TargetChanged {
		t.Fatalf("changed: %+v", st)
	}
}

func TestTruncation(t *testing.T) {
	e := newEnv(t)
	big := strings.Repeat("x", 1000)
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		sink.Affected(3)
		sink.ResultSet([]transport.Value{{S: "v"}})
		for i := 0; i < 12000; i++ {
			sink.Row([]transport.Value{{S: big}})
		}
		sink.ResultSet([]transport.Value{{S: "w"}})
		sink.Row([]transport.Value{{S: "after"}})
		r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll, Destination: &here}
	})
	a := e.queue("fpA", "dev", "SELECT v")
	e.core.Approve(a, Respond)
	e.wait(a)
	r := e.core.Get("fpA", a)
	if len(r.Envelope.Data) > MaxData {
		t.Fatalf("data is %d bytes", len(r.Envelope.Data))
	}
	d := decode(t, r.Envelope.Data)
	if !d.Truncated || d.Omitted != 1 || len(d.Results) != 2 || *d.Results[1].RowCount != 12000 || len(d.Results[1].Rows) >= 12000 || *d.Results[0].Affected != 3 {
		t.Fatalf("truncated=%v omitted=%d results=%d", d.Truncated, d.Omitted, len(d.Results))
	}
	if len(r.Envelope.Data) < MaxData-5000 {
		t.Fatalf("truncated too early: %d", len(r.Envelope.Data))
	}
}

func TestUnrecordedTransitionsAreNotAcknowledged(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.home, "operations")
	a := e.queue("fpA", "dev", "SELECT 1")
	os.Chmod(filepath.Join(dir, a), 0o500)
	defer os.Chmod(filepath.Join(dir, a), 0o700)
	if err := e.core.Approve(a, Respond); err == nil {
		t.Fatal("approval acknowledged without being recorded")
	}
	if st := e.core.ops[a].St; st.State != AwaitingDecision {
		t.Fatalf("unrecorded approval took effect: %+v", st)
	}
	if r := e.core.Withdraw("fpA", a); r.Status != 500 {
		t.Fatalf("withdrawal acknowledged without being recorded: %+v", r.Envelope)
	}
	if st := e.core.ops[a].St; st.State != Rejected {
		t.Fatalf("an unrecorded withdrawal must still stop it here: %+v", st)
	}
	if r := e.core.Get("fpA", a); r.Status != 503 {
		t.Fatalf("a poll reported an unrecorded withdrawal: %+v", r.Envelope)
	}
	os.Chmod(filepath.Join(dir, a), 0o700)
	e.core.Tick()
	if r := e.core.Get("fpA", a); r.Envelope.Type != "rejected" || r.Envelope.Error.Code != Withdrawn {
		t.Fatalf("the retried save was not reported: %+v", r.Envelope)
	}
}

func TestDeliveryNeedsItsAuditLine(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Respond)
	e.wait(a)
	audit := filepath.Join(e.home, AuditFile)
	os.Chmod(audit, 0o400)
	defer os.Chmod(audit, 0o600)
	for i := 0; i < 2; i++ {
		if r := e.core.Get("fpA", a); r.Status != 500 || r.Envelope.Data != nil {
			t.Fatalf("try %d delivered without an audit line: %+v", i, r.Envelope)
		}
	}
	if e.core.ops[a].St.FirstDeliveredAt != nil {
		t.Fatal("first delivery recorded without an audit line")
	}
}

func TestPairingClosed(t *testing.T) {
	e := newEnv(t)
	e.core.cfg.Pairing = false
	if r := e.core.Pair("fpNew", []byte(`{"name_hint":"x"}`), ""); r.Status != 403 || r.Envelope.Error.Code != "pairing_closed" {
		t.Fatalf("%+v", r)
	}
	if len(e.core.Snapshot().Pairing) != 0 {
		t.Fatal("a pairing request was recorded while pairing is closed")
	}
}

func TestFailedReadDoesNotStartTheRefetchClock(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Respond)
	e.wait(a)
	spool := filepath.Join(e.home, "operations", a, "results.jsonl")
	os.Rename(spool, spool+".away")
	if r := e.core.Get("fpA", a); r.Status != 500 {
		t.Fatalf("%+v", r)
	}
	if e.core.ops[a].St.FirstDeliveredAt != nil {
		t.Fatal("a failed read started the refetch clock")
	}
	os.Rename(spool+".away", spool)
	if r := e.core.Get("fpA", a); r.Envelope.Data == nil {
		t.Fatalf("%+v", r)
	}
}

func TestOutcomeOnlyDataIsCapped(t *testing.T) {
	e := newEnv(t)
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		for i := 0; i < 1000; i++ {
			sink.Affected(1_000_000)
		}
		r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll, Destination: &here}
	})
	saved := MaxData
	MaxData = 2000
	defer func() { MaxData = saved }()
	a := e.queue("fpA", "dev", "CALL many()")
	e.core.Approve(a, DontShare)
	e.wait(a)
	r := e.core.Get("fpA", a)
	if len(r.Envelope.Data) > MaxData || !strings.Contains(string(r.Envelope.Data), `"truncated":true`) {
		t.Fatalf("outcome-only data is %d bytes", len(r.Envelope.Data))
	}
}

func TestAlertsAreNeverDropped(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 200; i++ {
		e.queue("fpA", "dev", "SELECT 1")
	}
	if n := len(e.core.TakeAlerts()); n != 200 {
		t.Fatalf("%d alerts", n)
	}
}

func TestQuiesceStopsNewRuns(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Quiesce()
	e.core.Approve(a, Respond)
	time.Sleep(50 * time.Millisecond)
	if st := e.core.ops[a].St.State; st != AwaitingDispatch {
		t.Fatalf("started after Quiesce: %s", st)
	}
}

func TestTableLinesKeepEscapesDistinct(t *testing.T) {
	e := newEnv(t)
	behave.Store(okWith([][]transport.Value{{{S: "\x1b"}, {S: "^["}}}))
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Respond)
	e.wait(a)
	var marked, literal bool
	err := TableLines(e.core.Store().SpoolPath(a), func(line []escape.Segment) error {
		for _, s := range line {
			if s.Text == "^[" && s.Escape {
				marked = true
			}
			if strings.Contains(s.Text, "^[") && !s.Escape {
				literal = true
			}
		}
		return nil
	})
	if err != nil || !marked || !literal {
		t.Fatalf("err %v, escape marked %v, literal plain %v", err, marked, literal)
	}
}

// A result set cut off by the failure is kept out of what the agent gets,
// shared or not; the sets before it are delivered.
func TestUnfinishedSetIsNotDelivered(t *testing.T) {
	for _, decision := range []string{Respond, DontShare} {
		e := newEnv(t)
		behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
			sink.ResultSet([]transport.Value{{S: "a"}})
			sink.Row([]transport.Value{{S: "1"}})
			sink.ResultSet([]transport.Value{{S: "b"}})
			sink.Row([]transport.Value{{S: "cut-off-row"}})
			r.done <- transport.Outcome{Status: transport.StatusError, Certainty: transport.Completed, Executed: transport.ExecPartial,
				Error: &transport.SQLError{Code: 1317, Message: "interrupted"}, Destination: &here, Unfinished: true}
		})
		tok := e.queue("fpA", "dev", "SELECT a; SELECT b")
		e.core.Approve(tok, decision)
		e.wait(tok)
		d := decode(t, e.core.Get("fpA", tok).Envelope.Data)
		if decision == Respond && (len(d.Results) != 1 || len(d.Results[0].Rows) != 1 || strings.Contains(string(e.core.Get("fpA", tok).Envelope.Data), "cut-off-row")) {
			t.Fatalf("shared: %+v", d)
		}
		if decision == DontShare && len(d.RowCounts) != 1 {
			t.Fatalf("outcome only: %+v", d)
		}
		behave.Store(okRun)
	}
}

func (e *env) auditText() string {
	b, _ := os.ReadFile(filepath.Join(e.home, AuditFile))
	return string(b)
}

func TestAccessChangesNeedTheirAuditLine(t *testing.T) {
	e := newEnv(t)
	e.core.Dismiss("fpX")
	q := e.queue("fpB", "dev", "SELECT 1")
	audit := filepath.Join(e.home, AuditFile)
	os.Rename(audit, audit+".away")
	os.Mkdir(audit, 0o700)
	if err := e.core.PairAgent("fpC", "gamma", []string{"dev"}, ""); err == nil || e.reg.Lookup("fpC") != nil {
		t.Fatalf("paired without an audit line: %v", err)
	}
	if err := e.core.SetTargets("fpA", nil, ""); err == nil || !e.reg.Lookup("fpA").Allowed("dev") {
		t.Fatalf("targets changed without an audit line: %v", err)
	}
	if err := e.core.RenameAgent("fpA", "other"); err == nil || e.reg.Lookup("fpA").Name != "alpha" {
		t.Fatalf("renamed without an audit line: %v", err)
	}
	if err := e.core.Unblock("fpX"); err == nil || !e.reg.Blocked("fpX") {
		t.Fatalf("unblocked without an audit line: %v", err)
	}
	// Taking access away never waits for the log, but says so.
	if err := e.core.Unpair("fpB", true); err == nil || e.reg.Lookup("fpB") != nil {
		t.Fatalf("unpair: %v", err)
	}
	if st := e.core.ops[q].St; st.Code != AccessRevoked {
		t.Fatalf("queued request survived: %+v", st)
	}
}

func TestUnsavedRevocationIsRetried(t *testing.T) {
	e := newEnv(t)
	q := e.queue("fpA", "dev", "SELECT 1")
	tmp := filepath.Join(e.home, "agents.toml.tmp")
	os.Mkdir(tmp, 0o700)
	if err := e.core.PairAgent("fpC", "gamma", nil, ""); err == nil || !strings.Contains(e.auditText(), "paired_not_recorded") {
		t.Fatalf("failed pairing not corrected in the audit log: %v", err)
	}
	if err := e.core.Unpair("fpA", false); err == nil {
		t.Fatal("no error for an unsaved unpair")
	}
	if st := e.core.ops[q].St; st.Code != AccessRevoked {
		t.Fatalf("queued request survived: %+v", st)
	}
	os.Remove(tmp)
	e.core.Tick()
	e.open(testConfig)
	if e.reg.Lookup("fpA") != nil {
		t.Fatal("a restart brought the agent back")
	}
}

func TestFailedReleaseIsCorrectedInTheAuditLog(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Hold)
	e.wait(a)
	tmp := filepath.Join(e.home, OperationsDir, a, "state.json.tmp")
	os.Mkdir(tmp, 0o700)
	if err := e.core.Release(a, true); err == nil || e.core.ops[a].St.State != Held {
		t.Fatalf("release: %v", err)
	}
	if !strings.Contains(e.auditText(), "release_not_recorded") {
		t.Fatal("the audit log still says the rows were shared")
	}
	os.Remove(tmp)
	e.core.Tick()
	if err := e.core.Release(a, false); err != nil {
		t.Fatal(err)
	}
}

func TestSpoolErrorDoesNotContradictNotSent(t *testing.T) {
	for certainty, wantCode := range map[string]string{
		transport.NotSent:    transport.FailTransport,
		transport.MayHaveRun: transport.FailOutcomeUnknown,
	} {
		sp := newSpool(nil)
		sp.failLocked(errors.New("disk full"))
		rec := judge(Operation{}, here, transport.Outcome{Status: transport.StatusFailed, Certainty: certainty, FailureCode: transport.FailTransport}, sp)
		if rec.Certainty != certainty || rec.FailureCode != wantCode {
			t.Errorf("%s: %+v", certainty, rec)
		}
	}
}

func TestOneWideValueDoesNotWidenEveryRow(t *testing.T) {
	e := newEnv(t)
	rows := [][]transport.Value{{{S: strings.Repeat("w", 100_000)}, {S: "x"}}}
	for i := 0; i < 1000; i++ {
		rows = append(rows, []transport.Value{{S: "a"}, {S: "b"}})
	}
	behave.Store(okWith(rows))
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Respond)
	e.wait(a)
	st, err := os.Stat(filepath.Join(e.home, OutDir, a+".txt"))
	if err != nil || st.Size() > 400_000 || st.Size() < 100_000 {
		t.Fatalf("size %d, err %v", st.Size(), err)
	}
}

func TestTimeoutThatCompletedSaysChangesStand(t *testing.T) {
	yes := true
	op := &Op{St: State{Shared: &yes, Run: &RunRecord{Status: transport.StatusTimeout, Executed: transport.ExecAll}}}
	if g := doneGuidance(op); !strings.Contains(g, "STAND") || strings.Contains(g, "was stopped") {
		t.Fatal(g)
	}
}

// noDirSync lets files in dir be replaced but makes syncing dir itself fail,
// after the rename, until the returned func runs.
func noDirSync(t *testing.T, dir string) func() {
	t.Helper()
	os.Chmod(dir, 0o300)
	if f, err := os.Open(dir); err == nil {
		f.Close()
		os.Chmod(dir, 0o700)
		t.Skip("running as root: permissions don't apply")
	}
	undo := func() { os.Chmod(dir, 0o700) }
	t.Cleanup(undo)
	return undo
}

// A write that is in place but not synced has happened: memory, disk and
// the audit log must all say so, whenever the process stops.
func TestUnsyncedTransitionsAgreeEverywhere(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Hold)
	e.wait(a)
	fix := noDirSync(t, filepath.Join(e.home, OperationsDir, a))
	if err := e.core.Release(a, true); err != nil {
		t.Fatal(err)
	}
	var disk State
	readJSON(filepath.Join(e.home, OperationsDir, a, "state.json"), &disk)
	if mem := e.core.ops[a]; mem.St.State != Done || disk.State != Done || !mem.resave || strings.Contains(e.auditText(), "not_recorded") {
		t.Fatalf("memory %s, disk %s, resave %v", mem.St.State, disk.State, mem.resave)
	}
	if r := e.core.Get("fpA", a); r.Status != 200 || r.Envelope.Data == nil {
		t.Fatalf("not delivered: %+v", r.Envelope)
	}
	fix()
	e.core.Tick()
	if e.core.ops[a].resave {
		t.Fatal("not retried")
	}

	fix = noDirSync(t, e.home)
	if err := e.core.PairAgent("fpC", "gamma", []string{"dev"}, ""); err != nil || e.reg.Lookup("fpC") == nil {
		t.Fatalf("pairing in place on disk but refused: %v", err)
	}
	fix()
	e.open(testConfig)
	if e.reg.Lookup("fpC") == nil {
		t.Fatal("the pairing was lost")
	}
}

func TestUnsyncedStartIsNotRun(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	noDirSync(t, filepath.Join(e.home, OperationsDir, a))
	e.core.Approve(a, Respond)
	if st := e.wait(a); st.State != Failed || st.Run.Certainty != transport.NotSent {
		t.Fatalf("ran without its start safely on disk: %+v", st)
	}
}

func TestFailedSubmissionLeavesNothingBehind(t *testing.T) {
	e := newEnv(t)
	fix := noDirSync(t, filepath.Join(e.home, OperationsDir))
	if r := e.submit("fpA", map[string]any{"why": "w", "sql": "SELECT 1"}); r.Status != 500 {
		t.Fatalf("%+v", r)
	}
	fix()
	e.open(testConfig)
	if n := len(e.core.ops); n != 0 {
		t.Fatalf("%d refused operations came back after a restart", n)
	}
}

func TestReleaseAfterAFailedRetryIsDeliverable(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Hold)
	e.wait(a)
	tmp := filepath.Join(e.home, OperationsDir, a, "state.json.tmp")
	os.Mkdir(tmp, 0o700)
	e.core.Release(a, true)
	e.core.Tick()
	os.Remove(tmp)
	if err := e.core.Release(a, true); err != nil {
		t.Fatal(err)
	}
	if r := e.core.Get("fpA", a); r.Status != 200 || r.Envelope.Data == nil {
		t.Fatalf("%+v", r)
	}
}

func TestRecurringProblemIsListedOnce(t *testing.T) {
	e := newEnv(t)
	tmp := filepath.Join(e.home, "agents.toml.tmp")
	os.Mkdir(tmp, 0o700)
	e.core.Unpair("fpA", false)
	for i := 0; i < 100; i++ {
		e.core.Tick()
	}
	e.core.mu.Lock()
	n := len(e.core.problems)
	e.core.mu.Unlock()
	if n > 3 {
		t.Fatalf("%d problems for one cause", n)
	}
	if u := e.core.Unsaved(); len(u) != 1 || !strings.Contains(u[0], "agents.toml") {
		t.Fatalf("%q", u)
	}
	os.Remove(tmp)
	e.core.Tick()
	if u := e.core.Unsaved(); len(u) != 0 {
		t.Fatalf("%q", u)
	}
}

// Stopping something is acknowledged only once it can't come undone.
func TestUnsyncedStopsAreNotAcknowledged(t *testing.T) {
	e := newEnv(t)
	a := e.queue("fpA", "dev", "SELECT 1")
	fix := noDirSync(t, filepath.Join(e.home, OperationsDir, a))
	if r := e.core.Withdraw("fpA", a); r.Status != 500 {
		t.Fatalf("withdrawal acknowledged: %+v", r)
	}
	if e.core.ops[a].St.State != Rejected {
		t.Fatal("the withdrawal must still stop it here")
	}
	fix()
	e.core.Tick()
	if r := e.core.Get("fpA", a); r.Envelope.Type != "rejected" {
		t.Fatalf("%+v", r.Envelope)
	}

	fix = noDirSync(t, e.home)
	if err := e.core.Unpair("fpA", false); err == nil || e.reg.Lookup("fpA") != nil {
		t.Fatalf("unpair: %v", err)
	}
	fix()
	e.core.Tick()
	if u := e.core.Unsaved(); len(u) != 0 {
		t.Fatalf("%q", u)
	}
}

func TestLeftoverRefusedRequestIsReported(t *testing.T) {
	e := newEnv(t)
	op := &Op{Operation: Operation{Token: strings.Repeat("ab", 16), Agent: "alpha"}}
	if err := e.core.store.createOperation(&op.Operation, &op.St); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.home, OperationsDir, op.Token)
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	e.core.mu.Lock()
	defer e.core.mu.Unlock()
	e.core.discardLocked(op)
	if n := len(e.core.problems); n != 1 || !strings.Contains(e.core.problems[0].Message, "may not be gone") {
		t.Fatalf("%+v", e.core.problems)
	}
}

func TestAcknowledgementSurvivesARestart(t *testing.T) {
	e := newEnv(t)
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		r.done <- transport.Outcome{Status: transport.StatusFailed, Certainty: transport.MayHaveRun, FailureCode: transport.FailOutcomeUnknown}
	})
	lost := e.queue("fpA", "dev", "UPDATE t SET a = 1")
	e.core.Approve(lost, Hold)
	if st := e.wait(lost); !st.NeedsAck() {
		t.Fatalf("%+v", st)
	}
	e.open(testConfig)
	if st := e.core.ops[lost].St; !st.NeedsAck() {
		t.Fatalf("a restart acknowledged it: %+v", st)
	}

	// Not acknowledged unless that can be recorded.
	audit := filepath.Join(e.home, AuditFile)
	os.Rename(audit, audit+".away")
	os.Mkdir(audit, 0o700)
	if err := e.core.Acknowledge(lost); err == nil || e.core.ops[lost].St.AcknowledgedAt != nil {
		t.Fatalf("acknowledged without an audit line: %v", err)
	}
	os.Remove(audit)
	os.Rename(audit+".away", audit)

	before := e.core.Get("fpA", lost).Envelope
	if err := e.core.Acknowledge(lost); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.auditText(), `"event":"acknowledged"`) {
		t.Fatal("not audited")
	}
	if after := e.core.Get("fpA", lost).Envelope; after.Type != before.Type || after.Certainty != before.Certainty || after.Guidance != before.Guidance {
		t.Fatalf("the agent sees a difference: %+v", after)
	}
	if e.core.Acknowledge(lost) == nil {
		t.Fatal("acknowledged twice")
	}
	e.open(testConfig)
	if st := e.core.ops[lost].St; st.NeedsAck() || st.AcknowledgedAt == nil {
		t.Fatalf("a restart brought it back: %+v", st)
	}

	// Proof that nothing was sent leaves nothing to acknowledge.
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		r.done <- transport.Outcome{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailTransport}
	})
	safe := e.queue("fpA", "dev", "UPDATE t SET a = 1")
	e.core.Approve(safe, Hold)
	if st := e.wait(safe); st.State != Failed || st.NeedsAck() || e.core.Acknowledge(safe) == nil {
		t.Fatalf("%+v", st)
	}
}

func TestScreenLines(t *testing.T) {
	draw := func(run func(transport.Sink)) string {
		e := newEnv(t)
		behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
			run(sink)
			r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll, Destination: &here}
		})
		tok := e.queue("fpA", "dev", "SELECT 1")
		e.core.Approve(tok, Hold)
		e.wait(tok)
		var b strings.Builder
		if err := ScreenLines(e.core.Store().SpoolPath(tok), func(l []escape.Segment, _ bool) error {
			b.WriteString(joinSegs(l) + "\n")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	one := func(s transport.Sink) {
		s.ResultSet([]transport.Value{{S: "name"}, {S: "n"}})
		s.Row([]transport.Value{{S: "grace"}, {S: "27"}})
		s.Row([]transport.Value{{S: "b\x1b"}, {Null: true}})
	}
	if got, want := draw(one), "name       n\n────────────\ngrace     27\nb^[     NULL\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	got := draw(func(s transport.Sink) { one(s); s.Affected(3); one(s) })
	if strings.Count(got, "(2 rows)") != 2 || strings.Contains(got, "affected") {
		t.Errorf("got\n%s", got)
	}
	if got := draw(func(s transport.Sink) { s.Affected(3) }); got != "" {
		t.Errorf("got\n%s", got)
	}
}

func TestExportWritesCSVAndGuardsFormulas(t *testing.T) {
	e := newEnv(t)
	behave.Store(okWith([][]transport.Value{{{S: "a,b"}, {Null: true}}, {{S: "=1+1"}, {S: "-5"}}, {{S: "-x"}, {S: "@y"}}}))
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Hold)
	if st := e.wait(a); st.State != Held {
		t.Fatal(st.State)
	}
	files, err := e.core.Export(a)
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	got, _ := os.ReadFile(files[0])
	rows := strings.Split(strings.TrimSpace(string(got)), "\n")
	want := []string{"a,b", `"a,b",`, "'=1+1,-5", "'-x,'@y"}
	if len(rows) != len(want) {
		t.Fatalf("%q", got)
	}
	for i, w := range want {
		if rows[i] != w {
			t.Errorf("row %d: %q, want %q", i, rows[i], w)
		}
	}
	if info, _ := os.Stat(files[0]); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if st := e.wait(a); st.State != Held {
		t.Errorf("export changed the state: %v", st.State)
	}
	if _, err := e.core.Export("nope"); err == nil {
		t.Error("exported an operation that doesn't exist")
	}
}

func TestCSVCells(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "plain": "plain", "-5": "-5", "+1.5e3": "+1.5e3", "=1+1": "'=1+1", "@x": "'@x", "-x": "'-x",
		"\ufeff=1+1": "'\ufeff=1+1", "  =1": "'  =1", "\u200b@x": "'\u200b@x", "\tx": "'\tx", " -5": "' -5",
	} {
		if got := csvCell(in); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", in, got, want)
		}
	}
	for _, c := range []struct {
		in    string
		alone bool
		want  string
	}{{"", false, ""}, {"", true, `""`}, {"a", true, "a"}, {`a"b`, false, `"a""b"`}, {"a\nb", false, "\"a\nb\""}, {" a", false, `" a"`}} {
		if got := csvField(c.in, c.alone); got != c.want {
			t.Errorf("csvField(%q, %v) = %q, want %q", c.in, c.alone, got, c.want)
		}
	}
}

func TestExportTwiceKeepsAWholeFileAndOneColumnKeepsItsRows(t *testing.T) {
	e := newEnv(t)
	behave.Store(func(req transport.Request, sink transport.Sink, r *fakeRun) {
		sink.ResultSet([]transport.Value{{S: "only"}})
		sink.Row([]transport.Value{{S: "first"}})
		sink.Row([]transport.Value{{Null: true}})
		sink.Row([]transport.Value{{S: "last"}})
		r.done <- transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll,
			Destination: &here, ReadOnly: req.ReadOnly, Duration: time.Millisecond}
	})
	a := e.queue("fpA", "dev", "SELECT 1")
	e.core.Approve(a, Hold)
	e.wait(a)
	first, err := e.core.Export(a)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.core.Export(a)
	if err != nil || len(again) != 1 || again[0] != first[0] {
		t.Fatal(again, err)
	}
	got, _ := os.ReadFile(first[0])
	if string(got) != "only\nfirst\n\"\"\nlast\n" {
		t.Fatalf("%q", got)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(first[0]), ".export-*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestAnUnreadableOperationKeepsItsIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	b := body(map[string]any{"why": "w", "sql": "SELECT 1"})
	tok := e.core.Submit("fpA", b, "k1").Envelope.Token
	e.core.Close()
	e.core = nil
	os.WriteFile(filepath.Join(e.home, "operations", tok, "state.json"), []byte("{"), 0o600)
	cfg, _ := config.Parse([]byte(testConfig))
	st, _ := OpenStore(e.home)
	var errs []error
	if e.core, errs = openWithClock(st, cfg, e.reg, e.clock.now); len(errs) != 1 {
		t.Fatal(errs)
	}
	t.Cleanup(e.core.Close)
	if r := e.core.Submit("fpA", b, "k1"); r.Status != 503 || r.Envelope.Token != "" {
		t.Fatalf("the same key made a new request: %d %+v", r.Status, r.Envelope)
	}
	if len(e.core.ops) != 0 {
		t.Fatal("a second operation exists")
	}
}
