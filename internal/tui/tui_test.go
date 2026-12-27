package tui

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/escape"
	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

func init() { lipgloss.SetColorProfile(termenv.ANSI256) }

// ---- A scriptable transport ----

type fakeRunner struct{}
type fakeRun struct {
	done      chan transport.Outcome
	cancelled atomic.Bool
}

// behave is what the next run does; nil means it stays in flight.
var behave func(transport.Request, transport.Sink) *transport.Outcome
var lastRun *fakeRun

func (fakeRunner) MaxConcurrent() int             { return 1 }
func (fakeRunner) Grace() time.Duration           { return time.Minute }
func (fakeRunner) Describe() string               { return "exec /opt/fake" }
func (r *fakeRun) Done() <-chan transport.Outcome { return r.done }
func (r *fakeRun) Cancel()                        { r.cancelled.Store(true) }
func (r *fakeRun) Kill()                          {}
func (fakeRunner) Start(req transport.Request, sink transport.Sink) (transport.Run, error) {
	r := &fakeRun{done: make(chan transport.Outcome, 1)}
	lastRun = r
	if behave != nil {
		if o := behave(req, sink); o != nil {
			r.done <- *o
		}
	}
	return r, nil
}

func init() {
	transport.Register("quick", func(string, map[string]any) (transport.Runner, error) { return fakeRunner{}, nil })
}

var here = transport.Destination{Host: "h", Port: 1, User: "u", Schema: "s"}

func okRows(req transport.Request, sink transport.Sink) *transport.Outcome {
	sink.ResultSet([]transport.Value{{S: "name"}, {S: "n"}})
	sink.Row([]transport.Value{{S: "grace"}, {S: "27"}})
	return &transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll, Destination: &here, ReadOnly: req.ReadOnly}
}

func okWrite(req transport.Request, sink transport.Sink) *transport.Outcome {
	sink.Affected(10)
	return &transport.Outcome{Status: transport.StatusOK, Certainty: transport.Completed, Executed: transport.ExecAll, Destination: &here, ReadOnly: req.ReadOnly}
}

func sqlError(req transport.Request, _ transport.Sink) *transport.Outcome {
	return &transport.Outcome{Status: transport.StatusError, Certainty: transport.Completed, Executed: transport.ExecNone, Destination: &here,
		ReadOnly: req.ReadOnly, Error: &transport.SQLError{Code: 1146, Message: "Table 'nope' doesn't exist"}}
}

func lost(transport.Request, transport.Sink) *transport.Outcome {
	return &transport.Outcome{Status: transport.StatusFailed, Certainty: transport.MayHaveRun, FailureCode: transport.FailOutcomeUnknown, Message: "contact was lost"}
}

func refused(transport.Request, transport.Sink) *transport.Outcome {
	return &transport.Outcome{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailTransport, Message: "connection refused"}
}

// ---- Harness ----

const testConfig = `
[targets.dev]
description = "Dev"
color = "green"
confirm = "key"
read_only = false
transport = "quick"
[targets.dev.expect]
host = "h"
port = 1
user = "u"
schema = "s"
[targets.dev.quick]
[targets.replica-app]
description = "Replica"
label = "PROD REPLICA app"
color = "blue"
confirm = "word:replica"
read_only = true
transport = "quick"
[targets.replica-app.expect]
host = "h"
port = 1
user = "u"
schema = "s"
[targets.replica-app.quick]
`

type fixture struct {
	*Model
	t    *testing.T
	core *ops.Core
	home string
	at   time.Time
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, home: t.TempDir(), at: time.Now()}
	behave = okRows
	f.reopen(testConfig)
	if err := f.core.PairAgent("fp", "agent", []string{"dev", "replica-app"}, "dev"); err != nil {
		t.Fatal(err)
	}
	f.refresh()
	return f
}

func (f *fixture) reopen(text string) {
	f.t.Helper()
	if f.core != nil {
		f.core.Close()
	}
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		f.t.Fatal(err)
	}
	st, err := ops.OpenStore(f.home)
	if err != nil {
		f.t.Fatal(err)
	}
	reg, err := agents.Open(f.home)
	if err != nil {
		f.t.Fatal(err)
	}
	f.core, _ = ops.Open(st, cfg, reg)
	f.t.Cleanup(f.core.Close)
	f.Model = New(f.core, Info{Home: f.home, Listen: "127.0.0.1:1", ServerFingerprint: "sha256//server"})
	f.Model.now = func() time.Time { return f.at }
	f.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
}

func (f *fixture) submit(target, sql string) string {
	f.t.Helper()
	r := f.core.Submit("fp", []byte(fmt.Sprintf(`{"target":%q,"why":"because","sql":%q}`, target, sql)), "")
	if r.Status != 201 {
		f.t.Fatalf("%+v", r.Envelope.Error)
	}
	f.refresh()
	return r.Envelope.Token
}

