package ops

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

type activeRun struct {
	once     sync.Once
	cancelCh chan struct{}
	killOnce sync.Once
	killCh   chan struct{}
}

func (r *activeRun) cancel() { r.once.Do(func() { close(r.cancelCh) }) }
func (r *activeRun) kill()   { r.killOnce.Do(func() { close(r.killCh) }) }

// dispatchLocked starts approved operations while their transport has a
// free slot, oldest approval first (spec §6.1 step 2).
func (c *Core) dispatchLocked() {
	if c.closed {
		return
	}
	var waiting []*Op
	for _, op := range c.ops {
		if op.St.State == AwaitingDispatch {
			waiting = append(waiting, op)
		}
	}
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].St.ApprovedAt.Before(*waiting[j].St.ApprovedAt) })
	for _, op := range waiting {
		if !c.checkLocked(op) {
			continue
		}
		t := c.cfg.Targets[op.Target]
		if c.slots[t.SlotKey()] >= c.limits[t.SlotKey()] {
			continue
		}
		c.startLocked(op, t)
	}
}

func (c *Core) startLocked(op *Op, t *config.Target) {
	now := c.now().UTC()
	op.St.State = Running
	op.St.StartedAt = &now
	// Running must be on disk, power loss included, before the transport
	// sends anything: a run that was forgotten could be approved twice.
	if err := c.store.saveState(op.Token, &op.St); err != nil {
		c.problemLocked(fmt.Sprintf("could not record the start of %s, so it was not run: %v", short(op.Token), err))
		c.failLocked(op, &RunRecord{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailInternal,
			Message: "could not record the run start, so nothing was run: " + err.Error()})
		return
	}
	if err := c.auditLocked("run_started", op, map[string]any{"decision": op.St.Decision}); err != nil {
		c.failLocked(op, &RunRecord{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailInternal,
			Message: "could not write the audit log, so nothing was run: " + err.Error()})
		return
	}
	f, err := os.OpenFile(filepath.Join(c.store.opDir(op.Token), "results.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		c.problemLocked(fmt.Sprintf("could not create the result spool for %s: %v", short(op.Token), err))
		c.failLocked(op, &RunRecord{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailInternal,
			Message: "could not create the result spool, so nothing was run: " + err.Error()})
		return
	}
	sp := newSpool(f)
	token := op.Token
	req := transport.Request{
		SQL: op.SQL, Timeout: time.Duration(op.Timeout) * time.Second, ReadOnly: op.ReadOnly, Expect: t.Expect,
		Progress: func(s string) { c.setProgress(token, s) },
	}
	x, err := t.Runner.Start(req, sp)
	if err != nil {
		sp.close()
		c.failLocked(op, &RunRecord{Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailTransport,
			Message: "the transport could not start: " + err.Error()})
		return
	}
	ar := &activeRun{cancelCh: make(chan struct{}), killCh: make(chan struct{})}
	c.runs[token] = ar
	c.slots[t.SlotKey()]++
	c.wg.Add(1)
	limit := req.Timeout + t.Runner.Grace()
	go c.supervise(op.Operation, t, ar, x, sp, limit)
	c.signal()
}

// failLocked ends an operation that never got to a result.
func (c *Core) failLocked(op *Op, rec *RunRecord) {
	now := c.now().UTC()
	op.St.State = Failed
	op.St.Code = rec.FailureCode
	op.St.Reason = rec.Message
	op.St.FinishedAt = &now
	op.St.Run = rec
	c.saveLocked(op)
	c.auditLocked("run", op, map[string]any{"status": rec.Status, "certainty": rec.Certainty, "code": rec.FailureCode, "message": rec.Message})
	c.signal()
}

func (c *Core) setProgress(token, s string) {
	c.pmu.Lock()
	c.progress[token] = s
	c.pmu.Unlock()
	c.signal()
}

// supervise waits for a run's Outcome, enforcing the hard deadline and
// cancellation (spec §12.1), then records it.
func (c *Core) supervise(op Operation, t *config.Target, ar *activeRun, x transport.Run, sp *spool, limit time.Duration) {
	defer c.wg.Done()
	hard := time.NewTimer(limit)
	defer hard.Stop()
	cancelCh := ar.cancelCh
	var cancelDeadline <-chan time.Time
	var out transport.Outcome
	killReason := ""
wait:
	for {
		select {
		case out = <-x.Done():
			break wait
		case <-cancelCh:
			cancelCh = nil // fire once
			x.Cancel()
			cancelDeadline = time.After(c.cancelWait)
		case <-cancelDeadline:
			killReason = "the run did not stop within seconds of being cancelled"
			break wait
		case <-hard.C:
			killReason = fmt.Sprintf("the run outlived its timeout plus %s grace", t.Runner.Grace())
			break wait
		case <-sp.failed:
			killReason = "results could not be stored: " + sp.errText()
			break wait
		case <-ar.killCh:
			killReason = "sql-pending was shutting down"
			break wait
		}
	}
	if killReason != "" {
		select {
		case out = <-x.Done(): // it had already ended: what it reported stands (§12.1)
			killReason = ""
		default:
		}
	}
	if killReason != "" {
		x.Kill()
		// Late Outcomes are ignored; drain so the transport never blocks.
		go func() {
			select {
			case <-x.Done():
			case <-time.After(time.Minute):
			}
		}()
		out = transport.Outcome{
			Status: transport.StatusFailed, Certainty: transport.MayHaveRun, FailureCode: transport.FailOutcomeUnknown,
			Message: "sql-pending stopped the run: " + killReason + "; the SQL may have run, possibly partly",
		}
	}
	sp.close()
	rec := judge(op, t.Expect, out, sp)
	rec.Output = filepath.Join(OutDir, op.Token+".txt")
	c.mu.Lock()
	decision := c.ops[op.Token].St.Decision
	c.mu.Unlock()
	if err := writeOutput(c.store, op, t, decision, rec); err != nil {
		c.mu.Lock()
		c.problemLocked(fmt.Sprintf("could not write the output files for %s: %v", short(op.Token), err))
		c.mu.Unlock()
		rec.Output = ""
		if rec.Status != transport.StatusFailed {
			// Any record that cannot be written fails the run (spec §6.2).
			rec.Status, rec.FailureCode = transport.StatusFailed, transport.FailOutcomeUnknown
			rec.Certainty = transport.MayHaveRun
			rec.Message = "the output file could not be written (" + err.Error() + "); the SQL ran, but its result is not delivered"
		}
	}
	c.finish(op.Token, t.SlotKey(), rec)
}

// judge turns a transport Outcome into the record the core trusts: the
// spool, the destination and the read-only session are checked again
// (spec §6.1 step 5, §6.2, §12.1).
func judge(op Operation, expect transport.Destination, out transport.Outcome, sp *spool) *RunRecord {
	rec := &RunRecord{
		Status: out.Status, Certainty: out.Certainty, Executed: out.Executed, FailureCode: out.FailureCode,
		Message: out.Message, Destination: out.Destination, ReadOnly: out.ReadOnly, SQLError: out.Error,
		DurationMs: out.Duration.Milliseconds(), Warnings: out.Warnings, Sets: sp.summary(), Unfinished: out.Unfinished,
	}
	rec.log = out.Log
	unknown := func(msg string) {
		rec.Status = transport.StatusFailed
		rec.Certainty = transport.MayHaveRun
		rec.FailureCode = transport.FailOutcomeUnknown
		rec.Message = msg
	}
	spoolErr := sp.errText()
	switch rec.Status {
	case transport.StatusOK, transport.StatusError, transport.StatusTimeout:
		switch {
		case spoolErr != "":
			unknown("results could not be stored (" + spoolErr + "); the SQL may have run, possibly partly")
		case out.Destination == nil:
			unknown("the transport did not report where it connected; the SQL may have run, possibly partly")
		case *out.Destination != expect:
			rec.Status = transport.StatusFailed
			rec.Certainty = transport.MayHaveRun
			rec.FailureCode = transport.FailWrongDestination
			rec.Message = fmt.Sprintf("connected to %s, not the expected %s; the SQL may have run there", out.Destination, expect)
		case op.ReadOnly && !out.ReadOnly:
			unknown("the database did not confirm a read-only session; the SQL may have run, possibly partly")
		}
	case transport.StatusFailed:
		if rec.FailureCode == "" {
			rec.FailureCode = transport.FailOutcomeUnknown
		}
		if rec.Certainty != transport.NotSent {
			rec.Certainty = transport.MayHaveRun
		}
	default:
		unknown(fmt.Sprintf("the transport reported an unknown status %q", rec.Status))
	}
	// With proof that nothing was sent there were no results to lose, so a
	// spool error doesn't put that in doubt.
	if spoolErr != "" && rec.Status == transport.StatusFailed && rec.FailureCode != transport.FailWrongDestination && rec.Certainty != transport.NotSent {
		rec.FailureCode = transport.FailOutcomeUnknown
	}
	return rec
}

func (c *Core) finish(token, group string, rec *RunRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	op := c.ops[token]
	delete(c.runs, token)
	c.slots[group]--
	c.pmu.Lock()
	delete(c.progress, token)
	c.pmu.Unlock()
	if rec.Status != transport.StatusFailed {
		now := c.now().UTC()
		next := op.St
		next.Run = rec
		next.FinishedAt = &now
		if next.Decision == Hold {
			next.State = Held
		} else {
			share := next.Decision == Respond
			next.State = Done
			next.Shared = &share
		}
		err := c.auditLocked("run", op, map[string]any{
			"status": rec.Status, "certainty": rec.Certainty, "executed": rec.Executed, "sets": rec.Sets,
			"duration_ms": rec.DurationMs, "destination": rec.Destination, "output": rec.Output,
		})
		if err == nil {
			err = c.persistLocked(op, &next)
		}
		if err == nil {
			op.St = next
		} else {
			// The result can't be recorded, so it is never delivered.
			failed := *rec
			failed.Status, failed.FailureCode, failed.Certainty = transport.StatusFailed, transport.FailOutcomeUnknown, transport.MayHaveRun
			failed.Message = "the result could not be recorded (" + err.Error() + "); the SQL ran, but its result is not delivered"
			rec = &failed
		}
	}
	if rec.Status == transport.StatusFailed {
		c.failLocked(op, rec)
	}
	c.signal()
	c.dispatchLocked()
}

// Quiesce stops new runs from starting. Call it as soon as shutdown
// begins; runs in flight carry on until Close.
func (c *Core) Quiesce() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

// Close stops every run in flight (each is recorded as outcome_unknown)
// and waits for them to be recorded.
func (c *Core) Close() {
	c.mu.Lock()
	c.closed = true
	for _, r := range c.runs {
		r.kill()
	}
	c.mu.Unlock()
	// Supervisors own the store until they have recorded their run; they
	// finish once Kill returns, which transports guarantee within seconds.
	c.wg.Wait()
	c.mu.Lock()
	c.retrySavesLocked()
	c.mu.Unlock()
}

// Unsaved lists what still isn't safely on disk. Ask after Close: the TUI
// is gone by then, so its problem list no longer reaches the approver.
func (c *Core) Unsaved() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	if c.agents.Unsaved() {
		out = append(out, "agents.toml could not be saved: the next start may undo recent access changes, including unpairs and blocks")
	}
	for _, op := range c.sortedLocked() {
		if op.dirty || op.resave {
			out = append(out, fmt.Sprintf("the state of request %s (%s) could not be saved: the next start may show an older one", short(op.Token), op.St.State))
		}
	}
	return out
}

