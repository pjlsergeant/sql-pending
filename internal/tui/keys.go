package tui

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/sqlscan"
)

// settle is how long a screen that asks for a key which can't be taken back
// must have been up before it takes one: a held key, or one meant for what
// was there before, doesn't count.
const settle = 700 * time.Millisecond

// keyName names a key for shortcuts. Text is never a shortcut: Bubble Tea
// merges fast typing into one message, so "enter" typed quickly arrives
// looking like the Enter key, and pastes arrive the same way.
func keyName(k tea.KeyMsg) string {
	if k.Type == tea.KeyRunes && (k.Paste || k.Alt || len(k.Runes) != 1) {
		return ""
	}
	return k.String()
}

func (m *Model) press(k tea.KeyMsg) tea.Cmd {
	name := keyName(k)
	if name == "ctrl+c" {
		return m.askQuit()
	}
	if m.tooSmall() {
		m.hush()
		return nil // nothing can be decided unseen
	}
	if m.now().Before(m.quiet) {
		m.hush()
		m.setStatus(true, "The screen changed, so that key was ignored. Pause, then press it again.")
		return nil
	}
	// The key that opened a text field, still held, is not text for it.
	if m.over == ovNone {
		m.opener = "" // the field it opened is gone
	}
	if m.opener != "" {
		// Repeats can arrive merged into one message.
		held := k.Type == tea.KeyRunes && len(k.Runes) > 0 && strings.Trim(string(k.Runes), m.opener) == ""
		if held && m.now().Sub(m.openedAt) < settle {
			m.openedAt = m.now()
			return nil
		}
		m.opener = ""
	}
	switch m.over {
	case ovConfirm:
		return m.confirmKey(k)
	case ovReject:
		return m.rejectKey(k)
	case ovPair:
		return m.pairKey(k)
	case ovRename:
		return m.renameKey(k)
	case ovHelp:
		m.over = ovNone
		m.hush() // the key that closes help, still held, is not a decision
		return nil
	}
	// A held j or k may arrive merged. Nothing else is worth unpicking:
	// text typed at the wrong moment must not become decisions.
	times := 1
	if k.Type == tea.KeyRunes && !k.Paste && !k.Alt && len(k.Runes) > 1 {
		if s := string(k.Runes); strings.Trim(s, "j") == "" || strings.Trim(s, "k") == "" {
			name, times = s[:1], len(s)
		}
	}
	m.status = ""
	if name == "?" {
		m.over = ovHelp
		return nil
	}
	var cmd tea.Cmd
	for ; times > 0; times-- {
		switch m.screen {
		case scrList:
			cmd = m.listKey(name)
		case scrTask:
			m.taskKey(name)
			cmd, m.todo = m.todo, nil
		case scrSetup:
			m.setupKeys(name)
		case scrAgent:
			m.agentKey(name)
		case scrBlocked:
			m.blockedKey(name)
		case scrTarget, scrProblems:
			back := scrSetup
			if m.screen == scrProblems {
				back = scrList
			}
			if name == "esc" || name == "tab" {
				m.goTo(back)
			} else {
				m.scrollKey(name)
			}
		}
	}
	return cmd
}

func (m *Model) askQuit() tea.Cmd {
	n := m.core.RunningCount()
	if n == 0 {
		return tea.Quit
	}
	m.openConfirm(&confirm{action: "quit", yes: "stop and quit", title: fmt.Sprintf("Quit with %d in flight?", n), body: []line{
		text("Quitting stops what is running. Each run is recorded as outcome unknown: it may have run.", plain)}})
	return nil
}

func (m *Model) listKey(name string) tea.Cmd {
	rows := m.rows()
	page := max(m.height/2, 1)
	switch name {
	case "q":
		return m.askQuit()
	case "tab":
		m.goTo(scrSetup)
	case "up", "k":
		m.selectRow(m.sel - 1)
	case "down", "j":
		m.selectRow(m.sel + 1)
	case "pgup", "ctrl+u":
		m.selectRow(m.sel - page)
	case "pgdown", " ", "ctrl+d":
		m.selectRow(m.sel + page)
	case "home", "g":
		m.selectRow(0)
	case "end", "G":
		m.selectRow(len(rows) - 1)
	case "enter":
		if m.sel < len(rows) {
			m.openRow(rows[m.sel])
		}
	}
	return nil
}