func keyMsg(k string) tea.KeyMsg {
	types := map[string]tea.KeyType{"enter": tea.KeyEnter, "esc": tea.KeyEsc, "tab": tea.KeyTab, "up": tea.KeyUp, "down": tea.KeyDown,
		"pgdown": tea.KeyPgDown, "backspace": tea.KeyBackspace, "left": tea.KeyLeft, "right": tea.KeyRight}
	if ty, ok := types[k]; ok {
		return tea.KeyMsg{Type: ty}
	}
	if k == " " {
		return tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
}

// keys presses keys, and reports whether any of them quit.
func (f *fixture) keys(keys ...string) (quit bool) {
	f.at = f.at.Add(time.Second) // the approver paused; the keys of one call come fast
	for _, k := range keys {
		if cmd := f.press(keyMsg(k)); cmd != nil {
			// Only quitting returns a command that answers at once.
			got := make(chan tea.Msg, 1)
			go func() { got <- cmd() }()
			select {
			case msg := <-got:
				if _, ok := msg.(tea.QuitMsg); ok {
					quit = true
				}
			case <-time.After(20 * time.Millisecond): // a blinking cursor
			}
		}
	}
	return quit
}

func (f *fixture) typeText(s string) (quit bool) {
	for _, r := range s {
		quit = f.keys(string(r)) || quit
	}
	return quit
}

func (f *fixture) state(token string) ops.State {
	for _, it := range f.core.Snapshot().Items {
		if it.Op.Token == token {
			return it.St
		}
	}
	f.t.Fatal("no such operation")
	return ops.State{}
}

// settled waits for a run to end, then shows it.
func (f *fixture) settled(token string) ops.State {
	f.t.Helper()
	for i := 0; i < 500; i++ {
		if st := f.state(token); st.State != ops.Running && st.State != ops.AwaitingDispatch {
			f.refresh()
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("the run never ended")
	return ops.State{}
}

// load does what the running program does with loadRows.
func (f *fixture) load() {
	f.t.Helper()
	cmd := f.loadRows()
	if cmd == nil {
		f.t.Fatal("nothing to load")
	}
	f.update(cmd())
}

// goTask opens an operation from the list.
func (f *fixture) goTask(token string) {
	f.t.Helper()
	f.goTo(scrList)
	for i, r := range f.rows() {
		if r.key() == "op:"+token {
			f.selectRow(i)
			f.keys("enter")
			return
		}
	}
	f.t.Fatal("not on the list")
}

func (f *fixture) screenText() string { return ansi.Strip(f.View()) }

func (f *fixture) wants(want ...string) {
	f.t.Helper()
	s := f.screenText()
	for _, w := range want {
		if !strings.Contains(s, w) {
			f.t.Errorf("no %q in:\n%s", w, s)
		}
	}
}

// ---- Approving ----

func TestRunApprovesWithHold(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "SELECT 1")
	f.keys("enter", "r")
	if f.over != ovConfirm || f.dlg.word != "" {
		t.Fatalf("%+v", f.dlg)
	}
	f.wants("Run on dev?", "READ", "no write keywords found")
	f.keys("r", "enter", "x")
	if f.over != ovConfirm || f.state(tok).State != ops.AwaitingDecision {
		t.Fatal("something other than y answered the dialog")
	}
	f.keys("y")
	if st := f.settled(tok); st.Decision != ops.Hold || st.State != ops.Held {
		t.Fatalf("%+v", st)
	}
	f.load()
	f.wants("✓ 1 row", "grace   27", "not sent to agent yet", "Share rows", "Outcome only")
}

func TestReadsNeedOnlyAKey(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "SELECT 1")
	f.keys("enter", "r", "esc")
	if f.over != ovNone || f.screen != scrTask {
		t.Fatal("esc did not go back to the task")
	}
	if st := f.state(tok); st.State != ops.AwaitingDecision {
		t.Fatalf("a cancelled dialog changed the state: %s", st.State)
	}
}

func TestTheConfirmWordFollowsTheConfig(t *testing.T) {
	for _, c := range []struct{ target, sql, word string }{
		{"dev", "SELECT 1", ""},
		{"dev", "DELETE FROM t WHERE id = 1", "dev"},
		{"dev", "DROP TABLE t", "dev"},
		{"dev", "SELECT 'open", "dev"},
		{"dev", "SELECT 1 /*! , 2 */", "dev"},
		{"replica-app", "SELECT 1", "replica"},
	} {
		f := newFixture(t)
		f.submit(c.target, c.sql)
		f.keys("enter", "r")
		if f.over != ovConfirm || f.dlg.word != c.word {
			t.Errorf("%s on %s: %+v", c.sql, c.target, f.dlg)
		}
	}
}

func TestTypingAWordIsOnlyTyping(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "UPDATE t SET a = 1")
	f.keys("enter", "r")
	for _, k := range []string{"q", "r", "x", "i", "s", "o", "y", "n", "?", "b", "p", "u", " ", "tab", "quit", "enter-", "esc-"} {
		if f.keys(k) {
			t.Fatalf("%q quit", k)
		}
		if f.over != ovConfirm || f.screen != scrTask || f.details || f.state(tok).State != ops.AwaitingDecision {
			t.Fatalf("%q did something: overlay %v, state %s", k, f.over, f.state(tok).State)
		}
	}
	if got := f.dlg.input.Value(); got != "qrxisoyn?bpu quitenter-esc-" {
		t.Fatalf("typed %q", got)
	}
	f.keys("enter")
	if f.over != ovConfirm || !f.dlg.wrong || f.dlg.input.Value() != "" || f.state(tok).State != ops.AwaitingDecision {
		t.Fatal("a wrong word was not refused")
	}
	f.wants("That is not it. Nothing ran.")
	// Fast typing arrives as one message, which must not pass for a key.
	for _, k := range []string{"enter", "esc", "ctrl+c"} {
		f.dlg.input.SetValue("")
		if f.press(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}); f.over != ovConfirm || f.dlg.input.Value() != k {
			t.Fatalf("the text %q was taken for a key", k)
		}
	}
	// Nor may a paste press Enter.
	f.dlg.input.SetValue("")
	f.press(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("dev\n"), Paste: true})
	if f.over != ovConfirm || f.state(tok).State != ops.AwaitingDecision {
		t.Fatal("a paste ran it")
	}
	f.dlg.input.SetValue("")
	f.keys("dev", "enter")
	if st := f.settled(tok); st.State != ops.Held {
		t.Fatalf("the right word did not run it: %+v", st)
	}
}

func TestRejectReasonIsOnlyTyping(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "SELECT 1")
	f.keys("enter", "x")
	if f.typeText("quit x?") || f.over != ovReject {
		t.Fatal("typing a reason did something else")
	}
	f.keys("enter")
	if st := f.state(tok); st.Code != ops.HumanDenied || st.Reason != "quit x?" {
		t.Fatalf("%+v", st)
	}
	if f.screen != scrList {
		t.Fatal("not back on the list")
	}
}

