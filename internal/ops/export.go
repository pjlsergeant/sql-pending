package ops

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// ExportsDir is where the approver's own copies of results go.
const ExportsDir = "exports"

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Export writes an operation's result sets as CSV files under exports/, one
// per result set, for the approver's own use. It changes nothing for the agent, and
// works whether or not the rows were shared with it. It returns the files.
func (c *Core) Export(token string) ([]string, error) {
	c.mu.Lock()
	op := c.ops[token]
	if op == nil || op.St.Run == nil {
		c.mu.Unlock()
		return nil, errors.New("there is no result to export")
	}
	at := c.now()
	if op.St.FinishedAt != nil {
		at = *op.St.FinishedAt
	}
	name := fmt.Sprintf("%s-%s-%s-%s", at.Local().Format("20060102-150405"),
		clean(op.Agent), clean(op.Target), token[:min(len(token), 8)])
	c.mu.Unlock()

	// The spool is complete once Run is set, and is never rewritten, so it
	// is read without the lock: a big result must not stall agents.
	files, err := exportCSV(c.store.SpoolPath(token), c.store.Path(ExportsDir), name)
	if err != nil {
		if len(files) > 0 { // a rename failed partway: say what is there
			c.mu.Lock()
			if op := c.ops[token]; op != nil {
				c.auditLocked("exported", op, map[string]any{"files": files, "incomplete": true})
			}
			c.mu.Unlock()
			return nil, fmt.Errorf("%w (%d file%s were written to %s)", err, len(files), plural(int64(len(files))), filepath.Dir(files[0]))
		}
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("this result has no rows to export")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if op := c.ops[token]; op != nil {
		c.auditLocked("exported", op, map[string]any{"files": files})
	}
	return files, nil
}

func clean(s string) string {
	s = strings.Trim(unsafeName.ReplaceAllString(s, "-"), "-.")
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" {
		return "x"
	}
	return s
}

// exportCSV writes each result set in a spool to dir/name[-N].csv. Values
// are written as the database sent them, with two exceptions that CSV
// forces: NULL becomes an empty cell, and a cell a spreadsheet would run as
// a formula gets a leading apostrophe (see csvCell). out/<token>.jsonl stays
// the exact copy. Each file is written beside its place and renamed into
// it, so an export that fails never harms an earlier one.
func exportCSV(spoolPath, dir, name string) (files []string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	sets, err := measure(spoolPath)
	if err != nil {
		return nil, err
	}
	var (
		f     *os.File
		w     *bufio.Writer
		dest  string
		n     int
		ready [][2]string // written whole: temporary name, final name
	)
	closeSet := func() error {
		if f == nil {
			return nil
		}
		err := w.Flush()
		if e := f.Sync(); err == nil {
			err = e
		}
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(f.Name())
		} else {
			ready = append(ready, [2]string{f.Name(), dest})
		}
		f, w = nil, nil
		return err
	}
	defer func() {
		if f != nil { // stopped partway: this set is not kept
			f.Close()
			os.Remove(f.Name())
			f = nil
		}
	}()
	record := func(raw []json.RawMessage) error {
		if w == nil {
			return errors.New("spool has a row outside a result set")
		}
		for i, r := range raw {
			v, err := DecodeValue(r)
			if err != nil {
				return err
			}
			if i > 0 {
				w.WriteByte(',')
			}
			// A lone empty cell is quoted: a blank line is not a record.
			w.WriteString(csvField(csvCell(v.S), len(raw) == 1))
		}
		_, err := w.WriteString("\n")
		return err
	}
	err = readSpool(spoolPath, func(l *spoolLine, _ []byte) error {
		switch l.Type {
		case "result":
			if err := closeSet(); err != nil {
				return err
			}
			n++
			dest = filepath.Join(dir, name+".csv")
			if len(sets) > 1 {
				dest = filepath.Join(dir, fmt.Sprintf("%s-%d.csv", name, n))
			}
			var err error
			if f, err = os.CreateTemp(dir, ".export-*"); err != nil { // mode 0600
				return err
			}
			w = bufio.NewWriterSize(f, 256<<10)
			return record(l.Columns)
		case "row":
			return record(l.Values)
		case "affected":
			return closeSet()
		}
		return nil
	})
	if err == nil {
		err = closeSet()
	}
	// All of it or none: nothing takes its place until every set is whole.
	for i, r := range ready {
		if err == nil {
			if err = os.Rename(r[0], r[1]); err == nil {
				files = append(files, r[1])
				continue
			}
		}
		for _, rest := range ready[i:] {
			os.Remove(rest[0])
		}
		break
	}
	return files, err
}

// csvField quotes a cell where CSV needs it (RFC 4180).
func csvField(s string, alone bool) string {
	if (s == "" && !alone) || (s != "" && !strings.ContainsAny(s, ",\"\r\n") && s[0] != ' ' && s[len(s)-1] != ' ') {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// csvCell guards a value against being run as a formula by a spreadsheet:
// the SQL is an agent's, so the values and column names can be too. A cell
// gets a leading apostrophe if, after any leading spaces, control or
// invisible characters (a byte-order mark, say, which an import would
// swallow), it starts with = or @, or with + or - and isn't a plain number;
// or if it starts with a tab or carriage return.
func csvCell(s string) string {
	rest := strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zs)
	})
	switch {
	case s == "":
		return s
	case s[0] == '\t' || s[0] == '\r':
		return "'" + s
	case rest == "":
		return s
	case rest[0] == '=' || rest[0] == '@':
		return "'" + s
	case (rest[0] == '+' || rest[0] == '-') && !plainNumber.MatchString(s):
		return "'" + s
	}
	return s
}

var plainNumber = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
