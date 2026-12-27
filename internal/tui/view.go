package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/sqlscan"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// page is one screen before it is drawn: a fixed head, a body that scrolls
// (with an operation's rows after it), and a tail that is always in view.
type page struct {
	head   []line
	body   []line
	rows   *viewer
	tail   []line
	cursor int  // body line to keep in view, or -1
	toEnd  bool // the cursor is on the last thing it can be on: show what follows
	foot   []hint
}

// hint is a key that works now, and what it does.
type hint struct{ key, does string }

const (
	minWidth  = 60
	minHeight = 16
)

func (m *Model) tooSmall() bool { return m.width < minWidth || m.height < minHeight }

// View draws the screen.
func (m *Model) View() string {
	if m.tooSmall() {
		return fmt.Sprintf("sql-pending needs %dx%d", minWidth, minHeight)
	}
	p, top, avail, last := m.layout()
	m.scroll = min(m.scroll, last)

	out := make([]string, 0, m.height)
	for _, l := range p.head {
		out = append(out, render(pad(l, m.width)))
	}
	total := p.size()
	for i := top; i < min(top+avail, total); i++ {
		if i < len(p.body) {
			out = append(out, render(pad(p.body[i], m.width)))
		} else {
			out = append(out, m.rowLine(p.rows.lines[i-len(p.body)]))
		}
	}
	for _, l := range p.tail {
		out = append(out, render(pad(l, m.width)))
	}
	blank := strings.Repeat(" ", m.width)
	for len(out) < m.height-2 {
		out = append(out, blank)
	}
	out = append(out, render(pad(m.statusLine(p, top, avail, total), m.width)))
	if m.over == ovConfirm || m.over == ovReject {
		out = m.behind(out, m.dialog())
	}
	return strings.Join(append(out, render(pad(footer(p.foot), m.width))), "\n")
}

func (p *page) size() int {
	n := len(p.body)
	if p.rows != nil {
		n += len(p.rows.lines)
	}
	return n
}

// layout builds the current screen and says which part of its body shows:
// avail lines from top, which can be at most last.
func (m *Model) layout() (p *page, top, avail, last int) {
	p = m.page()
	avail = max(m.height-2-len(p.head)-len(p.tail), 1)
	last = max(p.size()-avail, 0)
	top = max(min(m.scroll, last), 0)
	if p.cursor >= 0 {
		// One line of context, so the cursor never sits on a hidden edge.
		top = max(min(top, p.cursor-1), p.cursor+2-avail)
		if p.toEnd {
			top = p.cursor - 1
		}
		top = max(min(top, last), 0)
		m.scroll = top
	}
	return p, top, avail, last
}

// rowLine draws one line of results in a well.
func (m *Model) rowLine(l vline) string {
	base := plain.Background(wellBack).Foreground(wellText)
	w := m.width - wellMargin
	s := l.visible(m.left, w, base)
	return "  " + base.Render(" ") + s + base.Render(strings.Repeat(" ", max(w-ansi.StringWidth(s), 0)+1)) + "  "
}

func footer(hints []hint) line {
	l := text(" ", plain)
	for _, h := range hints {
		l = append(l, seg{" " + h.key + " ", keyStyle}, seg{" " + h.does + "   ", plain})
	}
	return l
}