// scrollKey moves around a screen that is longer or wider than the terminal.
func (m *Model) scrollKey(name string) {
	_, _, avail, last := m.layout()
	// The offset may be stale: the terminal or the content can have changed.
	m.scroll = min(m.scroll, last)
	switch name {
	case "up", "k":
		m.scroll--
	case "down", "j":
		m.scroll++
	case "pgup", "ctrl+u":
		m.scroll -= avail
	case "pgdown", " ", "ctrl+d":
		m.scroll += avail
	case "home", "g":
		m.scroll, m.left = 0, 0
	case "end", "G":
		m.scroll = last
	case "left", "h":
		m.left -= 8
	case "right", "l":
		m.left += 8
	}
	m.scroll = max(min(m.scroll, last), 0)
	widest := 0
	if m.view != nil {
		widest = m.view.width
	}
	m.left = max(min(m.left, widest-(m.width-wellMargin)), 0)
}

func (m *Model) taskKey(name string) {
	if p, ok := m.openPairing(); ok {
		switch name {
		case "p":
			m.openPair(p.Fingerprint, p.NameHint, nil, "", false)
			m.opener, m.openedAt = name, m.now()
		case "b":
			m.openConfirm(&confirm{action: "dismiss", fp: p.Fingerprint, yes: "block", title: "Block this key?", body: []line{
				text("Its calls are refused and never reach you again. You can unblock it in setup.", plain)}})
		case "esc", "tab":
			m.goTo(scrList)
		default:
			m.scrollKey(name)
		}
		return
	}
	it, ok := m.openItem()
	if !ok {
		m.goTo(scrList)
		return
	}
	token, state := it.Op.Token, it.St.State
	switch {
	case name == "esc" && state == ops.Running && m.cancelled != token:
		// Esc means "back" everywhere else, so this one asks.
		m.openConfirm(&confirm{action: "cancel", token: token, yes: "cancel the run", title: "Cancel the run?", body: []line{
			text("If it has already reached the database, it may still have run.", plain)}})
	case name == "esc" || name == "tab":
		m.goTo(scrList)
	case name == "i":
		m.details = !m.details
	case name == "e" && hasRows(it) && state != ops.Running:
		if m.exporting {
			return
		}
		m.exporting = true
		m.todo = m.export(token)
		m.setStatus(false, "Exporting…")
	case name == "r" && state == ops.AwaitingDecision:
		m.openRun(it)
	case name == "x" && (state == ops.AwaitingDecision || state == ops.AwaitingDispatch):
		m.reject = newInput(200, "")
		m.rejectToken, m.over = token, ovReject
		m.opener, m.openedAt = name, m.now()
	case name == "s" && state == ops.Held:
		m.share(it)
	case name == "o" && state == ops.Held:
		m.openConfirm(&confirm{action: "withhold", token: token, yes: "send the outcome only", title: "Send the outcome only?", body: []line{
			join(text("To ", plain), safe(m.agentLabel(it.Op), bold)),
			nil,
			text(outcomeOnly, plain)}})
	case name == "enter" && it.St.NeedsAck():
		if err := m.core.Acknowledge(token); err != nil {
			m.setStatus(true, "%v", err)
			return
		}
		m.nextTask()
		m.setStatus(false, "Marked as seen.")
	default:
		m.scrollKey(name)
	}
}

// outcomeOnly says what an agent gets without the rows (spec §5.2).
const outcomeOnly = "The agent will learn: whether it succeeded, the MySQL error number if any, row counts and how long it took. Not any values or messages."

