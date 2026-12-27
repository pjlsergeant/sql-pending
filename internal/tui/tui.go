// Package tui is the approver's terminal (spec §9): a list of tasks, one screen per
// task, setup behind Tab, the bell and the notify command.
package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/ops"
)

// Info is what the TUI shows about its instance.
type Info struct {
	Home              string
	Listen            string
	ServerFingerprint string
	// Notes are startup recommendations, e.g. read-only targets without
	// read-only credentials.
	Notes []string
}

type screen int

const (
	scrList screen = iota
	scrTask
	scrProblems
	scrSetup
	scrAgent
	scrBlocked
	scrTarget
)

// overlay is what has the keyboard instead of the screen.
type overlay int

const (
	ovNone overlay = iota
	ovConfirm
	ovReject
	ovPair
	ovRename
	ovHelp
)

type rowKind int

const (
	rowProblems rowKind = iota
	rowAlarm            // may have run, not marked as seen
	rowApprove
	rowShare
	rowPair
	rowRunning
	rowWaiting // approved, no free slot yet
	rowDone
)

// row is one line of the front screen.
type row struct {
	kind rowKind
	item ops.Item
	pair agents.PairRequest
	at   time.Time // when it arrived: rows keep this order whatever happens to them
}

// key identifies a row. The cursor follows keys, never positions.
func (r row) key() string {
	switch r.kind {
	case rowProblems:
		return "problems"
	case rowPair:
		return "pair:" + r.pair.Fingerprint
	}
	return "op:" + r.item.Op.Token
}

// needsApprover: rows counted in the header and the window title.
func (r row) needsApprover() bool {
	switch r.kind {
	case rowAlarm, rowApprove, rowShare, rowPair:
		return true
	}
	return false
}

// confirm is a yes/no or typed-word dialog bound to one subject.
type confirm struct {
	action string // ops.Hold, withhold, dismiss, unpair, block, unblock, quit
	token  string // operation, when the action is about one
	fp     string // fingerprint, for pairing actions
	word   string // the word to type; "" means press y
	yes    string // what y or Enter does, for the footer
	title  string
	chips  line
	note   line // beside the chips, or under them if there is no room
	body   []line
	input  textinput.Model
	wrong  bool // the last word typed was wrong
}

type pairForm struct {
	fp       string
	existing bool
	name     textinput.Model
	targets  []string
	checked  map[string]bool
	def      string
	focus    int // 0: name; i>0: targets[i-1]
}

// Model is the Bubble Tea model.
type Model struct {
	core *ops.Core
	cfg  *config.Config
	info Info
	now  func() time.Time

	snap  ops.Snapshot
	tasks []row
	done  []row // newest first
	sel   int   // into tasks, then done
	key   string

	width, height int
	screen        screen
	over          overlay
	scroll, left  int

	open      string    // key of the task on scrTask
	shown     string    // the state it was last shown in
	quiet     time.Time // keys are ignored until then: see hush
	opener    string    // the key that just opened a text field
	openedAt  time.Time
	details   bool
	cancelled string // token of the run whose cancel was requested

	setupKey   string // selected setup row
	agentFP    string // on scrAgent
	target     string // on scrTarget
	blockedSel string

	dlg         *confirm
	reject      textinput.Model
	rejectToken string
	pair        *pairForm
	rename      textinput.Model

	view      *viewer // rows of the open task
	loading   bool    // one load at a time
	todo      tea.Cmd // work a key started, for press to hand back
	exporting bool    // one export at a time
	sql       sqlCache

	status    string
	statusBad bool
	title     string
	frame     int
}

type changedMsg struct{}
type alertsMsg []ops.Alert
type tickMsg time.Time
type notifyDoneMsg struct{ err error }

// New builds the model.
func New(core *ops.Core, info Info) *Model {
	m := &Model{core: core, cfg: core.Config(), info: info, now: time.Now}
	m.refresh()
	return m
}

func (m *Model) waitChanged() tea.Cmd {
	return func() tea.Msg { <-m.core.Changed(); return changedMsg{} }
}

func (m *Model) waitAlert() tea.Cmd {
	return func() tea.Msg { <-m.core.AlertReady(); return alertsMsg(m.core.TakeAlerts()) }
}