func TestADialogClosesWhenItsRequestMovesOn(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "DELETE FROM t WHERE id = 1")
	f.keys("enter", "r", "d", "e")
	f.core.Withdraw("fp", tok)
	f.refresh()
	if f.over != ovNone || !strings.Contains(f.status, "rejected") {
		t.Fatalf("the dialog survived a withdrawal: %v %q", f.over, f.status)
	}
	f.wants("The agent withdrew this.")

	f.submit("dev", "SELECT 1")
	other := f.submit("dev", "SELECT 2")
	f.goTask(other)
	f.keys("x")
	f.core.Withdraw("fp", other)
	f.refresh()
	if f.over != ovNone || !strings.Contains(f.status, "not rejected") {
		t.Fatalf("the reject dialog survived: %v %q", f.over, f.status)
	}
}

func TestTheAgentIsNamedAsItIsNow(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "SELECT 1")
	f.core.RenameAgent("fp", "bob")
	f.core.PairAgent("fp2", "agent", []string{"dev"}, "dev")
	f.refresh()
	f.wants("bob → dev")
	f.keys("enter")
	f.wants("bob (submitted as agent)")
	f.keys("r", "y")
	f.settled(tok)
	f.keys("o")
	f.wants("To bob (submitted as agent)")
}

// ---- After the run ----

func (f *fixture) held(sql string) string {
	f.t.Helper()
	tok := f.submit("dev", sql)
	f.goTask(tok)
	f.keys("r")
	if f.dlg.word != "" {
		f.keys(f.dlg.word, "enter")
	} else {
		f.keys("y")
	}
	if st := f.settled(tok); st.State != ops.Held {
		f.t.Fatalf("%+v", st)
	}
	return tok
}

func TestShare(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.keys("s")
	if st := f.state(tok); st.State != ops.Held {
		t.Fatal("rows were shared before they were shown")
	}
	f.load()
	f.keys("s")
	if st := f.state(tok); st.State != ops.Done || st.Shared == nil || !*st.Shared {
		t.Fatalf("%+v", st)
	}
	if f.screen != scrList {
		t.Fatal("not back on the list")
	}
	f.wants("Shared with agent.", "✓ all clear", "✓ shared", "1 row")
}

func TestUnreadableRowsAreNotShared(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	os.Remove(f.core.Store().SpoolPath(tok))
	f.load()
	f.keys("s")
	if f.state(tok).State != ops.Held {
		t.Fatal("shared")
	}
	f.wants("could not read them")
}

func TestOutcomeOnlySaysWhatTheAgentLearns(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.keys("o")
	if f.state(tok).State != ops.Held {
		t.Fatal("no confirmation")
	}
	words := strings.Join(strings.Fields(strings.NewReplacer("│", " ").Replace(f.screenText())), " ")
	for _, w := range []string{"The agent will learn: whether it succeeded", "row counts and how long", "Not any values or messages."} {
		if !strings.Contains(words, w) {
			t.Errorf("no %q in %s", w, words)
		}
	}
	f.keys("esc")
	if f.state(tok).State != ops.Held {
		t.Fatal("esc decided")
	}
	f.keys("o", "y")
	if st := f.state(tok); st.State != ops.Done || st.Shared == nil || *st.Shared {
		t.Fatalf("%+v", st)
	}
}

func TestLaterKeepsItOnTheList(t *testing.T) {
	f := newFixture(t)
	behave = sqlError
	tok := f.held("SELECT * FROM nope")
	f.wants("SQL error 1146", "Table 'nope' doesn't exist", "Share result")
	f.keys("esc")
	f.wants("SHARE?", "SQL error 1146", "1 to do")
	if f.state(tok).State != ops.Held || f.rows()[f.sel].key() != "op:"+tok {
		t.Fatal("not still held and selected")
	}
}

func TestStaleRowLoadsAreIgnored(t *testing.T) {
	f := newFixture(t)
	first, second := f.held("SELECT 1"), f.held("SELECT 2")
	f.goTask(first)
	load := f.loadRows()
	f.goTask(second)
	f.update(load())
	if f.view != nil {
		t.Fatal("another task's rows were shown")
	}
	f.load()
	if f.view == nil || f.view.token != second {
		t.Fatal("the current load was not shown")
	}
	f.keys("esc")
	f.goTask(first)
	load = f.loadRows()
	f.keys("esc")
	f.update(load())
	if f.screen != scrList || f.view != nil {
		t.Fatal("a load opened something")
	}
}

// ---- Runs in flight ----

func TestEscCancelsARunAndTabLeavesIt(t *testing.T) {
	f := newFixture(t)
	behave = nil
	tok := f.submit("dev", "SELECT 1")
	f.keys("enter", "r", "y")
	f.keys("tab")
	if f.screen != scrList || lastRun.cancelled.Load() {
		t.Fatal("tab did not just go back")
	}
	f.wants("RUNNING", "s of 10s")
	if f.keys("q"); f.over != ovConfirm {
		t.Fatal("q did not ask with a run in flight")
	}
	if f.keys("esc"); f.over != ovNone {
		t.Fatal("still asking")
	}
	f.keys("enter", "esc")
	if f.over != ovConfirm || lastRun.cancelled.Load() {
		t.Fatal("esc cancelled the run without asking")
	}
	f.keys("esc")
	if f.over != ovNone || f.screen != scrTask || lastRun.cancelled.Load() {
		t.Fatal("backing out of the question did something")
	}
	f.keys("esc", "y")
	for i := 0; i < 200 && !lastRun.cancelled.Load(); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if f.screen != scrTask || !lastRun.cancelled.Load() {
		t.Fatal("esc did not cancel the run")
	}
	f.wants("cancel requested")
	f.keys("esc")
	if f.screen != scrList {
		t.Fatal("a second esc did not go back")
	}
	lastRun.done <- *refused(transport.Request{}, nil)
	f.settled(tok)
	f.wants("failed", "nothing was sent")
	if !f.keys("q") {
		t.Fatal("q did not quit")
	}
}

