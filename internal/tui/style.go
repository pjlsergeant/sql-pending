package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/pjlsergeant/sql-pending/internal/sqlscan"
)

// color gives one value per terminal capability, so nothing is left to
// automatic conversion: that can turn an amber into red. An empty 16-colour
// value means the terminal's own colour.
func color(truecolor, ansi256, ansi string) lipgloss.CompleteColor {
	return lipgloss.CompleteColor{TrueColor: truecolor, ANSI256: ansi256, ANSI: ansi}
}

func fg(c lipgloss.TerminalColor) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }

func chipStyle(back, text lipgloss.TerminalColor) lipgloss.Style {
	return lipgloss.NewStyle().Background(back).Foreground(text).Bold(true)
}

// Red means something went wrong (a run that may have run, a failed save),
// and nothing else. Writes are amber. Every colour also has a word or a
// symbol, so the screens read the same without colour.
var (
	plain  = lipgloss.NewStyle()
	bold   = lipgloss.NewStyle().Bold(true)
	dim    = fg(color("#8b94a8", "246", ""))
	faint  = fg(color("#5a6274", "241", "8")) // the screen behind a dialog
	green  = fg(color("#7fdc9a", "114", "2"))
	yellow = fg(color("#f1cf72", "221", "3"))
	orange = fg(color("#f0a04b", "215", "3"))
	amber  = fg(color("#f0b429", "214", "3")).Bold(true)

	redColor = color("#b3261e", "124", "1")
	redText  = fg(color("#ff7b72", "203", "9")).Bold(true)

	wellBack = color("#1c2130", "235", "")
	wellText = color("#dfe3ec", "254", "")
	barBack  = color("#2b3345", "237", "8")
	barText  = color("#ffffff", "231", "15")
	selBack  = color("#262d40", "236", "")

	chipWrite   = chipStyle(color("#4a3a10", "58", ""), color("#ffd166", "221", "3"))
	chipNoWhere = chipStyle(color("#e0a526", "178", "3"), color("#1a1300", "16", "0"))
	chipRead    = chipStyle(color("#243a5e", "24", ""), color("#a9c8ff", "153", "4"))
	chipDone    = chipStyle(color("#1d4a33", "22", ""), color("#9fe3b8", "151", "2"))
	chipAlarm   = chipStyle(redColor, barText)
	keyStyle    = chipStyle(color("#3a4358", "239", "8"), barText)

	kwStyle      = fg(color("#8fc1ff", "111", "4")).Bold(true)
	stringStyle  = fg(color("#87d787", "114", "2"))
	identStyle   = fg(color("#d7af87", "180", ""))
	commentStyle = fg(color("#8b94a8", "246", ""))
	execStyle    = fg(color("#ff5fff", "207", "5")).Bold(true)
	numberStyle  = fg(color("#f0c48a", "222", ""))
)

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// line is one screen line, before it is drawn.
type line = []seg

func text(s string, st lipgloss.Style) line { return line{{s, st}} }

func join(parts ...line) line {
	var out line
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func lineWidth(l line) int {
	var b strings.Builder
	for _, s := range l {
		b.WriteString(s.text)
	}
	return ansi.StringWidth(b.String())
}

// clip cuts a line to width columns, marking the cut.
func clip(l line, width int) line {
	if lineWidth(l) <= width {
		return l
	}
	var out line
	room := max(width-1, 0)
	for _, s := range l {
		if w := ansi.StringWidth(s.text); w > room {
			return append(out, seg{ansi.Truncate(s.text, room, "") + "…", s.style})
		} else {
			room -= w
		}
		out = append(out, s)
	}
	return out
}

// pad cuts or fills a line to exactly width columns.
func pad(l line, width int) line {
	l = clip(l, width)
	if n := width - lineWidth(l); n > 0 {
		l = append(append(line{}, l...), seg{strings.Repeat(" ", n), plain})
	}
	return l
}

// between puts right at the right-hand edge, cutting left to make room.
func between(left, right line, width int) line {
	gap := 0
	if len(right) > 0 {
		gap = 1
	}
	return join(pad(clip(left, max(width-lineWidth(right)-gap, 0)), max(width-lineWidth(right), 0)), right)
}

// paint gives a line a background, and a text colour where it has none, so
// it is readable whatever the terminal's own colours are.
func paint(l line, back, front lipgloss.TerminalColor) line {
	out := make(line, len(l))
	for i, s := range l {
		if _, unset := s.style.GetBackground().(lipgloss.NoColor); unset {
			s.style = s.style.Background(back)
		}
		if _, unset := s.style.GetForeground().(lipgloss.NoColor); unset {
			s.style = s.style.Foreground(front)
		}
		out[i] = s
	}
	return out
}

func bar(left, right line, width int) line {
	return paint(between(join(text(" ", plain), left), join(right, text(" ", plain)), width), barBack, barText)
}

// Wells are indented by two columns, with one of padding inside.
const wellMargin = 6

func well(l line, width int) line { return wellWith("  ", l, width) }

// wellWith is a well with something in its left margin.
func wellWith(margin string, l line, width int) line {
	in := paint(pad(join(text(" ", plain), l), width-4), wellBack, wellText)
	return join(text(margin, dim), in, text("  ", plain))
}

func label(s string, width int) line { return well(text(s, dim), width) }

func rule(s string, width int) line {
	return text(" ── "+s+" "+strings.Repeat("─", max(width-6-len(s), 0)), dim)
}

// indent wraps text at words, one column in from the edge.
func indent(l line, width int) []line {
	var out []line
	for _, w := range flow(l, width-2) {
		out = append(out, join(text(" ", plain), w))
	}
	return out
}

// flow is wrapWords for reading: a line that carries on doesn't start with
// the space it was broken at.
func flow(l line, width int) []line {
	lines, carried := wrapMarked(l, width)
	for i, w := range lines {
		if carried[i] && len(w) > 0 && strings.HasPrefix(w[0].text, " ") {
			lines[i] = append(line{{w[0].text[1:], w[0].style}}, w[1:]...)
		}
	}
	return lines
}

// Kinds of badge.
var writeBadges = []string{sqlscan.Write, sqlscan.DDL, sqlscan.WritesFile, sqlscan.Unparseable, sqlscan.ExecutableComment,
	sqlscan.SessionChange, sqlscan.TransactionMode}

// mainBadge is the badge that says most about a request, or "" for a read.
func mainBadge(badges []string) string {
	for _, want := range writeBadges {
		for _, b := range badges {
			if b == want {
				return b
			}
		}
	}
	return ""
}

func readChip() seg { return seg{" READ ", chipRead} }

// kindChip is a request's chip on the task list.
func kindChip(badges []string) seg {
	b := mainBadge(badges)
	if b == "" {
		return readChip()
	}
	return seg{" ⚠ " + b + " ", chipWrite}
}

func badgeChips(badges []string, statements int) line {
	an := &sqlscan.Analysis{Statements: statements, Badges: badges}
	var out line
	for _, b := range badges {
		st := chipWrite
		if b == sqlscan.NoWhere {
			st = chipNoWhere
		}
		out = append(out, seg{" ⚠ " + an.Label(b) + " ", st})
	}
	return out
}

// wrapChips spaces chips out over as many lines as they need.
func wrapChips(chips line, width int) []line {
	var out []line
	var cur line
	for _, c := range chips {
		if len(cur) > 0 && lineWidth(cur)+1+ansi.StringWidth(c.text) > width {
			out, cur = append(out, cur), nil
		}
		if len(cur) > 0 {
			cur = append(cur, seg{" ", plain})
		}
		cur = append(cur, c)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