func tick() tea.Cmd {
	return tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// Init starts the listeners.
func (m *Model) Init() tea.Cmd {
	return tea.Batch(m.waitChanged(), m.waitAlert(), tick(), m.titleCmd())
}

// count is how many tasks need the approver, and whether one is a run that may
// have run.
func (m *Model) count() (n int, alarm bool) {
	for _, r := range m.tasks {
		if r.needsApprover() {
			n++
		}
		alarm = alarm || r.kind == rowAlarm
	}
	return n, alarm
}

func (m *Model) windowTitle() string {
	n, alarm := m.count()
	switch {
	case alarm:
		return "⚠ sql-pending"
	case n > 0:
		return fmt.Sprintf("(%d) sql-pending", n)
	}
	return "sql-pending"
}

func (m *Model) titleCmd() tea.Cmd {
	t := m.windowTitle()
	if t == m.title {
		return nil
	}
	m.title = t
	return tea.SetWindowTitle(t)
}

// maxDone is how many finished requests the front screen lists.
const maxDone = 20

// refresh re-reads the core and keeps the cursor and dialogs honest. It
// never opens or closes a screen while a dialog or a text field is in use,
// except one whose request has moved on.
func (m *Model) refresh() {
	m.snap = m.core.Snapshot()
	var alarms, tasks, done []row
	for _, it := range m.snap.Items {
		r := row{item: it, at: it.Op.ReceivedAt}
		switch {
		case it.St.NeedsAck():
			r.kind = rowAlarm
			alarms = append(alarms, r)
			continue
		case it.St.State == ops.AwaitingDecision:
			r.kind = rowApprove
		case it.St.State == ops.AwaitingDispatch:
			r.kind = rowWaiting
		case it.St.State == ops.Running:
			r.kind = rowRunning
		case it.St.State == ops.Held:
			r.kind = rowShare
		default:
			r.kind = rowDone
			done = append(done, r)
			continue
		}
		tasks = append(tasks, r)
	}
	for _, p := range m.snap.Pairing {
		tasks = append(tasks, row{kind: rowPair, pair: p, at: p.FirstSeen})
	}
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].at.Before(tasks[j].at) })
	sort.SliceStable(done, func(i, j int) bool { return finishedAt(done[i].item).After(finishedAt(done[j].item)) })
	m.done = done[:min(len(done), maxDone)]
	had := len(m.tasks)
	m.tasks = nil
	if len(m.snap.Problems) > 0 {
		m.tasks = append(m.tasks, row{kind: rowProblems})
	}
	m.tasks = append(append(m.tasks, alarms...), tasks...)
	m.follow()
	if had == 0 && len(m.tasks) > 0 {
		// The cursor was resting on finished work, or on nothing: the first
		// thing to do gets it. Enter on a finished row decides nothing, so
		// moving it from there is safe.
		m.selectRow(0)
	}

	// A dialog bound to an operation closes if the operation moved on.
	if m.over == ovConfirm && m.dlg.token != "" {
		want := ops.AwaitingDecision
		switch m.dlg.action {
		case "withhold":
			want = ops.Held
		case "cancel":
			want = ops.Running
		}
		if st := m.stateOf(m.dlg.token); st != want {
			m.over, m.dlg = ovNone, nil
			m.hush()
			m.setStatus(true, "That request is now %s; nothing was done.", stateText(st))
		}
	}
	if m.over == ovReject {
		if st := m.stateOf(m.rejectToken); st != ops.AwaitingDecision && st != ops.AwaitingDispatch {
			m.over = ovNone
			m.hush()
			m.setStatus(true, "That request is now %s; it was not rejected.", stateText(st))
		}
	}

	// The open task stays open whatever happens to it, showing its new state.
	if m.screen == scrTask {
		if it, ok := m.openItem(); ok {
			if it.St.State != m.shown {
				m.shown, m.scroll, m.left = it.St.State, 0, 0
				if it.St.State == ops.Held {
					m.details = false // the result goes at the top, in view
				}
				// Keys on their way to the old screen must not land on this
				// one, and help would hide that it changed.
				if m.over == ovHelp {
					m.over = ovNone
				}
				m.hush()
			}
		} else if _, ok := m.openPairing(); !ok && m.over == ovNone {
			m.screen = scrList
			m.setStatus(true, "That task is gone.")
		}
	}
}

// rows is the front screen's rows, top to bottom.
func (m *Model) rows() []row { return append(append([]row{}, m.tasks...), m.done...) }

// follow puts the cursor back on the row it was on. If that is gone, the
// row that took its place gets it.
func (m *Model) follow() {
	rows := m.rows()
	for i, r := range rows {
		if r.key() == m.key {
			m.sel = i
			return
		}
	}
	m.selectRow(m.sel)
}

func (m *Model) selectRow(i int) {
	rows := m.rows()
	m.sel, m.key = max(min(i, len(rows)-1), 0), ""
	if len(rows) > 0 {
		m.key = rows[m.sel].key()
	}
}

func finishedAt(it ops.Item) time.Time {
	if it.St.FinishedAt != nil {
		return *it.St.FinishedAt
	}
	return it.Op.ReceivedAt
}