func TestWaitingForASlot(t *testing.T) {
	f := newFixture(t)
	behave = nil
	f.submit("dev", "SELECT 1")
	second := f.submit("dev", "SELECT 2")
	f.keys("enter", "r", "y")
	f.goTask(second)
	f.keys("r", "y")
	f.wants("Waiting for a free slot")
	f.keys("esc")
	f.wants("WAITING")
	// It starts just as the approver presses Esc to go back: that must not cancel it.
	f.keys("enter")
	lastRun.done <- *refused(transport.Request{}, nil)
	for i := 0; i < 500 && f.state(second).State != ops.Running; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	run := lastRun
	f.refresh()
	f.press(keyMsg("esc")) // no pause: the screen has only just changed
	time.Sleep(20 * time.Millisecond)
	if f.screen != scrTask || run.cancelled.Load() {
		t.Fatal("an Esc meant for the waiting screen was not ignored")
	}
	run.done <- *refused(transport.Request{}, nil)
	f.settled(second)
}

// ---- May have run ----

func TestAlarmStaysUntilSeenEvenAfterARestart(t *testing.T) {
	f := newFixture(t)
	behave = lost
	f.submit("dev", "SELECT 1")
	tok := f.submit("dev", "UPDATE t SET a = 1")
	f.goTask(tok)
	f.keys("r", "dev", "enter")
	f.settled(tok)
	f.wants("⚠ MAY HAVE RUN", "contact was lost", "UPDATE t SET a = 1", "agent  told not to resend it", "Check the data before running it again.")
	// A held Enter doesn't count as having read it.
	for i := 0; i < 6; i++ {
		f.press(keyMsg("enter"))
		f.at = f.at.Add(500 * time.Millisecond)
	}
	if !func() bool { st := f.state(tok); return st.NeedsAck() }() {
		t.Fatal("a held Enter acknowledged it")
	}
	f.keys("esc")
	if f.tasks[0].kind != rowAlarm || f.windowTitle() != "⚠ sql-pending" {
		t.Fatalf("not at the top, or no warning title: %q", f.windowTitle())
	}

	f.reopen(testConfig)
	if f.tasks[0].kind != rowAlarm {
		t.Fatal("a restart dropped it")
	}
	f.keys("enter")
	f.at = f.at.Add(time.Second)
	f.keys("enter")
	if st := f.state(tok); st.NeedsAck() {
		t.Fatal("not acknowledged")
	}
	if f.windowTitle() != "(1) sql-pending" {
		t.Fatal(f.windowTitle())
	}
	f.reopen(testConfig)
	f.wants("seen", "may have run")
	if f.tasks[0].kind == rowAlarm {
		t.Fatal("a restart brought it back")
	}
}

func TestNotSentIsNoAlarm(t *testing.T) {
	f := newFixture(t)
	behave = refused
	tok := f.submit("dev", "UPDATE t SET a = 1")
	f.keys("enter", "r", "dev", "enter")
	f.settled(tok)
	f.wants("Not run: nothing was sent.", "connection refused")
	f.keys("esc")
	if len(f.tasks) != 0 {
		t.Fatalf("%+v", f.tasks)
	}
	f.wants("failed")
}

func TestProblemsHaveAPlace(t *testing.T) {
	f := newFixture(t)
	audit := filepath.Join(f.home, ops.AuditFile)
	os.Rename(audit, audit+".away")
	os.Mkdir(audit, 0o700)
	f.core.Submit("fp", []byte(`{"why":"w","sql":"SELECT 1"}`), "")
	f.refresh()
	f.wants("⚠ PROBLEM", "could not write the audit log")
	f.selectRow(0)
	f.keys("enter")
	f.wants("⚠ PROBLEMS", "could not write the audit log")
	f.keys("esc")
	if f.screen != scrList || f.tasks[0].kind != rowProblems {
		t.Fatal("the problem row went away")
	}
}

// ---- The list ----

func TestSelectionSurvivesArrivals(t *testing.T) {
	f := newFixture(t)
	f.submit("dev", "SELECT 1")
	second := f.submit("dev", "SELECT 2")
	f.keys("down")
	selected := func() string { return f.rows()[f.sel].key() }
	if selected() != "op:"+second {
		t.Fatal("setup")
	}
	f.submit("dev", "SELECT 3")
	f.core.Pair("fpX", []byte(`{"name_hint":"new"}`), "127.0.0.1:9")
	// An alarm goes to the top, above the cursor.
	behave = lost
	first := strings.TrimPrefix(f.tasks[0].key(), "op:")
	f.core.Approve(first, ops.Hold)
	f.settled(first)
	if selected() != "op:"+second {
		t.Fatal("the cursor moved to another task")
	}
	f.keys("enter")
	f.wants("SELECT 2")
	f.submit("dev", "SELECT 4")
	f.wants("SELECT 2")
	f.keys("esc")
	if selected() != "op:"+second {
		t.Fatal("going back lost the selection")
	}
	// Dealt with, it hands the cursor to the task that takes its place.
	f.keys("enter", "x", "enter")
	if r := f.rows()[f.sel]; r.kind != rowApprove || r.item.Op.SQL != "SELECT 3" {
		t.Fatalf("%+v", r)
	}
}

func TestNothingOpensByItself(t *testing.T) {
	f := newFixture(t)
	f.core.Pair("fpX", []byte(`{"name_hint":"new one"}`), "127.0.0.1:9")
	f.refresh()
	f.keys("enter", "p")
	if f.over != ovPair || f.pair.name.Value() != "new one" {
		t.Fatal("setup")
	}
	behave = lost
	tok := f.submit("dev", "SELECT 1")
	f.core.Approve(tok, ops.Hold)
	f.settled(tok)
	f.update(tickMsg(time.Now()))
	if f.typeText("q") || f.over != ovPair || f.pair.name.Value() != "new oneq" {
		t.Fatalf("the form lost its place: %v %q", f.over, f.pair.name.Value())
	}
}

func TestTitleAndCounts(t *testing.T) {
	f := newFixture(t)
	if f.windowTitle() != "sql-pending" {
		t.Fatal(f.windowTitle())
	}
	f.wants("all clear")
	f.submit("dev", "SELECT 1")
	f.core.Pair("fpX", []byte(`{"name_hint":"new"}`), "127.0.0.1:9")
	f.refresh()
	if f.windowTitle() != "(2) sql-pending" {
		t.Fatal(f.windowTitle())
	}
	f.wants("2 to do", "APPROVE", "PAIR", "“new”")
}