// ---- The spool (spec §6.2) ----

var errSpoolClosed = errors.New("the run was already stopped")

type spool struct {
	mu     sync.Mutex
	f      *os.File
	w      *bufio.Writer
	sets   []SetSummary
	err    error
	closed bool
	failed chan struct{}
}

func newSpool(f *os.File) *spool {
	return &spool{f: f, w: bufio.NewWriterSize(f, 256<<10), failed: make(chan struct{})}
}

func (s *spool) failLocked(err error) error {
	if s.err == nil {
		s.err = err
		close(s.failed)
	}
	return err
}

func (s *spool) errText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		return ""
	}
	return s.err.Error()
}

func (s *spool) writeLocked(v any) error {
	if s.closed {
		return errSpoolClosed
	}
	if s.err != nil {
		return s.err
	}
	line, err := json.Marshal(v)
	if err != nil {
		return s.failLocked(err)
	}
	if _, err := s.w.Write(append(line, '\n')); err != nil {
		return s.failLocked(err)
	}
	return nil
}

type spoolLine struct {
	Type    string            `json:"type"`
	Columns []json.RawMessage `json:"columns,omitempty"`
	Values  []json.RawMessage `json:"values,omitempty"`
	Rows    *int64            `json:"rows,omitempty"`
}

func encodeValues(vs []transport.Value) []json.RawMessage {
	out := make([]json.RawMessage, len(vs))
	for i, v := range vs {
		out[i] = EncodeValue(v)
	}
	return out
}

