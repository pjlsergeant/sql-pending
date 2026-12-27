package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/pjlsergeant/sql-pending/internal/config"
)

// setupRows is what the setup cursor can be on, top to bottom.
func (m *Model) setupRows() []string {
	var out []string
	for _, fp := range m.agentsByName() {
		out = append(out, "agent:"+fp)
	}
	if len(m.snap.Blocked) > 0 {
		out = append(out, "blocked:")
	}
	for _, n := range m.cfg.TargetNames() {
		out = append(out, "target:"+n)
	}
	return out
}

func (m *Model) agentsByName() []string {
	var fps []string
	for fp := range m.snap.Agents {
		fps = append(fps, fp)
	}
	sort.Slice(fps, func(i, j int) bool { return m.snap.Agents[fps[i]].Name < m.snap.Agents[fps[j]].Name })
	return fps
}

const nameWidth = 17

func (m *Model) setupPage() *page {
	p := &page{head: []line{bar(text("setup", bold), nil, m.width), nil}, cursor: -1}
	keys := m.setupRows()
	at := moved(keys, m.setupKey, 0)
	p.toEnd = len(keys) > 0 && at == keys[len(keys)-1]
	add := func(l ...line) { p.body = append(p.body, l...) }
	pick := func(key string, l line) {
		mark := "   "
		if key == at {
			mark, p.cursor = " ▶ ", len(p.body)
			l = paint(pad(join(text(mark, bold), l), m.width), selBack, barText)
		} else {
			l = join(text(mark, plain), l)
		}
		add(l)
	}

	// The grid shows whole names or nothing: a cut one could be another's.
	targets := m.cfg.TargetNames()
	grid, room := true, m.width-3-nameWidth
	for _, s := range targets {
		room -= len(s) + 4
	}
	if room < 0 || len(targets) == 0 {
		grid = false
	}
	head := pad(text("   AGENTS", dim), 3+nameWidth)
	if grid {
		for _, s := range targets {
			head = append(head, seg{s + "    ", dim})
		}
	} else {
		head = append(head, seg{"CAN USE", dim})
	}
	add(head)
	for _, fp := range m.agentsByName() {
		a := m.snap.Agents[fp]
		l := pad(clip(safe(a.Name, bold), nameWidth-1), nameWidth)
		if grid {
			for _, s := range targets {
				dot := seg{"○", dim}
				if a.Allowed(s) {
					dot = seg{"●", orange}
				}
				l = append(l, dot, seg{strings.Repeat(" ", len(s)+3), plain})
			}
		} else {
			l = join(l, text(fmt.Sprintf("%d of %d  ", len(a.Targets), len(targets)), plain), text(strings.Join(a.Targets, ", "), dim))
		}
		pick("agent:"+fp, l)
	}
	if len(m.snap.Agents) == 0 {
		add(text("   No agents yet. One that asks to pair shows up as a task.", dim))
	}
	if n := len(m.snap.Blocked); n > 0 {
		pick("blocked:", text(fmt.Sprintf("%d blocked key%s", n, plural(n)), dim))
	}

	add(nil, rule("targets · config.toml", m.width))
	for _, s := range targets {
		t := m.cfg.Targets[s]
		w := max(nameWidth, len(s)+2)
		pick("target:"+s, join(line{m.marker(s), {" ", plain}}, pad(text(s, plain), w), pad(line{targetChip(t)}, 12), text("confirm: "+confirmText(t), dim)))
	}
	if len(targets) == 0 {
		add(indent(join(text("None yet: add [targets.<name>] tables to ", yellow), safe(config.Path(m.info.Home), yellow), text(" and restart.", yellow)), m.width)...)
	}

	add(nil, rule("this server", m.width))
	add(m.detail("home", safe(m.info.Home, plain))...)
	add(m.detail("listens on", safe(m.info.Listen, plain))...)
	add(m.detail("server key", safe(m.info.ServerFingerprint, plain))...)
	if len(m.info.Notes) > 0 {
		add(nil)
		for _, n := range m.info.Notes {
			add(indent(join(text("⚠ ", yellow), safe(n, dim)), m.width)...)
		}
	}
	p.foot = []hint{{"enter", "open"}, {"tab", "tasks"}, {"?", "help"}}
	return p
}

func targetChip(t *config.Target) seg {
	if t.ReadOnly {
		return readChip()
	}
	return seg{" ⚠ WRITE ", chipWrite}
}

func confirmText(t *config.Target) string {
	switch {
	case t.ConfirmWord != "":
		return "type " + t.ConfirmWord
	case t.ReadOnly:
		return "press y"
	}
	return "press y; writes, type its name"
}

func (m *Model) agentPage() *page {
	a, ok := m.snap.Agents[m.agentFP]
	p := &page{head: []line{m.crumb("setup", "agent"), bar(safe(a.Name, bold), text("paired", plain), m.width), nil}, cursor: -1}
	if !ok {
		p.foot = []hint{{"esc", "back"}}
		return p
	}
	add := func(l ...line) { p.body = append(p.body, l...) }
	if m.over == ovRename {
		add(label("NAME", m.width), well(input(m.rename, min(46, m.width-wellMargin)), m.width), nil)
		p.cursor = 1 // the field stays in view while it has the keys
	}
	add(label("CAN USE", m.width))
	for _, s := range a.Targets {
		add(well(m.targetLine(s, true, s == a.DefaultTarget), m.width))
	}
	if len(a.Targets) == 0 {
		add(well(text("nothing", dim), m.width))
	}
	n := 0
	for _, it := range m.snap.Items {
		if it.Op.Fingerprint == m.agentFP && it.Op.PairingID == a.PairingID {
			n++
		}
	}
	add(nil, text(fmt.Sprintf(" paired %s · %d request%s", a.PairedAt.Local().Format("Jan 2 15:04"), n, plural(n)), dim))
	add(indent(safe(m.agentFP, dim), m.width)...)
	p.foot = []hint{{"e", "targets"}, {"n", "rename"}, {"u", "unpair"}, {"b", "block"}, {"esc", "back"}}
	return p
}