func TestATinyTerminalDecidesNothing(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "SELECT 1")
	f.keys("enter", "r")
	f.update(tea.WindowSizeMsg{Width: 30, Height: 8})
	f.keys("y")
	if f.state(tok).State != ops.AwaitingDecision {
		t.Fatal("approved unseen")
	}
}

// ---- Pairing and setup ----

func TestPairing(t *testing.T) {
	f := newFixture(t)
	f.core.Pair("sha256//abc", []byte(`{"name_hint":"reports"}`), "127.0.0.1:9")
	f.refresh()
	f.keys("enter")
	f.wants("“reports”", "sha256//abc", "the name it gave itself")
	f.keys("p", "tab", "tab", " ", "d", "enter")
	a := f.core.Snapshot().Agents["sha256//abc"]
	if a.Name != "reports" || len(a.Targets) != 1 || a.Targets[0] != "replica-app" || a.DefaultTarget != "replica-app" {
		t.Fatalf("%+v", a)
	}

	f.core.Pair("sha256//def", []byte(`{"name_hint":"spam"}`), "127.0.0.1:9")
	f.refresh()
	f.keys("enter", "b", "y")
	if b := f.core.Snapshot().Blocked; len(b) != 1 || b[0] != "sha256//def" {
		t.Fatalf("%v", b)
	}
	f.keys("tab")
	f.wants("1 blocked key")
	f.keys("down", "down", "enter")
	f.wants("sha256//def")
	f.keys("u", "y")
	if len(f.core.Snapshot().Blocked) != 0 {
		t.Fatal("still blocked")
	}
}

func TestSetupChangesAnAgent(t *testing.T) {
	f := newFixture(t)
	f.keys("tab")
	f.wants("agent", "●", "targets · config.toml", "press y; writes, type its name", "type replica")
	f.keys("enter", "n")
	if f.typeText("q2") {
		t.Fatal("typing a name quit")
	}
	f.keys("enter")
	if a := f.core.Snapshot().Agents["fp"]; a.Name != "agentq2" {
		t.Fatalf("%+v", a)
	}
	f.keys("e", " ", "enter")
	if a := f.core.Snapshot().Agents["fp"]; len(a.Targets) != 1 || a.Targets[0] != "replica-app" || a.DefaultTarget != "" {
		t.Fatalf("%+v", a)
	}
	f.keys("u", "y")
	if len(f.core.Snapshot().Agents) != 0 || f.screen != scrSetup {
		t.Fatal("not unpaired")
	}
	f.keys("down", "enter")
	f.wants("PROD REPLICA app", "READ-ONLY", "u@h:1/s", "/opt/fake", "Session setting only.")
}

func TestEditingAgentWithNoTargetsDoesNotPanic(t *testing.T) {
	f := newFixture(t)
	f.reopen("")
	f.openPair("fp", "agent", nil, "", true)
	f.keys(" ", "x", "d", "q", "down", "up", " ")
	f.View()
}

// ---- Drawing ----

// tour visits every screen, naming each.
func tour(t *testing.T, visit func(name string, wrong bool, f *fixture)) {
	f := newFixture(t)
	show := func(name string) { t.Helper(); visit(name, false, f) }
	show("empty list")
	read := f.submit("replica-app", "SELECT u.name, COUNT(*) AS orders FROM users u JOIN orders o ON o.user_id = u.id GROUP BY u.id ORDER BY orders DESC LIMIT 5")
	write := f.submit("dev", "UPDATE users\nSET is_active = 0; DELETE FROM t; SET x = 1; COMMIT; SELECT 1 /*! , 2 */ INTO OUTFILE 'x'; DROP TABLE t")
	f.core.Pair("sha256//EXAMPLEq3vN0x8mR5kT1yZc7LwPfUe2sBhDa9Go=", []byte(`{"name_hint":"reports\u001b[31m\u202e"}`), "127.0.0.1:9")
	f.refresh()
	show("list")
	f.goTask(read)
	f.keys("i")
	show("read")
	f.keys("r", "nope", "enter")
	show("wrong word")
	f.keys("esc")
	f.goTask(write)
	f.keys("i")
	show("write")
	f.keys("r", "pla")
	show("confirm a write")
	f.keys("esc", "x")
	show("reject")
	f.keys("enter")
	show("rejected on the list")
	f.goTask(write)
	show("rejected")
	f.keys("?")
	show("help")
	f.keys("x")
	f.goTo(scrList)
	f.selectRow(1)
	f.keys("enter")
	show("pairing")
	f.keys("p")
	show("pair form")
	f.keys("tab")
	show("pair form, targets")
	f.keys("esc", "b")
	show("block")
	f.keys("y")

	res := f.held("SELECT 1")
	show("loading")
	f.load()
	f.keys("i")
	show("result")
	f.keys("o")
	show("outcome only")
	f.keys("y")
	f.goTask(res)
	f.load()
	show("ran, outcome only")
	behave = okWrite
	f.held("UPDATE t SET a = 1")
	show("write result")
	f.keys("s")
	behave = sqlError
	f.held("SELECT 1")
	show("SQL error")
	f.keys("s")
	behave = refused
	ref := f.submit("dev", "SELECT 1")
	f.goTask(ref)
	f.keys("r", "y")
	f.settled(ref)
	show("not sent")
	behave = nil
	run := f.submit("dev", "SELECT 1")
	f.goTask(run)
	f.keys("r", "y")
	show("running")
	wait := f.submit("dev", "SELECT 2")
	f.goTask(wait)
	f.keys("r", "y")
	show("waiting")
	f.keys("esc")
	show("list with runs")
	f.keys("q")
	show("quit")
	f.keys("esc", "tab")
	show("setup")
	f.keys("enter")
	show("agent")
	f.keys("n")
	show("rename")
	f.keys("esc", "u")
	show("unpair")
	f.keys("esc", "esc")
	f.goTo(scrBlocked)
	show("blocked")
	f.goTo(scrTarget)
	f.target = "replica-app"
	show("target")

	behave = lost
	lastRun.done <- *lost(transport.Request{}, nil)
	f.settled(run)
	f.settled(wait)
	f.goTo(scrList)
	visit("list with an alarm", true, f)
	f.goTask(run)
	visit("alarm", true, f)
	os.RemoveAll(filepath.Join(f.home, ops.AuditFile))
	os.Mkdir(filepath.Join(f.home, ops.AuditFile), 0o700)
	f.core.Submit("fp", []byte(`{"why":"w","sql":"SELECT 1"}`), "")
	f.refresh()
	f.goTo(scrProblems)
	visit("problems", true, f)
}