// share sends a held result to its agent, but never one that the approver hasn't
// been shown.
func (m *Model) share(it ops.Item) {
	p, top, avail, _ := m.layout()
	if !hasRows(it) && top > 0 {
		m.scroll = 0
		m.hush()
		m.setStatus(true, "This is the result. Press s again to share it.")
		return
	}
	if hasRows(it) {
		switch {
		case m.view == nil || m.view.token != it.Op.Token:
			m.setStatus(true, "Still loading the rows: nothing is shared before you have seen it.")
			return
		case m.view.err != nil:
			m.setStatus(true, "The rows can't be read, so they can't be shared.")
			return
		case m.view.note != "" && m.view.first < 0:
			m.setStatus(true, "No row fits on this screen, so the rows can't be shared from here. o sends the outcome only.")
			return
		case m.left != 0 || !m.view.rowShown(len(p.body), top, avail):
			// Headings, rules and counts are not the values, and nor is
			// what is left of a row once it is scrolled sideways.
			m.left = 0
			m.scroll = max(len(p.body)+max(m.view.first, 0)-3, 0)
			m.hush()
			m.setStatus(true, "These are the rows. Press s again to share them.")
			return
		}
	}
	if err := m.core.Release(it.Op.Token, true); err != nil {
		m.setStatus(true, "%v", err)
		m.refresh()
		return
	}
	m.nextTask()
	m.setStatus(false, "Shared with %s.", m.agentLabel(it.Op))
}

func newInput(limit int, value string) textinput.Model {
	in := textinput.New()
	in.CharLimit = limit
	in.SetValue(value)
	in.Focus()
	return in
}

func (m *Model) openConfirm(c *confirm) {
	if c.word != "" {
		c.input = newInput(64, "")
	}
	m.dlg, m.over = c, ovConfirm
}

// agentLabel names an operation's agent as it is now. Operations belong to
// a key, and names can change, so the submitted name alone could mislead.
func (m *Model) agentLabel(op ops.Operation) string {
	a, ok := m.snap.Agents[op.Fingerprint]
	switch {
	case !ok || a.PairingID != op.PairingID:
		return op.Agent + " (no longer paired)"
	case a.Name != op.Agent:
		return a.Name + " (submitted as " + op.Agent + ")"
	}
	return a.Name
}

// openRun asks before running. The result is always held: the approver decides what
// the agent gets once they have seen it.
func (m *Model) openRun(it ops.Item) {
	t := m.cfg.Targets[it.Op.Target]
	if t == nil {
		m.setStatus(true, "Target %s no longer exists.", it.Op.Target)
		return
	}
	c := &confirm{action: ops.Hold, token: it.Op.Token, word: t.ConfirmWord, yes: "run", title: "Run on " + t.Label + "?"}
	an := sqlscan.Analyze(it.Op.SQL)
	if an.NeedsStrongConfirm() && c.word == "" {
		c.word = t.Name
	}
	if c.word != "" && (!strings.HasPrefix(c.word, "r") || strings.Trim(c.word, "r") == "") {
		// A held r is not the word. Where the word starts with r, a held r
		// can't be told from typing it, and is the wrong word anyway
		// (unless the word is nothing but r).
		m.opener, m.openedAt = "r", m.now()
	}
	c.chips = badgeChips(an.Badges, an.Statements)
	if mainBadge(an.Badges) == "" {
		c.chips = append(line{readChip()}, c.chips...)
		// Only what is known: neither the badges nor the session is proof.
		c.note = text("no write keywords found", dim)
		if it.Op.ReadOnly {
			c.note = text("read-only session", dim)
		}
	}
	m.openConfirm(c)
}

func (m *Model) confirmKey(k tea.KeyMsg) tea.Cmd {
	d, name := m.dlg, keyName(k)
	if name == "esc" || (d.word == "" && name == "n") {
		m.over, m.dlg = ovNone, nil
		m.setStatus(false, "Nothing was done.")
		return nil
	}
	if d.word == "" {
		if name != "y" {
			return nil
		}
	} else if name != "enter" {
		var cmd tea.Cmd
		d.input, cmd = d.input.Update(k)
		d.wrong = false
		return cmd
	} else if d.input.Value() != d.word {
		d.wrong = true
		d.input.SetValue("")
		return nil
	}
	m.over, m.dlg = ovNone, nil
	return m.do(d)
}

