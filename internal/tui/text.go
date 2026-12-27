package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"

	"github.com/pjlsergeant/sql-pending/internal/escape"
	"github.com/pjlsergeant/sql-pending/internal/sqlscan"
)

// seg is a run of display text with one style. Text is already safe:
// every piece of outside text goes through escape first.
type seg struct {
	text  string
	style lipgloss.Style
}

// esc makes outside text safe, drawing escapes in reverse video so they
// can be told apart from literal text that merely looks like one.
func esc(s string, mode escape.Mode, base lipgloss.Style) []seg {
	var out []seg
	for _, sg := range escape.Segments(s, mode) {
		st := base
		if sg.Escape {
			st = base.Reverse(true)
		}
		out = append(out, seg{sg.Text, st})
	}
	return out
}

// safe is esc for one line of text.
func safe(s string, base lipgloss.Style) line { return esc(s, escape.Inline, base) }

func render(segs []seg) string {
	var b strings.Builder
	for _, s := range segs {
		if s.text != "" {
			b.WriteString(s.style.Render(s.text))
		}
	}
	return b.String()
}

// wrapWords lays segments out in lines of at most width columns, breaking
// at newlines and, where it can, after a space. Every character is kept.
func wrapWords(segs []seg, width int) []line {
	lines, _ := wrapMarked(segs, width)
	return lines
}

// wrapMarked is wrapWords, and says which lines carry on the one before.
func wrapMarked(segs []seg, width int) (lines []line, carried []bool) {
	width = max(width, 1)
	type cell struct {
		r   rune
		w   int
		seg int
	}
	emit := func(cells []cell, more bool) {
		var l line
		for i := 0; i < len(cells); {
			j := i
			var b strings.Builder
			for j < len(cells) && cells[j].seg == cells[i].seg {
				b.WriteRune(cells[j].r)
				j++
			}
			l = append(l, seg{b.String(), segs[cells[i].seg].style})
			i = j
		}
		lines, carried = append(lines, l), append(carried, more)
	}
	var cur []cell
	col, lastBreak := 0, 0 // lastBreak: cells before it can stay on this line
	more, inked := false, false
	for si, s := range segs {
		for _, r := range s.text {
			if r == '\n' {
				emit(cur, more)
				cur, col, lastBreak, more, inked = nil, 0, 0, false, false
				continue
			}
			w := runewidth.RuneWidth(r)
			if col+w > width && len(cur) > 0 {
				at := len(cur)
				if lastBreak > 0 && r != ' ' {
					at = lastBreak
				}
				emit(cur[:at:at], more)
				cur = append([]cell(nil), cur[at:]...)
				col, lastBreak, more = 0, 0, true
				inked = len(cur) > 0
				for _, c := range cur {
					col += c.w
				}
			}
			cur = append(cur, cell{r, w, si})
			col += w
			if r != ' ' {
				inked = true
			} else if inked { // never break inside an indent
				lastBreak = len(cur)
			}
		}
	}
	if len(cur) > 0 || len(lines) == 0 {
		emit(cur, more)
	}
	return lines, carried
}

var keywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`SELECT FROM WHERE AND OR NOT INSERT UPDATE DELETE REPLACE INTO VALUES SET JOIN
		LEFT RIGHT INNER OUTER CROSS ON USING GROUP BY ORDER HAVING LIMIT OFFSET AS UNION ALL DISTINCT CREATE ALTER
		DROP TABLE INDEX VIEW TRUNCATE WITH CASE WHEN THEN ELSE END IN IS NULL LIKE BETWEEN EXISTS START TRANSACTION
		COMMIT ROLLBACK BEGIN SHOW DESCRIBE DESC ASC EXPLAIN USE LOCK UNLOCK CALL DO LOAD GRANT REVOKE RENAME FOR
		DUPLICATE KEY PRIMARY OUTFILE DUMPFILE READ ONLY WRITE SESSION GLOBAL HANDLER XA SAVEPOINT`) {
		keywords[k] = true
	}
}

// sqlSegs highlights SQL. If it can't be tokenized (the UNPARSEABLE badge
// says so), it is drawn plain.
func sqlSegs(sql string) []seg {
	toks, err := sqlscan.Tokenize(sql)
	if err != nil {
		return esc(sql, escape.Layout, plain)
	}
	var out []seg
	for _, t := range toks {
		st := plain
		switch t.Kind {
		case sqlscan.TokWord:
			if keywords[strings.ToUpper(t.Text)] {
				st = kwStyle
			}
		case sqlscan.TokString:
			st = stringStyle
		case sqlscan.TokQuotedIdent:
			st = identStyle
		case sqlscan.TokComment:
			st = commentStyle
			if t.Executable {
				st = execStyle
			}
		case sqlscan.TokNumber:
			st = numberStyle
		}
		out = append(out, esc(t.Text, escape.Layout, st)...)
	}
	return out
}