func TestEveryScreenFits(t *testing.T) {
	tour(t, func(name string, _ bool, f *fixture) {
		for _, size := range [][2]int{{80, 24}, {96, 30}, {60, 16}, {200, 50}} {
			f.update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			lines := strings.Split(f.View(), "\n")
			if len(lines) != size[1] {
				t.Errorf("%s at %v: %d lines", name, size, len(lines))
			}
			for _, l := range lines {
				if w := lipgloss.Width(l); w != size[0] {
					t.Errorf("%s at %v: a line is %d wide: %q", name, size, w, ansi.Strip(l))
				}
				if strings.ContainsAny(ansi.Strip(l), "\x1b\u202e") {
					t.Errorf("%s: raw control characters on screen", name)
				}
			}
		}
		f.update(tea.WindowSizeMsg{Width: 80, Height: 24})
	})
}

var sgr = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// reds finds text drawn in, or on, red.
func reds(view string) bool {
	red := func(hex string) bool {
		var r, g, b int
		fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b)
		return r > 100 && 10*r > 16*max(g, b)
	}
	for _, m := range sgr.FindAllStringSubmatch(view, -1) {
		p := strings.Split(m[1], ";")
		for i := 0; i < len(p); i++ {
			n, _ := strconv.Atoi(p[i])
			switch {
			case (n == 38 || n == 48) && i+2 < len(p) && p[i+1] == "5":
				c, _ := strconv.Atoi(p[i+2])
				if red(termenv.ConvertToRGB(termenv.ANSI256Color(c)).Hex()) {
					return true
				}
				i += 2
			case (n == 38 || n == 48) && i+4 < len(p) && p[i+1] == "2":
				r, _ := strconv.Atoi(p[i+2])
				g, _ := strconv.Atoi(p[i+3])
				b, _ := strconv.Atoi(p[i+4])
				if red(fmt.Sprintf("#%02x%02x%02x", r, g, b)) {
					return true
				}
				i += 4
			case n == 31 || n == 41 || n == 91 || n == 101:
				return true
			}
		}
	}
	return false
}

func TestOnlyWhatWentWrongIsRed(t *testing.T) {
	defer lipgloss.SetColorProfile(termenv.ANSI256)
	tour(t, func(name string, wrong bool, f *fixture) {
		for _, p := range []termenv.Profile{termenv.TrueColor, termenv.ANSI256, termenv.ANSI} {
			lipgloss.SetColorProfile(p)
			if got := reds(f.View()); got != wrong {
				t.Errorf("%s, %s: red is %v", name, p.Name(), got)
			}
		}
	})
}

func TestScreensReadWithoutColour(t *testing.T) {
	defer lipgloss.SetColorProfile(termenv.ANSI256)
	lipgloss.SetColorProfile(termenv.Ascii)
	f := newFixture(t)
	tok := f.submit("dev", "UPDATE t SET a = 1")
	f.wants("▶ APPROVE", "⚠ WRITE")
	f.goTask(tok)
	f.wants("⚠ CAN WRITE", "⚠ WRITE   ⚠ NO WHERE   every row", "SQL", " r  Run")
	if strings.Contains(f.View(), "\x1b") {
		t.Fatal("styling without colour")
	}
}

// A huge request is shown whole: every line can be reached.
func TestLongSQLScrollsToItsEnd(t *testing.T) {
	f := newFixture(t)
	var sql strings.Builder
	sql.WriteString("SELECT 0")
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&sql, ",\n  %d AS c%d", i, i)
	}
	f.submit("dev", sql.String())
	f.keys("enter")
	f.wants("more lines")
	seen := map[string]bool{}
	for i := 0; i < 40; i++ {
		for _, l := range strings.Split(f.screenText(), "\n") {
			seen[strings.TrimSpace(l)] = true
		}
		f.keys(" ")
	}
	for i := 1; i < 300; i++ {
		if !seen[fmt.Sprintf("%d AS c%d,", i, i)] {
			t.Fatalf("column %d never shown", i)
		}
	}
	f.wants("300 AS c300")
}

func TestRowsScrollToTheEnd(t *testing.T) {
	f := newFixture(t)
	behave = func(req transport.Request, sink transport.Sink) *transport.Outcome {
		sink.ResultSet([]transport.Value{{S: "v"}, {S: "wide"}})
		for i := 0; i < 100; i++ {
			sink.Row([]transport.Value{{S: fmt.Sprintf("row-%d", i)}, {S: strings.Repeat("x", 200) + "END"}})
		}
		return okWrite(req, sink)
	}
	f.held("SELECT 1")
	f.load()
	f.view.note = "cut"
	f.keys("G")
	f.wants("row-99", "not sent to agent yet")
	for i := 0; i < 40; i++ {
		f.keys("right")
	}
	f.wants("END")
	f.keys("g")
	f.wants("row-0", "cut")
}

func TestTheViewerStopsAtItsLimit(t *testing.T) {
	f := newFixture(t)
	behave = func(req transport.Request, sink transport.Sink) *transport.Outcome {
		sink.ResultSet([]transport.Value{{S: "v"}})
		for i := 0; i < 100; i++ {
			sink.Row([]transport.Value{{S: strings.Repeat("\x01é", 50)}})
		}
		return okWrite(req, sink)
	}
	tok := f.held("SELECT 1")
	for limit := 0; limit < 6000; limit += 611 {
		v := readRows(tok, f.core.Store().SpoolPath(tok), "out", limit)().(viewerMsg).v
		size := 0
		for _, l := range v.lines {
			size += len(l.text) + 4*len(l.esc) + vlineOverhead
		}
		if v.err != nil || v.note == "" || size > limit+vlineOverhead {
			t.Fatalf("limit %d: %d bytes, note %q, err %v", limit, size, v.note, v.err)
		}
	}
}