func (m *Model) do(d *confirm) tea.Cmd {
	var err error
	done := ""
	after := func() {}
	switch d.action {
	case ops.Hold:
		err = m.core.Approve(d.token, ops.Hold)
	case "withhold":
		err, done, after = m.core.Release(d.token, false), "Sent the outcome only.", m.nextTask
	case "cancel":
		err, done = m.core.Cancel(d.token), "Cancel requested."
		after = func() { m.cancelled = d.token }
	case "dismiss":
		err, done, after = m.core.Dismiss(d.fp), "Blocked. You can unblock it in setup.", m.nextTask
	case "unpair":
		err, done = m.core.Unpair(d.fp, false), "Unpaired."
		after = func() { m.goTo(scrSetup) }
	case "block":
		err, done = m.core.Unpair(d.fp, true), "Blocked."
		after = func() { m.goTo(scrSetup) }
	case "unblock":
		err, done = m.core.Unblock(d.fp), "Unblocked. It may ask to pair again."
	case "quit":
		return tea.Quit
	}
	m.status = ""
	if err == nil {
		after()
	}
	m.refresh()
	if err != nil {
		m.setStatus(true, "%v", err)
	} else if done != "" {
		m.setStatus(false, "%s", done)
	}
	return nil
}

func (m *Model) rejectKey(k tea.KeyMsg) tea.Cmd {
	switch keyName(k) {
	case "esc":
		m.over = ovNone
		m.setStatus(false, "Not rejected.")
		return nil
	case "enter":
		m.over = ovNone
		if err := m.core.Reject(m.rejectToken, strings.TrimSpace(m.reject.Value())); err != nil {
			m.setStatus(true, "%v", err)
			m.refresh()
			return nil
		}
		m.nextTask()
		m.setStatus(false, "Rejected.")
		return nil
	}
	var cmd tea.Cmd
	m.reject, cmd = m.reject.Update(k)
	return cmd
}

var nameChars = regexp.MustCompile(`[^A-Za-z0-9 ._-]+`)

func (m *Model) openPair(fp, name string, targets []string, def string, existing bool) {
	p := &pairForm{fp: fp, existing: existing, targets: m.cfg.TargetNames(), checked: map[string]bool{}, def: def}
	n := strings.TrimSpace(nameChars.ReplaceAllString(name, "-"))
	if len(n) > 40 {
		n = n[:40]
	}
	p.name = newInput(40, n)
	for _, t := range targets {
		p.checked[t] = true
	}
	if existing && len(p.targets) > 0 {
		p.focus = 1
	}
	m.pair, m.over, m.scroll = p, ovPair, 0
}

func (m *Model) pairKey(k tea.KeyMsg) tea.Cmd {
	p, name := m.pair, keyName(k)
	first := 0
	if p.existing {
		first = 1
	}
	switch name {
	case "esc":
		m.over, m.pair, m.scroll = ovNone, nil, 0
		return nil
	case "tab", "down":
		p.focus = min(p.focus+1, len(p.targets))
		return nil
	case "shift+tab", "up":
		p.focus = max(p.focus-1, min(first, len(p.targets)))
		return nil
	case "enter":
		m.savePair()
		return nil
	}
	if p.focus == 0 {
		if p.existing {
			return nil // the name is changed on its own
		}
		var cmd tea.Cmd
		p.name, cmd = p.name.Update(k)
		return cmd
	}
	t := p.targets[p.focus-1]
	switch name {
	case " ", "x":
		p.checked[t] = !p.checked[t]
		if !p.checked[t] && p.def == t {
			p.def = ""
		}
	case "d":
		if p.checked[t] {
			p.def = t
		}
	}
	return nil
}