func (m *Model) stateOf(token string) string {
	for _, it := range m.snap.Items {
		if it.Op.Token == token {
			return it.St.State
		}
	}
	return "gone"
}

func stateText(st string) string { return strings.ReplaceAll(st, "_", " ") }

// openItem is the operation on the task screen.
func (m *Model) openItem() (ops.Item, bool) {
	if m.screen == scrTask {
		for _, it := range m.snap.Items {
			if m.open == "op:"+it.Op.Token {
				return it, true
			}
		}
	}
	return ops.Item{}, false
}

func (m *Model) openPairing() (agents.PairRequest, bool) {
	if m.screen == scrTask {
		for _, p := range m.snap.Pairing {
			if m.open == "pair:"+p.Fingerprint {
				return p, true
			}
		}
	}
	return agents.PairRequest{}, false
}

func (m *Model) setStatus(bad bool, format string, a ...any) {
	m.status = fmt.Sprintf(format, a...)
	m.statusBad = bad
}

// hush ignores keys until the approver has stopped pressing them for a moment. It is
// called whenever the screen changes without them asking: what they were typing
// was meant for what was there before.
func (m *Model) hush() { m.quiet = m.now().Add(settle) }

// goTo changes screen.
func (m *Model) goTo(s screen) {
	m.screen, m.scroll, m.left, m.details, m.view = s, 0, 0, false, nil
}

func (m *Model) openRow(r row) {
	if r.kind == rowProblems {
		m.goTo(scrProblems)
		return
	}
	m.goTo(scrTask)
	m.open, m.shown = r.key(), r.item.St.State
	if r.kind == rowAlarm {
		m.hush() // the Enter that opened it, still held, must not dismiss it
	}
}

// nextTask goes back to the list after the open task was dealt with, with
// the cursor on the task that took its place.
func (m *Model) nextTask() {
	at := 0
	for i, r := range m.tasks {
		if r.key() == m.open {
			at = i
		}
	}
	m.goTo(scrList)
	m.refresh()
	m.selectRow(max(min(at, len(m.tasks)-1), 0))
}

// bells rings once per new request or pairing request.
func bells(n int) tea.Cmd {
	return func() tea.Msg {
		os.Stdout.Write([]byte(strings.Repeat("\a", n)))
		return nil
	}
}

// notify runs notify_command with a short message: never SQL, why, name
// hints or results.
func (m *Model) notify(a ops.Alert) tea.Cmd {
	argv := m.cfg.NotifyCommand
	if len(argv) == 0 {
		return nil
	}
	msg := fmt.Sprintf("sql-pending %s: new pairing request", m.info.Home)
	if a.Kind == "request" {
		msg = fmt.Sprintf("sql-pending %s: new request from %s for %s (%s)", m.info.Home, a.Agent, a.Target, a.Token[:8])
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdin = strings.NewReader(msg + "\n")
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		cmd.WaitDelay = time.Second
		return notifyDoneMsg{cmd.Run()}
	}
}

// Update handles messages.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	return m, tea.Batch(cmd, m.loadRows(), m.titleCmd())
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		was := m.width > 0 && m.tooSmall() // not the first size it is told
		m.width, m.height = msg.Width, msg.Height
		if was && !m.tooSmall() {
			m.hush()
		}
	case changedMsg:
		m.refresh()
		return m.waitChanged()
	case alertsMsg:
		cmds := []tea.Cmd{m.waitAlert()}
		if len(msg) > 0 {
			cmds = append(cmds, bells(len(msg)))
		}
		for _, a := range msg {
			cmds = append(cmds, m.notify(a))
		}
		return tea.Batch(cmds...)
	case notifyDoneMsg:
		if msg.err != nil {
			m.setStatus(true, "notify_command failed: %v", msg.err)
		}
	case tickMsg:
		m.frame++
		m.core.Tick()
		m.refresh()
		return tick()
	case viewerMsg:
		m.loading = false
		// A load for a task that isn't on screen any more is dropped.
		if it, ok := m.openItem(); ok && it.Op.Token == msg.v.token {
			m.view = msg.v
			if m.over == ovNone {
				m.hush() // a key held while they loaded is not a decision about them
			}
		}
	case exportMsg:
		m.exporting = false
		switch {
		case msg.err != nil:
			m.setStatus(true, "Not exported: %v", msg.err)
		case len(msg.files) == 1:
			m.setStatus(false, "Exported to %s", m.short(msg.files[0], len(" Exported to ")))
		default:
			m.setStatus(false, "Exported %d files to %s", len(msg.files), m.short(filepath.Dir(msg.files[0]), len(" Exported 99 files to ")))
		}
	case tea.KeyMsg:
		return m.press(msg)
	}
	return nil
}