func TestWrapKeepsEveryCharacter(t *testing.T) {
	alphabet := []rune("ab c\n\t\x1b\u202e\u00e9漢字🙂;'\x9b")
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 500; i++ {
		var b strings.Builder
		for j := r.Intn(200); j > 0; j-- {
			b.WriteRune(alphabet[r.Intn(len(alphabet))])
		}
		in := b.String()
		width := 1 + r.Intn(30)
		var got strings.Builder
		for _, l := range wrapWords(esc(in, escape.Layout, plain), width) {
			s := ansi.Strip(render(l))
			if w := lipgloss.Width(s); w > width && !(width == 1 && w == 2) {
				t.Fatalf("line %q is %d wide, limit %d", s, w, width)
			}
			got.WriteString(s)
		}
		want := strings.ReplaceAll(escape.String(in, escape.Layout), "\n", "")
		if got.String() != want {
			t.Fatalf("wrapping changed the text:\n got %q\nwant %q", got.String(), want)
		}
	}
}

func TestWrapBreaksAtWords(t *testing.T) {
	lines, carried := wrapMarked(text("SELECT alpha, beta\n    FROM averyverylongname", plain), 14)
	var got []string
	for i, l := range lines {
		got = append(got, fmt.Sprintf("%v %s", carried[i], render(l)))
	}
	want := "false SELECT alpha, |true beta|false     FROM |true averyverylongn|true ame"
	if s := strings.Join(got, "|"); s != want {
		t.Fatalf("\n got %s\nwant %s", s, want)
	}
}

func TestEscapesAreDrawnDistinctly(t *testing.T) {
	out := render(esc("a\x1bb", escape.Inline, plain))
	if !strings.Contains(out, "\x1b[7m^[") {
		t.Fatalf("escape not in reverse video: %q", out)
	}
	if strings.Contains(ansi.Strip(out), "\x1b") {
		t.Fatal("raw ESC reached the screen")
	}
	lit := render(esc(`a\x9b`, escape.Inline, plain))
	if strings.Contains(lit, "\x1b[7m") {
		t.Fatalf("literal backslash text styled as an escape: %q", lit)
	}
	for _, s := range paint(esc("a\x1bb", escape.Inline, plain), wellBack, wellText) {
		if s.style.GetReverse() != (s.text == "^[") {
			t.Fatalf("a well lost the difference: %+v", s)
		}
	}
}

// compact turns text into a viewer line, as readRows does.
func compact(s string) vline {
	var l vline
	for _, sg := range escape.Segments(s, escape.Inline) {
		if sg.Escape {
			l.esc = append(l.esc, uint32(len(l.text)), uint32(len(l.text)+len(sg.Text)))
		}
		l.text += sg.Text
	}
	return l
}

// slice renders columns [left, left+width) of s the slow, obvious way.
func slice(s string, left, width int) string {
	var b strings.Builder
	col := 0
	for _, sg := range esc(s, escape.Inline, plain) {
		var piece strings.Builder
		for _, r := range sg.text {
			w := runewidth.RuneWidth(r)
			if col >= left && col+w <= left+width {
				piece.WriteRune(r)
			}
			col += w
		}
		if piece.Len() > 0 {
			b.WriteString(sg.style.Render(piece.String()))
		}
		if col >= left+width {
			break
		}
	}
	return b.String()
}

func TestVisibleMatchesSlicedSegments(t *testing.T) {
	s := "ab\x1bcd漢字\u202eef ghi\x9bjk"
	l := compact(s)
	for left := 0; left < 20; left++ {
		for width := 1; width < 12; width++ {
			if got, want := l.visible(left, width, plain), slice(s, left, width); got != want {
				t.Fatalf("left %d width %d:\n got %q\nwant %q", left, width, got, want)
			}
		}
	}
}

// ---- Keys that were meant for another screen ----