func (m *Model) statusLine(p *page, top, avail, total int) line {
	var left, right line
	if m.status != "" {
		st := green
		if m.statusBad {
			st = yellow
		}
		left = join(text(" ", plain), safe(m.status, st))
	}
	if n := total - top - avail; n > 0 {
		right = text(fmt.Sprintf("▼ %d more line%s ", n, plural(n)), yellow)
	} else if top > 0 {
		right = text(fmt.Sprintf("▲ %d line%s above ", top, plural(top)), dim)
	}
	if p.rows != nil && p.rows.width > m.width-wellMargin {
		right = join(text("◀ ▶ wide rows ", dim), right)
	}
	return between(left, right, m.width)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// page builds the current screen.
func (m *Model) page() *page {
	var p *page
	switch m.over {
	case ovHelp:
		p = m.helpPage()
	case ovPair:
		p = m.pairPage()
	default:
		switch m.screen {
		case scrTask:
			p = m.taskPage()
		case scrProblems:
			p = m.problemsPage()
		case scrSetup:
			p = m.setupPage()
		case scrAgent:
			p = m.agentPage()
		case scrBlocked:
			p = m.blockedPage()
		case scrTarget:
			p = m.targetPage()
		default:
			p = m.listPage()
		}
	}
	switch m.over {
	case ovConfirm:
		key := "y"
		if m.dlg.word != "" {
			key = "enter"
		}
		p.foot = []hint{{key, m.dlg.yes}, {"esc", "cancel"}}
	case ovReject:
		p.foot = []hint{{"enter", "reject"}, {"esc", "cancel"}}
	case ovRename:
		p.foot = []hint{{"enter", "save"}, {"esc", "cancel"}}
	}
	return p
}

func (m *Model) crumb(back, right string) line {
	return between(text(" ‹ "+back, dim), text(right+" ", dim), m.width)
}

// ---- The task list ----

func (m *Model) listPage() *page {
	n, _ := m.count()
	right := text("all clear", plain)
	if n > 0 {
		right = text(fmt.Sprintf("%d to do", n), plain)
	} else if len(m.tasks) > 0 {
		right = nil // only runs in flight, or problems
	}
	p := &page{head: []line{bar(text("sql-pending", bold), right, m.width), nil}, cursor: -1}
	add := func(l ...line) { p.body = append(p.body, l...) }
	center := func(l line) line {
		return join(text(strings.Repeat(" ", max((m.width-lineWidth(l))/2, 0)), plain), l)
	}
	if len(m.tasks) == 0 {
		add(nil, nil, center(join(text("✓ ", green), text("all clear", bold))),
			center(text("bell and tab title when something arrives", dim)))
		if len(m.cfg.Targets) == 0 {
			add(nil)
			add(indent(join(text("No targets yet: add [targets.<name>] tables to ", yellow),
				safe(config.Path(m.info.Home), yellow), text(" and restart.", yellow)), m.width)...)
		}
		add(nil)
	}
	for i, r := range m.tasks {
		if i == m.sel {
			p.cursor = len(p.body)
		}
		add(m.taskRow(r, i == m.sel))
	}
	add(nil)
	today := m.now().Local().Format(time.DateOnly)
	section := ""
	for i, r := range m.done {
		at := finishedAt(r.item).Local()
		s, stamp := "done today", at.Format("15:04")
		if at.Format(time.DateOnly) != today {
			s, stamp = "earlier", at.Format("Jan 2")
		}
		if s != section {
			if section != "" {
				add(nil)
			}
			section = s
			add(rule(s, m.width))
		}
		if len(m.tasks)+i == m.sel {
			p.cursor = len(p.body)
		}
		add(m.doneRow(r.item, stamp, len(m.tasks)+i == m.sel))
	}
	if section == "" {
		add(rule("done today", m.width), text("   nothing yet", dim))
	}
	if len(m.tasks)+len(m.done) > 0 {
		p.foot = append(p.foot, hint{"enter", "open"})
	}
	p.foot = append(p.foot, hint{"tab", "setup"}, hint{"?", "help"}, hint{"q", "quit"})
	return p
}

// Columns of the task list; who → where takes what is left.
const (
	verbWidth = 10
	chipWidth = 24
	ageWidth  = 9
)

func (m *Model) taskRow(r row, on bool) line {
	verb, chip, age, st := "", line(nil), "", plain
	if on {
		st = bold
	}
	whoWidth := m.width - 3 - verbWidth - chipWidth - ageWidth - 2
	var who line
	if r.kind != rowPair && r.kind != rowProblems {
		who = m.who(r.item, whoWidth-1, plain)
	}
	switch r.kind {
	case rowProblems:
		last := m.snap.Problems[len(m.snap.Problems)-1]
		verb, st, age = "⚠ PROBLEM", redText, m.age(last.At)
		who = safe(last.Message, redText)
		whoWidth += chipWidth
	case rowAlarm:
		verb, st, chip, age = "⚠ CHECK", redText, text(" MAY HAVE RUN ", chipAlarm), m.age(finishedAt(r.item))
	case rowApprove:
		verb, chip, age = "APPROVE", line{kindChip(r.item.Op.Badges)}, m.age(r.at)
	case rowShare:
		mark, sum, good := outcome(r.item.St.Run)
		cs := chipWrite
		if good {
			cs = chipDone
		}
		verb, chip, age = "SHARE?", text(" "+mark+" "+sum+" ", cs), m.age(finishedAt(r.item))
	case rowPair:
		verb, age = "PAIR", m.age(r.at)
		who = join(text("“", plain), safe(r.pair.NameHint, plain), text("”", plain))
	case rowRunning:
		verb, chip, age = "RUNNING", text(" "+m.running(r.item), yellow), m.age(r.at)
	case rowWaiting:
		verb, chip, age = "WAITING", text(" for a free slot", yellow), m.age(r.at)
	}
	mark := "   "
	if on {
		mark = " ▶ "
	}
	l := join(text(mark, st), pad(text(verb, st), verbWidth), pad(clip(who, whoWidth-1), whoWidth))
	if r.kind != rowProblems {
		l = join(l, pad(clip(chip, chipWidth-1), chipWidth))
	}
	l = join(l, text(fmt.Sprintf("%*s  ", ageWidth, age), dim))
	if on {
		l = paint(l, selBack, barText)
	}
	return l
}

func (m *Model) running(it ops.Item) string {
	var el time.Duration
	if it.St.StartedAt != nil {
		el = max(m.now().Sub(*it.St.StartedAt), 0).Round(time.Second)
	}
	return fmt.Sprintf("%s %ds of %ds", spinner[m.frame%len(spinner)], int(el.Seconds()), it.Op.Timeout)
}

func (m *Model) age(t time.Time) string {
	d := m.now().Sub(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// who is "agent → target". A long agent name is cut before the target is:
// where it runs matters more.
func (m *Model) who(it ops.Item, width int, st lipgloss.Style) line {
	name := it.Op.Agent
	if a, ok := m.snap.Agents[it.Op.Fingerprint]; !ok || a.PairingID != it.Op.PairingID {
		name += " (unpaired)"
	} else {
		name = a.Name
	}
	src := safe(it.Op.Target, st)
	return join(clip(safe(name, st), max(width-3-lineWidth(src), 6)), text(" → ", st), src)
}

func (m *Model) doneRow(it ops.Item, stamp string, on bool) line {
	mark, verb, sum := doneText(it)
	icon, cursor := dim, "   "
	if mark == "✓" {
		icon = green
	}
	if on {
		cursor = " ▶ "
	}
	whoWidth := m.width - 5 - verbWidth - chipWidth - ageWidth - 2
	l := join(text(cursor, plain), text(mark+" ", icon), pad(text(verb, dim), verbWidth),
		pad(m.who(it, whoWidth-1, dim), whoWidth), pad(clip(text(sum, dim), chipWidth-1), chipWidth),
		text(fmt.Sprintf("%*s  ", ageWidth, stamp), dim))
	if on {
		l = paint(l, selBack, barText)
	}
	return l
}

// doneText sums up a finished request: a mark, a verb and a detail.
func doneText(it ops.Item) (mark, verb, sum string) {
	st := it.St
	kind := mainBadge(it.Op.Badges)
	if kind == "" {
		kind = "READ"
	}
	switch st.State {
	case ops.Expired:
		return "✗", "expired", kind
	case ops.Failed:
		if st.Run == nil || st.Run.Certainty != transport.NotSent {
			return "⚠", "seen", "may have run"
		}
		return "✗", "failed", "nothing was sent"
	case ops.Rejected:
		switch st.Code {
		case ops.Withdrawn:
			return "✗", "withdrawn", kind
		case ops.AccessRevoked:
			return "✗", "dropped", "access removed"
		case ops.TargetChanged:
			return "✗", "dropped", "target changed"
		case ops.TargetRemoved:
			return "✗", "dropped", "target removed"
		}
		return "✗", "rejected", kind
	}
	mark, sum, good := outcome(st.Run)
	if !good {
		mark = "!"
	}
	if st.Shared != nil && *st.Shared {
		return mark, "shared", sum
	}
	if good {
		sum = "outcome only"
	}
	return mark, "ran", sum
}

// outcome sums up a run that got to a result.
func outcome(r *ops.RunRecord) (mark, sum string, good bool) {
	switch {
	case r == nil:
		return "✗", "no record of the run", false
	case r.Status == transport.StatusTimeout:
		return "⚠", "timed out", false
	case r.SQLError != nil:
		return "✗", fmt.Sprintf("SQL error %d", r.SQLError.Code), false
	case r.Status != transport.StatusOK:
		return "✗", "SQL error", false
	}
	return "✓", counts(r), true
}

func counts(r *ops.RunRecord) string {
	var rows, changed int64
	sets, writes := 0, 0
	for _, s := range r.Sets {
		if s.Affected != nil {
			changed += *s.Affected
			writes++
		} else {
			rows += s.Rows
			sets++
		}
	}
	var parts []string
	if sets > 0 {
		parts = append(parts, fmt.Sprintf("%d row%s", rows, plural(int(rows))))
	}
	if writes > 0 {
		parts = append(parts, fmt.Sprintf("%d row%s changed", changed, plural(int(changed))))
	}
	if len(parts) == 0 {
		return "done"
	}
	return strings.Join(parts, ", ")
}

// ---- One task ----

func (m *Model) taskPage() *page {
	place := "done"
	for i, r := range m.tasks {
		if r.key() == m.open {
			place = fmt.Sprintf("%d of %d", i+1, len(m.tasks))
		}
	}
	p := &page{head: []line{m.crumb("tasks", place)}, cursor: -1}
	if req, ok := m.openPairing(); ok {
		m.pairingPage(p, req)
		return p
	}
	it, ok := m.openItem()
	if !ok {
		p.body = []line{nil, text(" This task is gone.", dim)}
		p.foot = []hint{{"esc", "back"}}
		return p
	}
	switch {
	case it.St.NeedsAck():
		m.alarmPage(p, it)
	case it.St.State == ops.Held:
		m.resultPage(p, it)
	case it.St.State == ops.AwaitingDecision, it.St.State == ops.AwaitingDispatch, it.St.State == ops.Running:
		m.requestPage(p, it)
	default:
		m.finishedPage(p, it)
	}
	return p
}

// marker is a target's colour from the config, as one thin mark. Its label
// or name always stands beside it.
func (m *Model) marker(target string) seg {
	if t := m.cfg.Targets[target]; t != nil {
		return seg{"▌", fg(lipgloss.Color(t.ColorHex()))}
	}
	return seg{"▌", dim}
}

func (m *Model) targetTitle(name string) line {
	l := line{m.marker(name), {" ", plain}}
	t := m.cfg.Targets[name]
	if t == nil {
		return join(l, safe(name, bold), text("  removed", dim))
	}
	l = join(l, safe(t.Label, bold))
	if t.Label != name {
		l = join(l, text("  "+name, dim))
	}
	return l
}

func (m *Model) targetBar(op ops.Operation, right line) line {
	return bar(m.targetTitle(op.Target), right, m.width)
}

func access(readOnly bool) line {
	if readOnly {
		return text("READ-ONLY", dim)
	}
	return text("⚠ CAN WRITE", amber)
}

// fieldWidth is the width of the titles of labelled rows.
const fieldWidth = 8

// titled is a labelled row: a dim title, then its value, which may wrap.
func titled(name string, value ...line) []line {
	out := make([]line, len(value))
	for i, v := range value {
		lead := strings.Repeat(" ", fieldWidth+1)
		if i == 0 {
			lead = fmt.Sprintf(" %-*s", fieldWidth, name)
		}
		out[i] = join(text(lead, dim), v)
	}
	return out
}

// asker is who asks, and why. The reason is the agent's claim, so it is
// marked as a quote.
func (m *Model) asker(op ops.Operation) []line {
	why := wrapWords(join(text("“", dim), safe(op.Why, plain), text("”", dim)), m.width-fieldWidth-2)
	if strings.TrimSpace(op.Why) == "" || len(why) == 0 {
		why = []line{text("none given", dim)}
	}
	return append(titled("Agent", safe(m.agentLabel(op), bold)), titled("Reason", why...)...)
}

func (m *Model) requestPage(p *page, it ops.Item) {
	verb := map[string]string{ops.AwaitingDecision: "APPROVE", ops.AwaitingDispatch: "WAITING", ops.Running: "RUNNING"}[it.St.State]
	p.head = append(p.head, bar(text(verb, bold), access(it.Op.ReadOnly), m.width), nil)
	add := func(l ...line) { p.body = append(p.body, l...) }
	add(m.asker(it.Op)...)
	add(titled("Target", m.targetTitle(it.Op.Target))...)
	chips := badgeChips(it.Op.Badges, it.Op.Statements)
	if len(chips) == 0 {
		chips = line{readChip()}
	}
	flags := wrapChips(chips, m.width-fieldWidth-2)
	if everyRow(it.Op) {
		flags[len(flags)-1] = join(flags[len(flags)-1], text("  every row", dim))
	}
	add(titled("Flags", flags...)...)
	add(nil)
	p.foot = []hint{{"r", "Run"}, {"x", "Reject"}, {"i", m.detailsHint()}, {"esc", "back"}}
	switch {
	case it.St.State == ops.AwaitingDispatch:
		add(text(" Approved. Waiting for a free slot on this target.", yellow), nil)
		p.foot = p.foot[1:]
	case it.St.State == ops.Running:
		l := join(text(" "+m.running(it), yellow), text("  running", plain))
		if it.Progress != "" && it.Progress != "running" {
			l = join(l, text(" · ", dim), safe(it.Progress, dim))
		}
		p.foot = []hint{{"esc", "cancel the run…"}, {"tab", "tasks"}, {"i", m.detailsHint()}}
		if m.cancelled == it.Op.Token {
			l = join(text(" "+m.running(it), yellow), text("  running · cancel requested", plain))
			p.foot = []hint{{"i", m.detailsHint()}, {"esc", "back"}}
		}
		add(l, nil)
	case it.St.ApprovalLost:
		add(indent(text("You approved this, but sql-pending restarted before it ran. Approve it again if you still want it.", yellow), m.width)...)
		add(nil)
	}
	add(m.sqlWell(it.Op)...)
	if m.details {
		add(nil)
		add(m.detailsWell(it)...)
	}
}

// everyRow reports whether NO WHERE plainly means the whole table: one
// statement, and nothing else in it that narrows it down.
func everyRow(op ops.Operation) bool {
	has := false
	for _, b := range op.Badges {
		has = has || b == sqlscan.NoWhere
	}
	toks, err := sqlscan.Tokenize(op.SQL)
	if !has || err != nil || op.Statements != 1 {
		return false
	}
	for _, t := range toks {
		switch strings.ToUpper(t.Text) {
		case "LIMIT", "JOIN", "WITH", "USING", "ON":
			return false
		}
	}
	return true
}

func (m *Model) detailsHint() string {
	if m.details {
		return "hide details"
	}
	return "details"
}

// sqlCache keeps the last SQL laid out: it can be 100 KB, and is redrawn
// twice a second.
type sqlCache struct {
	token string
	width int
	lines []line
}

// sqlWell is the whole SQL. Lines too long for the screen carry on beside a
// ↳, so a wrapped line can't pass for a new one.
func (m *Model) sqlWell(op ops.Operation) []line {
	if m.sql.token == op.Token && m.sql.width == m.width {
		return m.sql.lines
	}
	out := []line{label("SQL", m.width)}
	lines, carried := wrapMarked(sqlSegs(op.SQL), m.width-wellMargin)
	for i, l := range lines {
		margin := "  "
		if carried[i] {
			margin = "↳ "
		}
		out = append(out, wellWith(margin, l, m.width))
	}
	m.sql = sqlCache{op.Token, m.width, out}
	return out
}

// field is a labelled value in a well, wrapped under itself.
func (m *Model) detail(name string, value line) []line {
	const labelWidth = 11
	var out []line
	for i, l := range wrapWords(value, m.width-wellMargin-labelWidth) {
		lead := ""
		if i == 0 {
			lead = name
		}
		out = append(out, well(join(pad(text(lead, dim), labelWidth), l), m.width))
	}
	return out
}

func (m *Model) detailsWell(it ops.Item) []line {
	op := it.Op
	out := []line{label("DETAILS", m.width)}
	add := func(name string, value line) { out = append(out, m.detail(name, value)...) }
	when := op.ReceivedAt.Local().Format("Jan 2 15:04:05")
	if it.St.State == ops.AwaitingDecision {
		when += " · expires in " + left(op.ExpiresAt.Sub(m.now()))
	}
	add("received", text(fmt.Sprintf("%s · limit %ds", when, op.Timeout), plain))
	if t := m.cfg.Targets[op.Target]; t != nil {
		add("connects", safe(t.Expect.String(), plain))
		add("plugin", safe(plugin(t), plain))
	}
	if r := it.St.Run; r != nil {
		if r.Destination != nil {
			add("connected", safe(r.Destination.String(), plain))
		}
		s := fmt.Sprintf("%s · %s", r.Status, stateText(r.Certainty))
		if r.Executed != "" {
			s += " · executed " + r.Executed
		}
		if r.FailureCode != "" {
			s += " · " + stateText(r.FailureCode)
		}
		add("outcome", text(s, plain))
		if r.Output != "" {
			add("output", safe(r.Output, plain))
		}
	}
	add("token", text(op.Token, plain))
	add("body sha", text(op.BodySHA256, plain))
	return out
}

func left(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%dh", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%dm", max(int(d.Minutes()), 0))
}

func plugin(t *config.Target) string { return strings.TrimPrefix(t.Runner.Describe(), "exec ") }

func took(r *ops.RunRecord) string { return fmt.Sprintf("ran in %.2fs", float64(r.DurationMs)/1000) }

// outcomeLines says how a run that got to a result went.
func (m *Model) outcomeLines(r *ops.RunRecord) []line {
	mark, sum, good := outcome(r)
	st := yellow
	if good {
		st = green
	}
	out := []line{join(text(" "+mark+" ", st), text(sum, bold))}
	warn := func(l line) { out = append(out, indent(join(text("⚠ ", yellow), l), m.width)...) }
	if r.Executed == transport.ExecPartial {
		warn(text("Earlier statements completed, and their changes stand.", plain))
	}
	if r.Status == transport.StatusTimeout && r.Executed == transport.ExecAll {
		warn(text("It was told to stop, but every statement completed: its changes stand.", plain))
	}
	if r.Unfinished {
		warn(text("The last result was cut off. The agent never gets that part.", plain))
	}
	for _, w := range r.Warnings {
		warn(safe(w, plain))
	}
	if r.SQLError != nil {
		out = append(out, nil, label("ERROR", m.width))
		for _, l := range wrapWords(safe(r.SQLError.Message, plain), m.width-wellMargin) {
			out = append(out, well(l, m.width))
		}
	} else if r.Message != "" {
		out = append(out, indent(safe(r.Message, dim), m.width)...)
	}
	return out
}

// addRows puts the open operation's rows after the body.
func (m *Model) addRows(p *page, it ops.Item) {
	if !hasRows(it) {
		return
	}
	p.body = append(p.body, nil, label("ROWS", m.width))
	switch {
	case m.view == nil || m.view.token != it.Op.Token:
		p.body = append(p.body, well(text("loading…", dim), m.width))
	case m.view.err != nil:
		p.body = append(p.body, well(join(text("could not read them: ", yellow), safe(m.view.err.Error(), plain)), m.width))
	default:
		if m.view.note != "" {
			p.body = append(p.body, well(text(m.view.note, yellow), m.width))
		}
		p.rows = m.view
	}
}

func (m *Model) resultPage(p *page, it ops.Item) {
	p.head = append(p.head, m.targetBar(it.Op, text(took(it.St.Run), plain)), nil)
	p.body = m.outcomeLines(it.St.Run)
	if m.details {
		p.body = append(append(append(append(p.body, nil), m.asker(it.Op)...), nil), m.sqlWell(it.Op)...)
		p.body = append(append(p.body, nil), m.detailsWell(it)...)
	}
	m.addRows(p, it)
	what := "Share rows"
	if !hasRows(it) {
		what = "Share result"
	}
	p.tail = []line{nil, join(text(" ● ", orange), text("not sent to ", plain), safe(m.agentLabel(it.Op), bold), text(" yet", plain))}
	p.foot = []hint{{"s", what}, {"o", "Outcome only"}, {"i", m.detailsHint()}, {"esc", "later"}}
	if hasRows(it) {
		p.foot = []hint{{"s", what}, {"o", "Outcome only"}, {"e", "export"}, {"i", m.detailsHint()}, {"esc", "later"}}
	}
}

func (m *Model) finishedPage(p *page, it ops.Item) {
	op, st := it.Op, it.St
	_, verb, _ := doneText(it)
	p.head = append(p.head, m.targetBar(op, text(verb, plain)), nil)
	add := func(l ...line) { p.body = append(p.body, l...) }
	add(m.asker(op)...)
	add(nil)
	switch {
	case st.State == ops.Expired:
		add(text(" ✗ Expired: not decided in time. Nothing ran.", plain))
	case st.State == ops.Rejected:
		why := map[string]string{
			ops.HumanDenied: "You rejected this.", ops.Withdrawn: "The agent withdrew this.",
			ops.AccessRevoked: "The agent's access was removed.", ops.TargetChanged: "The target's configuration changed.",
			ops.TargetRemoved: "The target no longer exists.",
		}[st.Code]
		add(text(" ✗ "+why+" Nothing ran.", plain))
		if st.Reason != "" {
			add(indent(join(text("Reason: ", dim), safe(st.Reason, plain)), m.width)...)
		}
	case st.State == ops.Failed && st.Run != nil:
		if st.Run.Certainty == transport.NotSent {
			add(join(text(" ✗ ", yellow), text("Not run: nothing was sent.", bold)))
		} else {
			add(join(text(" ⚠ ", yellow), text("May have run. You marked it as seen.", bold)))
		}
		add(indent(safe(st.Run.Message, plain), m.width)...)
		if d := st.Run.Destination; d != nil {
			add(nil)
			add(m.detail("connected", safe(d.String(), plain))...)
		}
	case st.Run != nil:
		add(m.outcomeLines(st.Run)...)
		sent := "Rows shared"
		if !hasRows(it) {
			sent = "Result shared"
		}
		if st.Shared != nil && !*st.Shared {
			sent = "Outcome only"
		}
		if st.FirstDeliveredAt != nil {
			sent += " · fetched " + st.FirstDeliveredAt.Local().Format("15:04:05")
		} else {
			sent += " · not fetched yet"
		}
		add(text(" "+sent, dim))
	}
	add(nil)
	add(m.sqlWell(op)...)
	if m.details {
		add(nil)
		add(m.detailsWell(it)...)
	}
	m.addRows(p, it)
	p.foot = []hint{{"i", m.detailsHint()}, {"esc", "back"}}
	if hasRows(it) {
		p.foot = []hint{{"e", "export"}, {"i", m.detailsHint()}, {"esc", "back"}}
	}
}

// alarmPage is the one screen that is red: a run that may have run.
func (m *Model) alarmPage(p *page, it ops.Item) {
	p.head = append(p.head, paint(between(text(" ⚠ MAY HAVE RUN", bold), join(m.targetName(it.Op.Target), text(" ", plain)), m.width), redColor, barText), nil)
	cause := it.St.Reason
	if it.St.Run != nil && it.St.Run.Message != "" {
		cause = it.St.Run.Message
	}
	if cause == "" {
		cause = "The outcome is unknown."
	}
	p.body = indent(safe(cause, plain), m.width)
	if r := it.St.Run; r != nil && r.FailureCode == transport.FailWrongDestination && r.Destination != nil {
		p.body = append(p.body, nil)
		p.body = append(p.body, m.detail("connected", safe(r.Destination.String(), redText))...)
	}
	p.body = append(append(p.body, nil), m.sqlWell(it.Op)...)
	if m.details {
		p.body = append(append(append(append(p.body, nil), m.asker(it.Op)...), nil), m.detailsWell(it)...)
	}
	p.tail = []line{nil,
		join(text(" ", plain), safe(m.agentLabel(it.Op), bold), text("  told not to resend it", dim)),
		text(" Check the data before running it again.", yellow)}
	p.foot = []hint{{"enter", "seen"}, {"i", m.detailsHint()}, {"esc", "back"}}
}

func (m *Model) targetName(name string) line {
	// The label alone need not say which target: labels can repeat.
	if t := m.cfg.Targets[name]; t != nil && t.Label != name {
		return join(safe(t.Label, plain), text(" (", plain), safe(name, plain), text(")", plain))
	}
	return safe(name, plain)
}

func (m *Model) pairingPage(p *page, r agents.PairRequest) {
	p.head = append(p.head, bar(text("new agent", bold), text("not paired", plain), m.width), nil)
	p.body = indent(join(text("“", bold), safe(r.NameHint, bold), text("”", bold), text("  the name it gave itself", dim)), m.width)
	p.body = append(p.body, nil, label("FINGERPRINT", m.width))
	for _, l := range wrapWords(safe(r.Fingerprint, plain), m.width-wellMargin) {
		p.body = append(p.body, well(l, m.width))
	}
	p.body = append(p.body, nil)
	p.body = append(p.body, indent(join(text("from ", dim), safe(r.RemoteAddr, dim),
		text(fmt.Sprintf(" · first seen %s · last seen %s", r.FirstSeen.Local().Format("Jan 2 15:04"), r.LastSeen.Local().Format("15:04")), dim)), m.width)...)
	p.body = append(p.body, nil)
	p.body = append(p.body, indent(text("Match all of it against the one its owner sent you. The name proves nothing.", yellow), m.width)...)
	p.foot = []hint{{"p", "Pair"}, {"b", "Block"}, {"esc", "back"}}
}

func (m *Model) problemsPage() *page {
	p := &page{cursor: -1, head: []line{m.crumb("tasks", "problems"),
		paint(between(text(" ⚠ PROBLEMS", bold), text("since the last start ", plain), m.width), redColor, barText), nil}}
	for i := len(m.snap.Problems) - 1; i >= 0; i-- {
		pr := m.snap.Problems[i]
		p.body = append(p.body, m.detail(pr.At.Local().Format("15:04:05"), safe(pr.Message, plain))...)
		p.body = append(p.body, nil)
	}
	p.foot = []hint{{"esc", "back"}}
	return p
}

// ---- Dialogs ----

// input draws a text field, keeping its cursor in view.
func input(in textinput.Model, width int) line {
	v := []rune(in.Value())
	at := min(in.Position(), len(v))
	before, after := safe(string(v[:at]), plain), safe(string(v[at:]), plain)
	for lineWidth(before) > width-3 && at > 0 {
		at--
		v = v[1:]
		before = safe(string(v[:at]), plain)
	}
	return paint(pad(join(text(" ", plain), before, text("▏", plain), after), width), barBack, barText)
}

func (m *Model) dialog() []line {
	w := min(m.width-14, 50)
	var title string
	var body []line
	if m.over == ovReject {
		title = "Reject this request?"
		body = []line{nil, text("Reason for the agent, if you like:", plain), input(m.reject, w), nil}
	} else {
		d := m.dlg
		title = d.title
		body = append(body, nil)
		if len(d.chips) > 0 {
			chips := wrapChips(d.chips, w)
			if last := chips[len(chips)-1]; lineWidth(last)+2+lineWidth(d.note) <= w {
				chips[len(chips)-1] = join(last, text("  ", plain), d.note)
			} else {
				chips = append(chips, d.note)
			}
			body = append(append(body, chips...), nil)
		}
		for _, l := range d.body {
			body = append(body, flow(l, w)...)
		}
		if len(d.body) > 0 {
			body = append(body, nil)
		}
		if d.word != "" {
			body = append(body, join(text("type ", plain), text(d.word, bold)), input(d.input, w))
			if d.wrong {
				body = append(body, text("That is not it. Nothing ran.", yellow))
			}
			body = append(body, nil)
		}
	}
	// Short of room, spacing goes first.
	for i := 0; i < len(body) && len(body)+2 > m.height-1; {
		if len(body[i]) == 0 {
			body = append(body[:i], body[i+1:]...)
		} else {
			i++
		}
	}
	t := clip(safe(title, bold), w-2)
	out := []line{join(text("╭─ ", plain), t, text(" "+strings.Repeat("─", max(w-1-lineWidth(t), 0))+"╮", plain))}
	for _, l := range body {
		out = append(out, join(text("│ ", plain), pad(l, w), text(" │", plain)))
	}
	return append(out, text("╰"+strings.Repeat("─", w+2)+"╯", plain))
}

// behind puts a dialog over the screen, with the screen dimmed.
func (m *Model) behind(screen []string, box []line) []string {
	top := max((len(screen)-len(box))/2, 0)
	w := lineWidth(box[0])
	at := (m.width - w) / 2
	for i, s := range screen {
		s = ansi.Strip(s)
		if i < top || i >= top+len(box) {
			screen[i] = faint.Render(s)
			continue
		}
		before := pad(text(ansi.Truncate(s, at, ""), faint), at)
		after := pad(text(ansi.TruncateLeft(s, at+w, ""), faint), m.width-at-w)
		screen[i] = render(join(before, box[i-top], after))
	}
	return screen
}

// ---- Help ----

func (m *Model) helpPage() *page {
	keys := map[screen][]hint{
		scrList: {{"↑ ↓", "move (also j k, PgUp PgDn, g G)"}, {"enter", "open a task, or something finished"},
			{"tab", "setup: agents and targets"}, {"q", "quit"}},
		scrTask: {{"r", "run it; you see the result before the agent does"}, {"x", "reject it, with a reason if you like"},
			{"s", "after a run: share the rows"}, {"o", "after a run: share only how it went"},
			{"enter", "on a run that may have run: mark it as seen"},
			{"e", "export a result's rows as CSV, for you: nothing is sent"},
			{"i", "details: times, token, where it connects"}, {"↑ ↓", "scroll (also j k, PgUp PgDn, space, g G)"},
			{"← →", "scroll wide rows"}, {"esc", "back; while it runs, cancel the run (it asks first)"}, {"tab", "back to the tasks, whatever is running"}},
		scrSetup:    {{"↑ ↓", "move"}, {"enter", "open an agent, the blocked keys or a target"}, {"tab", "back to the tasks"}},
		scrAgent:    {{"e", "change which targets it can use"}, {"n", "rename it"}, {"u", "unpair it"}, {"b", "unpair it and block its key"}, {"esc", "back"}},
		scrBlocked:  {{"u", "unblock the key"}, {"esc", "back"}},
		scrTarget:   {{"esc", "back"}},
		scrProblems: {{"↑ ↓", "scroll"}, {"esc", "back"}},
	}[m.screen]
	if _, ok := m.openPairing(); ok {
		keys = []hint{{"p", "pair it: name it and pick its targets"}, {"b", "block its key"}, {"esc", "back"}}
	}
	p := &page{head: []line{m.crumb("back", ""), bar(text("help", bold), nil, m.width), nil}, cursor: -1}
	for _, h := range keys {
		p.body = append(p.body, join(text("  ", plain), pad(text(" "+h.key+" ", keyStyle), len([]rune(h.key))+2),
			text(strings.Repeat(" ", max(8-len([]rune(h.key)), 1))+h.does, plain)))
	}
	p.body = append(p.body, nil, rule("remember", m.width))
	for _, s := range []string{
		"READ-ONLY and the badges are keyword checks and a session setting, not security. A database user that cannot write is.",
		"Characters that could mislead are drawn reversed, like the escape ^[ or \\u202e. Text that only looks like one is not.",
		"Targets are edited in config.toml.",
	} {
		p.body = append(p.body, indent(text(s, dim), m.width)...)
	}
	p.foot = []hint{{"any key", "close"}}
	return p
}