func (m *Model) savePair() {
	p := m.pair
	var chosen []string
	for _, t := range p.targets {
		if p.checked[t] {
			chosen = append(chosen, t)
		}
	}
	if !p.checked[p.def] {
		p.def = ""
	}
	var err error
	if p.existing {
		err = m.core.SetTargets(p.fp, chosen, p.def)
	} else {
		err = m.core.PairAgent(p.fp, strings.TrimSpace(p.name.Value()), chosen, p.def)
	}
	if err != nil {
		m.setStatus(true, "%v", err)
		return
	}
	m.over, m.pair, m.scroll = ovNone, nil, 0
	if p.existing {
		m.refresh()
		m.setStatus(false, "Saved.")
		return
	}
	m.nextTask()
	m.setStatus(false, "Paired %s.", strings.TrimSpace(p.name.Value()))
}

func (m *Model) renameKey(k tea.KeyMsg) tea.Cmd {
	switch keyName(k) {
	case "esc":
		m.over = ovNone
		return nil
	case "enter":
		if err := m.core.RenameAgent(m.agentFP, strings.TrimSpace(m.rename.Value())); err != nil {
			m.setStatus(true, "%v", err)
			return nil
		}
		m.over = ovNone
		m.refresh()
		m.setStatus(false, "Renamed.")
		return nil
	}
	var cmd tea.Cmd
	m.rename, cmd = m.rename.Update(k)
	return cmd
}

// ---- Setup ----

// moved is the key delta rows from the current one.
func moved(keys []string, current string, delta int) string {
	if len(keys) == 0 {
		return ""
	}
	at := 0
	for i, k := range keys {
		if k == current {
			at = i + delta
		}
	}
	return keys[max(min(at, len(keys)-1), 0)]
}

func (m *Model) setupKeys(name string) {
	keys := m.setupRows()
	m.setupKey = moved(keys, m.setupKey, 0)
	switch name {
	case "tab", "esc":
		m.goTo(scrList)
	case "up", "k":
		m.setupKey = moved(keys, m.setupKey, -1)
	case "down", "j":
		m.setupKey = moved(keys, m.setupKey, 1)
	case "home", "g":
		m.setupKey = moved(keys, m.setupKey, -len(keys))
	case "end", "G":
		m.setupKey = moved(keys, m.setupKey, len(keys))
	case "enter":
		kind, id, _ := strings.Cut(m.setupKey, ":")
		switch kind {
		case "agent":
			m.agentFP = id
			m.goTo(scrAgent)
		case "blocked":
			m.goTo(scrBlocked)
		case "target":
			m.target = id
			m.goTo(scrTarget)
		}
	}
}

func (m *Model) agentKey(name string) {
	a, ok := m.snap.Agents[m.agentFP]
	if !ok {
		m.goTo(scrSetup)
		return
	}
	switch name {
	case "esc", "tab":
		m.goTo(scrSetup)
	case "e":
		m.openPair(m.agentFP, a.Name, a.Targets, a.DefaultTarget, true)
	case "n":
		m.rename = newInput(40, a.Name)
		m.over, m.scroll = ovRename, 0
		m.opener, m.openedAt = name, m.now()
	case "u":
		m.openConfirm(&confirm{action: "unpair", fp: m.agentFP, yes: "unpair", title: "Unpair " + a.Name + "?", body: []line{
			text("Its waiting requests are rejected and its results are no longer delivered. It may ask to pair again.", plain)}})
	case "b":
		m.openConfirm(&confirm{action: "block", fp: m.agentFP, yes: "block", title: "Block " + a.Name + "?", body: []line{
			text("Its waiting requests are rejected, its results are no longer delivered, and its key is refused from then on.", plain)}})
	default:
		m.scrollKey(name)
	}
}

func (m *Model) blockedKey(name string) {
	m.blockedSel = moved(m.snap.Blocked, m.blockedSel, 0)
	switch name {
	case "esc", "tab":
		m.goTo(scrSetup)
	case "up", "k":
		m.blockedSel = moved(m.snap.Blocked, m.blockedSel, -1)
	case "down", "j":
		m.blockedSel = moved(m.snap.Blocked, m.blockedSel, 1)
	case "u":
		if m.blockedSel != "" {
			m.openConfirm(&confirm{action: "unblock", fp: m.blockedSel, yes: "unblock", title: "Unblock this key?", body: []line{
				text(m.blockedSel, dim), nil, text("It may ask to pair again.", plain)}})
		}
	}
}