func TestAReasonBeingTypedNeverSharesOrCancels(t *testing.T) {
	f := newFixture(t)
	behave = nil
	f.submit("dev", "SELECT 1")
	second := f.submit("dev", "SELECT 2")
	f.keys("enter", "r", "y")
	f.goTask(second)
	f.keys("r", "y") // waits for a slot
	f.keys("x")
	f.keys("n", "o")
	// The first run ends, so this one starts and then finishes, mid-word.
	first := lastRun
	first.done <- *refused(transport.Request{}, nil)
	for i := 0; i < 500 && f.state(second).State != ops.Running; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	run := lastRun
	f.refresh()
	if f.over != ovNone {
		t.Fatal("the reject dialog outlived its request")
	}
	for _, k := range []string{"s", "esc", "o", "y", "s"} {
		f.press(keyMsg(k))
		f.at = f.at.Add(200 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if run.cancelled.Load() || f.screen != scrTask || f.over != ovNone {
		t.Fatalf("typing reached the task: cancelled %v, screen %v, overlay %v", run.cancelled.Load(), f.screen, f.over)
	}
	run.done <- *refused(transport.Request{}, nil)
	f.settled(second)
}

func TestShareNeedsTheRowsOnScreen(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.load()
	f.Update(tea.WindowSizeMsg{Width: 80, Height: 16})
	f.keys("i") // details push the rows down
	if _, top, avail, _ := f.layout(); len(f.page().body) < top+avail {
		t.Skip("the rows still fit under the details")
	}
	f.keys("s")
	if st := f.state(tok); st.State != ops.Held {
		t.Fatal("rows were shared while off screen")
	}
	f.wants("Press s again")
	f.press(keyMsg("s")) // still held down
	if st := f.state(tok); st.State != ops.Held {
		t.Fatal("a held s shared them")
	}
	f.keys("s")
	if st := f.state(tok); st.State != ops.Done {
		t.Fatalf("%+v", st)
	}
}

func TestAHeldKeyIsNotTextForTheFieldItOpened(t *testing.T) {
	f := newFixture(t)
	f.submit("dev", "SELECT 1")
	f.keys("enter", "x", "x", "x")
	if got := f.reject.Value(); got != "" {
		t.Fatalf("the held key was typed: %q", got)
	}
	f.keys("x")
	if got := f.reject.Value(); got != "x" {
		t.Fatalf("x could not be typed after a pause: %q", got)
	}
}

func TestTheRequestIsLaidOutAsLabelledRows(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("dev", "UPDATE t SET a = 1")
	f.goTask(tok)
	f.wants("APPROVE", "Agent   agent", "Reason  “because”", "Target  ▌ dev", "Flags    ⚠ WRITE", "every row")
	other := f.submit("dev", "SELECT 1")
	f.goTask(other)
	f.wants("Flags    READ")
}

func TestExport(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.load()
	f.at = f.at.Add(time.Second)
	cmd := f.press(keyMsg("e"))
	if cmd == nil {
		t.Fatal("e did nothing on a result")
	}
	f.update(cmd())
	if st := f.state(tok); st.State != ops.Held {
		t.Fatalf("exporting changed the request: %+v", st)
	}
	files, _ := filepath.Glob(filepath.Join(f.home, ops.ExportsDir, "*.csv"))
	if len(files) != 1 || !strings.Contains(f.status, "Exported to") {
		t.Fatalf("%v %q", files, f.status)
	}
	// Shared results can be exported too.
	f.keys("s")
	f.goTask(tok)
	if f.keys("e"); !strings.Contains(f.status, "Exporting") {
		t.Fatalf("no export of a shared result: %q", f.status)
	}
}

func TestTheCursorPrefersSomethingToDo(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.load()
	f.keys("s") // back on the list, on the finished row
	next := f.submit("dev", "SELECT 2")
	if f.key != "op:"+next {
		t.Fatalf("the cursor stayed on %q (finished %s)", f.key, tok)
	}
	// With tasks already waiting, an arrival moves nothing.
	f.submit("dev", "SELECT 3")
	if f.key != "op:"+next {
		t.Fatal("an arrival moved the cursor")
	}
}

func TestShareNeedsARowNotJustTheHeadings(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.load()
	f.Update(tea.WindowSizeMsg{Width: 80, Height: 16})
	f.keys("i")
	p, _, avail, _ := f.layout()
	if p.size() <= avail {
		t.Skip("everything fits")
	}
	// Scroll so that only the column headings and their rule show.
	f.scroll = len(p.body) + 2 - avail
	f.keys("s")
	if st := f.state(tok); st.State != ops.Held {
		t.Fatal("rows were shared with only their headings on screen")
	}
}

func TestAHeldRIsNotTheConfirmWord(t *testing.T) {
	f := newFixture(t)
	f.reopen(strings.Replace(testConfig, `confirm = "key"`, `confirm = "word:rr"`, 1))
	f.core.PairAgent("fp", "agent", []string{"dev", "replica-app"}, "dev")
	f.refresh()
	tok := f.submit("dev", "SELECT 1")
	f.keys("enter", "r", "r", "r", "enter")
	if st := f.state(tok); st.State != ops.AwaitingDecision {
		t.Fatalf("holding r ran it: %v", st.State)
	}
	f.keys("esc", "r")
	f.press(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("rr")}) // repeats, merged
	f.press(keyMsg("enter"))
	if st := f.state(tok); st.State != ops.AwaitingDecision {
		t.Fatalf("merged repeats of r ran it: %v", st.State)
	}
}

func TestShareNeedsValuesNotAnEmptyFirstResult(t *testing.T) {
	v := &viewer{first: 6, lines: make([]vline, 9), data: []bool{false, false, false, false, false, false, true, true, false}}
	// Rows start at page line 10. Three lines show: heading, rule, "(0 rows)".
	if v.rowShown(10, 10, 3) {
		t.Fatal("an empty first result counted as having seen the rows")
	}
	if !v.rowShown(10, 14, 3) || !v.rowShown(10, 17, 5) {
		t.Fatal("a row on screen did not count")
	}
	if none := (&viewer{first: -1, lines: make([]vline, 3), data: make([]bool, 3)}); !none.rowShown(10, 8, 3) || none.rowShown(10, 0, 5) || none.rowShown(10, 20, 5) {
		t.Fatal("a result with no rows: wrong")
	}
}

func TestShareNeedsTheRowsUnscrolledSideways(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.load()
	f.left = 8
	f.keys("s")
	if st := f.state(tok); st.State != ops.Held || f.left != 0 {
		t.Fatalf("shared while scrolled sideways: %v, left %d", st.State, f.left)
	}
	f.keys("s")
	if st := f.state(tok); st.State != ops.Done {
		t.Fatalf("%+v", st)
	}
}

func TestAWordStartingWithRCanBeTypedAtOnce(t *testing.T) {
	f := newFixture(t)
	tok := f.submit("replica-app", "SELECT 1")
	f.keys("enter", "r")
	f.typeText("replica")
	f.press(keyMsg("enter"))
	if st := f.state(tok); st.State == ops.AwaitingDecision {
		t.Fatalf("typing replica straight after r did not run it: %q", f.dlg.input.Value())
	}
}

func TestTheKeyThatClosesHelpSharesNothing(t *testing.T) {
	f := newFixture(t)
	tok := f.held("SELECT 1")
	f.keys("?")
	f.press(keyMsg("s")) // closes help
	f.press(keyMsg("s")) // still held
	if st := f.state(tok); st.State != ops.Held {
		t.Fatalf("a key held to close help shared the rows: %v", st.State)
	}
}

func TestRowsThatCouldNotBeShownAreNotShared(t *testing.T) {
	v := &viewer{first: -1, note: "cut", lines: make([]vline, 3), data: make([]bool, 3)}
	if v.rowShown(10, 10, 20) {
		t.Fatal("a result cut off before its first row counted as empty")
	}
}