// targetLine is one target an agent can or can't use.
func (m *Model) targetLine(name string, on, def bool) line {
	l := text("○ ", dim)
	if on {
		l = text("● ", orange)
	}
	l = join(l, pad(text(name, plain), max(nameWidth, len(name)+2)))
	if t := m.cfg.Targets[name]; t != nil {
		l = append(l, targetChip(t))
	} else {
		l = join(l, text("no longer in config.toml", dim))
	}
	if def {
		l = join(l, text("  default", dim))
	}
	return l
}

func (m *Model) blockedPage() *page {
	p := &page{head: []line{m.crumb("setup", "blocked"), bar(text("blocked keys", bold), nil, m.width), nil}, cursor: -1}
	at := moved(m.snap.Blocked, m.blockedSel, 0)
	for _, fp := range m.snap.Blocked {
		l := join(text("   ", plain), safe(fp, plain))
		if fp == at {
			p.cursor = len(p.body)
			l = paint(pad(join(text(" ▶ ", bold), safe(fp, bold)), m.width), selBack, barText)
		}
		p.body = append(p.body, l)
	}
	p.foot = []hint{{"u", "unblock"}, {"esc", "back"}}
	if len(m.snap.Blocked) == 0 {
		p.body = []line{text("   None.", dim)}
		p.foot = p.foot[1:]
	}
	return p
}

func (m *Model) targetPage() *page {
	t := m.cfg.Targets[m.target]
	p := &page{head: []line{m.crumb("setup", "target"), bar(m.targetTitle(m.target), access(t.ReadOnly), m.width), nil}, cursor: -1}
	add := func(l ...line) { p.body = append(p.body, l...) }
	add(m.detail("agents see", safe(t.Description, plain))...)
	add(m.detail("connects", safe(t.Expect.String(), plain))...)
	add(m.detail("plugin", safe(plugin(t), plain))...)
	limit := fmt.Sprintf("%ds", t.MaxTimeout)
	if n := t.Runner.MaxConcurrent(); n > 1 {
		limit += fmt.Sprintf(" · %d at a time", n)
	} else {
		limit += " · one at a time"
	}
	if t.ConcurrencyGroup != "" {
		limit += ", shared with group " + t.ConcurrencyGroup
	}
	add(m.detail("limit", text(limit, plain))...)
	add(m.detail("confirm", text(confirmText(t), plain))...)
	var names []string
	for _, fp := range m.agentsByName() {
		if a := m.snap.Agents[fp]; a.Allowed(m.target) {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		names = []string{"none"}
	}
	add(m.detail("agents", safe(strings.Join(names, ", "), plain))...)
	if t.ReadOnly {
		add(nil)
		if t.CredentialsReadOnly {
			add(indent(text("You said its database user cannot write (credentials_read_only). The app cannot check that.", dim), m.width)...)
		} else {
			add(indent(join(text("⚠ ", yellow), text("Session setting only. Use a database user that cannot write, then set credentials_read_only = true.", plain)), m.width)...)
		}
	}
	p.foot = []hint{{"esc", "back"}}
	return p
}

// pairPage is the form for pairing an agent, or changing its targets.
func (m *Model) pairPage() *page {
	f := m.pair
	p := &page{cursor: -1}
	if f.existing {
		a := m.snap.Agents[f.fp]
		p.head = []line{m.crumb("setup", "agent"), bar(safe(a.Name, bold), text("targets", plain), m.width), nil}
	} else {
		p.head = []line{m.crumb("tasks", "pairing"), bar(text("pair this agent", bold), safe(shortFP(f.fp), dim), m.width), nil}
		lead := "  "
		if f.focus == 0 {
			lead, p.cursor = "▶ ", 1
		}
		name := input(f.name, min(46, m.width-wellMargin-2))
		if f.focus != 0 {
			name = safe(f.name.Value(), plain)
		}
		p.body = append(p.body, label("NAME", m.width), well(join(text(lead, bold), name), m.width), nil)
	}
	p.body = append(p.body, label("CAN USE", m.width))
	for i, s := range f.targets {
		lead := "  "
		if f.focus == i+1 {
			lead, p.cursor = "▶ ", len(p.body)
		}
		p.body = append(p.body, well(join(text(lead, bold), m.targetLine(s, f.checked[s], f.def == s)), m.width))
	}
	if len(f.targets) == 0 {
		p.body = append(p.body, well(text("no targets in config.toml yet", dim), m.width))
	}
	save := "pair"
	if f.existing {
		save = "save"
	}
	if f.focus == 0 {
		p.foot = []hint{{"tab", "targets"}, {"enter", save}, {"esc", "cancel"}}
	} else {
		p.foot = []hint{{"space", "allow"}, {"d", "default"}, {"enter", save}, {"esc", "cancel"}}
	}
	return p
}

func shortFP(fp string) string {
	fp = strings.TrimPrefix(fp, "sha256//")
	if len(fp) > 8 {
		return fp[:8] + "…"
	}
	return fp
}