// EncodeValue is a cell as the API carries it: null, a string, or
// {"b64": …} for bytes that are not valid UTF-8.
func EncodeValue(v transport.Value) json.RawMessage {
	if v.Null {
		return json.RawMessage("null")
	}
	if utf8.ValidString(v.S) {
		b, _ := json.Marshal(v.S)
		return b
	}
	b, _ := json.Marshal(map[string]string{"b64": base64.StdEncoding.EncodeToString([]byte(v.S))})
	return b
}

// DecodeValue reverses EncodeValue.
func DecodeValue(raw json.RawMessage) (transport.Value, error) {
	if string(raw) == "null" {
		return transport.Value{Null: true}, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return transport.Value{S: s}, nil
	}
	var b struct {
		B64 string `json:"b64"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return transport.Value{}, err
	}
	data, err := base64.StdEncoding.DecodeString(b.B64)
	return transport.Value{S: string(data)}, err
}

func (s *spool) ResultSet(cols []transport.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeLocked(spoolLine{Type: "result", Columns: encodeValues(cols)}); err != nil {
		return err
	}
	s.sets = append(s.sets, SetSummary{Columns: len(cols)})
	return nil
}

func (s *spool) Row(vs []transport.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sets) == 0 || s.sets[len(s.sets)-1].Affected != nil {
		return s.failLocked(errors.New("the transport sent a row outside a result set"))
	}
	if err := s.writeLocked(spoolLine{Type: "row", Values: encodeValues(vs)}); err != nil {
		return err
	}
	s.sets[len(s.sets)-1].Rows++
	return nil
}

func (s *spool) Affected(n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeLocked(spoolLine{Type: "affected", Rows: &n}); err != nil {
		return err
	}
	s.sets = append(s.sets, SetSummary{Affected: &n})
	return nil
}

// close flushes and closes the spool; later writes are refused.
func (s *spool) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if err := s.w.Flush(); err != nil {
		s.failLocked(err)
	}
	if err := s.f.Sync(); err != nil {
		s.failLocked(err)
	}
	if err := s.f.Close(); err != nil {
		s.failLocked(err)
	}
}

func (s *spool) summary() []SetSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SetSummary{}, s.sets...)
}

// readSpool calls fn for each line of an operation's results.
func readSpool(path string, fn func(line *spoolLine, raw []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 256<<10)
	for {
		raw, err := br.ReadBytes('\n')
		if len(raw) > 0 {
			var l spoolLine
			if jerr := json.Unmarshal(raw, &l); jerr != nil {
				return fmt.Errorf("corrupt result spool: %w", jerr)
			}
			if ferr := fn(&l, raw); ferr != nil {
				return ferr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
