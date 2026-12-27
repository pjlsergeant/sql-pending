package ops

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"

	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/escape"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// writeOutput writes out/<token>.txt (escaped, safe to cat) and
// out/<token>.jsonl (the raw result lines) (spec §10).
func writeOutput(s *Store, op Operation, t *config.Target, decision string, rec *RunRecord) error {
	spoolPath := filepath.Join(s.opDir(op.Token), "results.jsonl")
	if err := copyFile(spoolPath, s.Path(OutDir, op.Token+".jsonl")); err != nil {
		return err
	}
	tmp := s.Path(OutDir, op.Token+".txt.tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 256<<10)
	writeHeader(w, op, t, decision, rec)
	if err := writeTables(w, spoolPath); err != nil {
		fmt.Fprintf(w, "# could not read the results: %s\n", escape.OneLine(err.Error(), 0))
	}
	if rec.SQLError != nil {
		fmt.Fprintf(w, "ERROR %d: %s\n", rec.SQLError.Code, escape.String(rec.SQLError.Message, escape.Inline))
	}
	fmt.Fprintf(w, "# transport log (escaped; capped at 1 MB):\n")
	for _, line := range strings.Split(strings.TrimRight(escape.String(rec.log, escape.Layout), "\n"), "\n") {
		fmt.Fprintf(w, "#   %s\n", line)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path(OutDir, op.Token+".txt"))
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func writeHeader(w io.Writer, op Operation, t *config.Target, decision string, rec *RunRecord) {
	line := func(format string, a ...any) { fmt.Fprintf(w, "# "+format+"\n", a...) }
	line("token: %s   agent: %s   target: %s (%s)", op.Token, escape.OneLine(op.Agent, 0), op.Target, escape.OneLine(t.Label, 0))
	line("sha256: %s   target digest: %s", op.BodySHA256, op.TargetDigest)
	banner := "(no connection reported)"
	if rec.Destination != nil {
		banner = escape.OneLine(rec.Destination.String(), 0)
	}
	ro := ""
	if op.ReadOnly {
		ro = "   read-only session: " + fmt.Sprint(rec.ReadOnly)
	}
	line("banner: %s %s%s", escape.OneLine(t.Runner.Describe(), 0), banner, ro)
	rows := int64(0)
	for _, s := range rec.Sets {
		rows += s.Rows
	}
	line("ran: %s  duration: %.2fs  status: %s  certainty: %s  executed: %s  rows: %d  decision: %s",
		time.Now().UTC().Format(time.RFC3339), float64(rec.DurationMs)/1000, rec.Status, rec.Certainty, orDash(rec.Executed), rows, decision)
	if rec.FailureCode != "" {
		line("failure: %s", rec.FailureCode)
	}
	if rec.Message != "" {
		line("message: %s", escape.OneLine(rec.Message, 0))
	}
	for _, warn := range rec.Warnings {
		line("warning: %s", escape.OneLine(warn, 0))
	}
	line("why: %s", escape.OneLine(op.Why, 0))
	line("sql:")
	for _, l := range strings.Split(escape.String(op.SQL, escape.Layout), "\n") {
		line("  %s", l)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// cell is a value as tables show it, with its escapes marked.
func cell(v transport.Value) []escape.Segment {
	if v.Null {
		return []escape.Segment{{Text: "NULL"}}
	}
	return escape.Segments(v.S, escape.Inline)
}

func segWidth(segs []escape.Segment) int {
	n := 0
	for _, s := range segs {
		n += runewidth.StringWidth(s.Text)
	}
	return n
}

func joinSegs(segs []escape.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		b.WriteString(s.Text)
	}
	return b.String()
}

func writeTables(w io.Writer, spoolPath string) error {
	return TableLines(spoolPath, func(line []escape.Segment) error {
		_, err := fmt.Fprintln(w, joinSegs(line))
		return err
	})
}

// maxPad is the widest a column is padded to. Wider values are shown whole
// but don't widen the other rows: padding every row to one huge value could
// turn a small result into terabytes.
const maxPad = 80

// columns is what a first pass over a result set learns about its columns.
type columns struct {
	width   []int  // of the widest value, up to maxPad
	numeric []bool // every value looks like a number
}

// measure is the first pass over a spool: one entry per result, with no
// columns for statements that returned no result set.
func measure(spoolPath string) ([]columns, error) {
	var sets []columns
	err := readSpool(spoolPath, func(l *spoolLine, _ []byte) error {
		switch l.Type {
		case "result":
			c := columns{make([]int, len(l.Columns)), make([]bool, len(l.Columns))}
			for i, raw := range l.Columns {
				v, _ := DecodeValue(raw)
				c.width[i] = min(segWidth(cell(v)), maxPad)
				c.numeric[i] = true
			}
			sets = append(sets, c)
		case "affected":
			sets = append(sets, columns{})
		case "row":
			for i, raw := range l.Values {
				v, _ := DecodeValue(raw)
				if len(sets) > 0 && i < len(sets[len(sets)-1].width) {
					c := sets[len(sets)-1]
					c.width[i] = max(c.width[i], min(segWidth(cell(v)), maxPad))
					c.numeric[i] = c.numeric[i] && (v.Null || number.MatchString(v.S))
				}
			}
		}
		return nil
	})
	return sets, err
}

var number = regexp.MustCompile(`^[-+]?[0-9]{1,40}(\.[0-9]{1,40})?$`)

// ScreenLines draws each result set in an operation's spool for the TUI: a
// line of column names, a rule, then the rows, with numbers to the right.
// Affected-row counts, and the row counts of a lone result set, are left to
// the caller, which has them in the RunRecord. Escapes stay marked and
// memory stays flat, as in TableLines. data marks the lines that are rows
// of values, as against headings, rules and counts.
func ScreenLines(spoolPath string, emit func(line []escape.Segment, data bool) error) error {
	sets, err := measure(spoolPath)
	if err != nil {
		return err
	}
	set, rows, open := -1, int64(0), false
	row := func(raw []json.RawMessage, data bool) error {
		if set < 0 || set >= len(sets) {
			return fmt.Errorf("spool has a row outside a result set")
		}
		var line []escape.Segment
		for i, r := range raw {
			v, _ := DecodeValue(r)
			segs, pad, right := cell(v), 0, false
			if i < len(sets[set].width) {
				pad = max(sets[set].width[i]-segWidth(segs), 0)
				right = sets[set].numeric[i]
			}
			if i > 0 {
				line = append(line, escape.Segment{Text: "   "})
			}
			if right && pad > 0 {
				line = append(line, escape.Segment{Text: strings.Repeat(" ", pad)})
			}
			line = append(line, segs...)
			if !right && pad > 0 && i < len(raw)-1 {
				line = append(line, escape.Segment{Text: strings.Repeat(" ", pad)})
			}
		}
		return emit(line, data)
	}
	end := func() error {
		if !open || len(sets) == 1 {
			return nil
		}
		open = false
		if err := emit([]escape.Segment{{Text: fmt.Sprintf("(%d row%s)", rows, plural(rows))}}, false); err != nil {
			return err
		}
		return emit(nil, false)
	}
	err = readSpool(spoolPath, func(l *spoolLine, _ []byte) error {
		switch l.Type {
		case "result":
			if err := end(); err != nil {
				return err
			}
			set++
			rows, open = 0, true
			if err := row(l.Columns, false); err != nil {
				return err
			}
			width := 3 * max(len(l.Columns)-1, 0)
			for _, w := range sets[set].width {
				width += w
			}
			return emit([]escape.Segment{{Text: strings.Repeat("─", width)}}, false)
		case "row":
			rows++
			return row(l.Values, true)
		case "affected":
			set++
			return end()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return end()
}

// TableLines draws each result set in an operation's spool as a
// mysql-style table, one line at a time, keeping escapes marked so a
// screen can draw them apart from literal text. Two passes over the spool
// (widths, then rows), so memory stays flat.
func TableLines(spoolPath string, emit func([]escape.Segment) error) error {
	sets, err := measure(spoolPath)
	if err != nil {
		return err
	}
	text := func(s string) []escape.Segment { return []escape.Segment{{Text: s}} }
	set := -1
	var rows int64
	open := false
	rule := func() error {
		var b strings.Builder
		b.WriteByte('+')
		for _, n := range sets[set].width {
			b.WriteString(strings.Repeat("-", n+2))
			b.WriteByte('+')
		}
		return emit(text(b.String()))
	}
	tableRow := func(raw []json.RawMessage) error {
		line := text("|")
		for i, c := range raw {
			v, _ := DecodeValue(c)
			segs := cell(v)
			line = append(line, escape.Segment{Text: " "})
			line = append(line, segs...)
			pad := 0
			if i < len(sets[set].width) {
				pad = max(sets[set].width[i]-segWidth(segs), 0)
			}
			line = append(line, escape.Segment{Text: strings.Repeat(" ", pad) + " |"})
		}
		return emit(line)
	}
	end := func() error {
		if !open {
			return nil
		}
		open = false
		if err := rule(); err != nil {
			return err
		}
		if err := emit(text(fmt.Sprintf("%d row%s", rows, plural(rows)))); err != nil {
			return err
		}
		return emit(nil)
	}
	err = readSpool(spoolPath, func(l *spoolLine, _ []byte) error {
		switch l.Type {
		case "result":
			if err := end(); err != nil {
				return err
			}
			set++
			rows = 0
			open = true
			if err := rule(); err != nil {
				return err
			}
			if err := tableRow(l.Columns); err != nil {
				return err
			}
			return rule()
		case "row":
			rows++
			return tableRow(l.Values)
		case "affected":
			if err := end(); err != nil {
				return err
			}
			set++
			if err := emit(text(fmt.Sprintf("%d row%s affected", *l.Rows, plural(*l.Rows)))); err != nil {
				return err
			}
			return emit(nil)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return end()
}

func plural(n int64) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// SpoolPath is where an operation's results are spooled.
func (s *Store) SpoolPath(token string) string {
	return filepath.Join(s.opDir(token), "results.jsonl")
}
