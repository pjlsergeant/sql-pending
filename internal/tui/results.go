package tui

import (
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"

	"github.com/pjlsergeant/sql-pending/internal/escape"
	"github.com/pjlsergeant/sql-pending/internal/ops"
)

// vline is one line of results, compactly: its text, and the byte ranges
// that are escapes. Styling happens only for the lines on screen.
type vline struct {
	text string
	esc  []uint32 // start, end pairs
}

// viewer holds one operation's rows. They never change once a run is over.
type viewer struct {
	token string
	lines []vline
	data  []bool // which lines are rows of values, not headings or counts
	first int    // the first of those, or -1
	width int    // of the widest line
	note  string // set when not all of it is here: says so
	err   error
}

// At most this much is kept in memory, overhead included; the output file
// has everything.
const maxViewerBytes = 32 << 20

// vlineOverhead approximates a line's fixed memory cost.
const vlineOverhead = 64

var errViewerFull = errors.New("full")

type viewerMsg struct{ v *viewer }

type exportMsg struct {
	files []string
	err   error
}

// export writes the open result as CSV, off the UI thread.
func (m *Model) export(token string) tea.Cmd {
	return func() tea.Msg {
		files, err := m.core.Export(token)
		return exportMsg{files, err}
	}
}

// short is a path as it fits on the status line: whole if it can be, else
// from the sql-pending home down.
func (m *Model) short(path string, used int) string {
	if rel, err := filepath.Rel(m.info.Home, path); err == nil && len(path)+used > m.width-1 && !strings.HasPrefix(rel, "..") {
		return rel + " (in the sql-pending home)"
	}
	return path
}

// hasRows reports whether a finished run has result sets to show.
func hasRows(it ops.Item) bool {
	if it.St.Run == nil || it.St.NeedsAck() {
		return false
	}
	for _, s := range it.St.Run.Sets {
		if s.Affected == nil {
			return true
		}
	}
	return false
}

// loadRows starts loading the open task's rows, if it has any and they
// aren't here. It works off the UI thread, one load at a time, so big
// results never stall approvals.
func (m *Model) loadRows() tea.Cmd {
	it, ok := m.openItem()
	if !ok || !hasRows(it) || m.loading || (m.view != nil && m.view.token == it.Op.Token) {
		return nil
	}
	m.loading = true
	spool := m.core.Store().SpoolPath(it.Op.Token)
	return readRows(it.Op.Token, spool, filepath.Join(ops.OutDir, it.Op.Token+".txt"), maxViewerBytes)
}

func readRows(token, spool, out string, limit int) tea.Cmd {
	return func() tea.Msg {
		v := &viewer{token: token, first: -1}
		size := 0
		err := ops.ScreenLines(spool, func(l []escape.Segment, data bool) error {
			// Build the line only as far as the budget allows.
			var b strings.Builder
			var ranges []uint32
			room := limit - size - vlineOverhead
			full := false
			for _, sg := range l {
				cost := len(sg.Text)
				if sg.Escape {
					cost += 8
				}
				if b.Len()+4*len(ranges)+cost > room {
					full = true
					keep := max(room-b.Len()-4*len(ranges)-8, 0)
					keep = min(keep, len(sg.Text))
					for keep > 0 && keep < len(sg.Text) && !utf8.RuneStart(sg.Text[keep]) {
						keep--
					}
					if keep > 0 {
						if sg.Escape {
							ranges = append(ranges, uint32(b.Len()), uint32(b.Len()+keep))
						}
						b.WriteString(sg.Text[:keep])
					}
					break
				}
				if sg.Escape {
					ranges = append(ranges, uint32(b.Len()), uint32(b.Len()+len(sg.Text)))
				}
				b.WriteString(sg.Text)
			}
			if b.Len() > 0 || !full {
				// A row that is cut short has not been shown.
				if data && !full && v.first < 0 {
					v.first = len(v.lines)
				}
				v.lines = append(v.lines, vline{text: b.String(), esc: ranges})
				v.data = append(v.data, data && !full)
				v.width = max(v.width, runewidth.StringWidth(b.String()))
			}
			size += b.Len() + vlineOverhead + 4*len(ranges)
			if full {
				return errViewerFull
			}
			return nil
		})
		if errors.Is(err, errViewerFull) {
			v.note = "Only the first 32 MB is shown here. All of it is in " + out
			err = nil
		}
		v.err = err
		return viewerMsg{v}
	}
}

// visible renders columns [left, left+width) of the line, styling only
// what is on screen.
func (l vline) visible(left, width int, base lipgloss.Style) string {
	var b strings.Builder
	col, i, start := 0, 0, -1
	end := len(l.text)
	for i < len(l.text) {
		r, size := utf8.DecodeRuneInString(l.text[i:])
		w := runewidth.RuneWidth(r)
		if start < 0 && col >= left {
			start = i
		}
		if col+w > left+width {
			end = i
			break
		}
		col += w
		i += size
	}
	if start < 0 {
		return ""
	}
	pos := start
	for j := 0; j+1 < len(l.esc); j += 2 {
		a, z := max(int(l.esc[j]), start), min(int(l.esc[j+1]), end)
		if a >= z {
			continue
		}
		if a > pos {
			b.WriteString(base.Render(l.text[pos:a]))
		}
		b.WriteString(base.Reverse(true).Render(l.text[a:z]))
		pos = z
	}
	if pos < end {
		b.WriteString(base.Render(l.text[pos:end]))
	}
	return b.String()
}

// rowShown reports whether a row of values is on screen, given where the
// rows start and which lines of the page show. A result with no rows at all
// counts once its start is on screen.
func (v *viewer) rowShown(start, top, avail int) bool {
	if v.first < 0 {
		if v.note != "" {
			return false // there are rows; none could be shown
		}
		return start >= top && start < top+avail
	}
	for i := max(top-start, 0); i < min(top+avail-start, len(v.lines)); i++ {
		if v.data[i] {
			return true
		}
	}
	return false
}
