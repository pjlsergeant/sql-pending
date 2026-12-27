package ops

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/durable"
	"github.com/pjlsergeant/sql-pending/internal/request"
	"github.com/pjlsergeant/sql-pending/internal/sqlscan"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// Rejection codes.
const (
	HumanDenied   = "human_denied"
	Withdrawn     = "withdrawn"
	AccessRevoked = "access_revoked"
	TargetChanged = "target_changed"
	TargetRemoved = "target_removed"
)

// Op is one operation as the core holds it.
type Op struct {
	Operation
	St State
	// dirty: a safe transition (reject, expire, fail) took effect here but
	// is not on disk yet. Nobody is told about it until it is; Tick retries.
	dirty bool
	// resave: the state is on disk, but might not survive a power loss. It
	// stands, so agents needn't wait; Tick writes it again.
	resave bool
}

// Alert is something that should ring the bell and run notify_command.
type Alert struct {
	Kind   string // "request" or "pairing"
	Agent  string // "" for an unpaired client
	Target string
	Token  string
}

// Core is the operation core. Every state change goes through mu and is on
// disk before anyone is told about it.
type Core struct {
	mu     sync.Mutex
	store  *Store
	cfg    *config.Config
	agents *agents.Registry
	ops    map[string]*Op
	idem   map[string]string // owner + key → token
	runs   map[string]*activeRun
	slots  map[string]int // in use, by concurrency group
	limits map[string]int
	wg     sync.WaitGroup
	closed bool

	pmu      sync.Mutex // guards progress: transports call Progress from anywhere
	progress map[string]string

	problems []Problem
	changed  chan struct{}
	alertMu  sync.Mutex
	alertQ   []Alert
	alertSig chan struct{}

	now func() time.Time
	// cancelWait is how long a cancelled run has to deliver its Outcome.
	cancelWait time.Duration
}

// Problem is something the approver must see (a failed disk write, a bug).
type Problem struct {
	At      time.Time
	Message string
}

// defaultNow is the clock new cores use; tests replace it.
var defaultNow = time.Now

// Open loads every operation and reconciles unfinished ones (spec §4.5)
// before anything can see them.
func Open(store *Store, cfg *config.Config, reg *agents.Registry) (*Core, []error) {
	c := &Core{
		store: store, cfg: cfg, agents: reg, idem: map[string]string{},
		runs: map[string]*activeRun{}, slots: map[string]int{}, limits: map[string]int{},
		progress: map[string]string{}, changed: make(chan struct{}, 1), alertSig: make(chan struct{}, 1),
		now: defaultNow, cancelWait: 5 * time.Second,
	}
	for _, t := range cfg.Targets {
		n := max(t.Runner.MaxConcurrent(), 1)
		if l, ok := c.limits[t.SlotKey()]; !ok || n < l {
			c.limits[t.SlotKey()] = n
		}
	}
	var errs []error
	var lost []Operation
	c.ops, lost, errs = store.loadAll()
	for _, op := range lost {
		if op.IdempotencyKey != "" {
			c.idem[idemKey(op.Fingerprint, op.PairingID, op.IdempotencyKey)] = op.Token
		}
	}
	for _, op := range c.ops {
		if op.IdempotencyKey != "" {
			c.idem[idemKey(op.Fingerprint, op.PairingID, op.IdempotencyKey)] = op.Token
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, op := range c.sortedLocked() {
		c.reconcileLocked(op)
	}
	c.expireLocked()
	for _, e := range errs {
		c.problemLocked("could not load an operation: " + e.Error())
	}
	return c, errs
}

func (c *Core) reconcileLocked(op *Op) {
	switch op.St.State {
	case AwaitingDecision, AwaitingDispatch:
		if c.checkLocked(op) {
			if op.St.State == AwaitingDispatch {
				op.St.State = AwaitingDecision
				op.St.Decision = ""
				op.St.ApprovedAt = nil
				op.St.ApprovalLost = true
				c.saveLocked(op)
				c.auditLocked("approval_lost", op, nil)
			}
		}
	case Running:
		now := c.now().UTC()
		op.St.State = Failed
		op.St.Code = transport.FailOutcomeUnknown
		op.St.Reason = "sql-pending stopped while this was running"
		op.St.FinishedAt = &now
		op.St.Run = &RunRecord{
			Status: transport.StatusFailed, Certainty: transport.MayHaveRun, FailureCode: transport.FailOutcomeUnknown,
			Message: "sql-pending stopped while this was running; the SQL may have run, possibly partly",
		}
		c.saveLocked(op)
		c.auditLocked("run", op, map[string]any{"status": "failed", "certainty": transport.MayHaveRun, "code": transport.FailOutcomeUnknown, "reason": "restart"})
	}
}

// checkLocked re-checks access and the target digest for an operation that
// has not run, rejecting it if either fails. It reports whether it passed.
func (c *Core) checkLocked(op *Op) bool {
	a := c.agents.Lookup(op.Fingerprint)
	switch {
	case a == nil || a.PairingID != op.PairingID || !a.Allowed(op.Target) || c.agents.Blocked(op.Fingerprint):
		c.rejectLocked(op, AccessRevoked, "")
		return false
	case c.cfg.Targets[op.Target] == nil:
		c.rejectLocked(op, TargetRemoved, "")
		return false
	case c.cfg.Targets[op.Target].Digest != op.TargetDigest:
		c.rejectLocked(op, TargetChanged, "")
		return false
	}
	return true
}

// rejectLocked ends an operation that has not run. Being the safe
// direction, it applies in memory even if the disk write fails; the error
// says whether it may be acknowledged.
func (c *Core) rejectLocked(op *Op, code, reason string) error {
	now := c.now().UTC()
	op.St.State = Rejected
	op.St.Code = code
	op.St.Reason = reason
	op.St.FinishedAt = &now
	err := c.saveLocked(op)
	event := "rejected"
	if code == Withdrawn {
		event = "withdrawn"
	}
	if aerr := c.auditLocked(event, op, map[string]any{"code": code, "reason": reason}); err == nil {
		err = aerr
	}
	c.signal()
	return err
}

func (c *Core) expireLocked() {
	now := c.now()
	for _, op := range c.ops {
		if op.St.State == AwaitingDecision && !now.Before(op.ExpiresAt) {
			t := now.UTC()
			op.St.State = Expired
			op.St.FinishedAt = &t
			c.saveLocked(op)
			c.auditLocked("expired", op, nil)
			c.signal()
		}
	}
}

// Tick expires overdue requests. Call it every few seconds.
func (c *Core) Tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retrySavesLocked()
	c.expireLocked()
}

// retrySavesLocked writes again whatever isn't safely on disk.
func (c *Core) retrySavesLocked() {
	for _, op := range c.ops {
		if op.dirty {
			c.saveLocked(op)
		} else if op.resave {
			c.persistLocked(op, &op.St)
		}
	}
	c.retryAgentsLocked()
}

func (c *Core) retryAgentsLocked() {
	if saved, err := c.agents.Retry(); err != nil {
		c.problemLocked("agents.toml isn't safely saved, so a restart could undo access changes (retrying): " + err.Error())
	} else if saved {
		c.problemLocked("resolved: agents.toml is saved and up to date")
	}
}

// saveLocked writes op.St, for transitions that have already taken effect
// here (reject, expire, fail). Failures are reported to the approver and returned.
// It is strict: until the state would survive a power loss it isn't
// acknowledged to anyone, and it is retried.
func (c *Core) saveLocked(op *Op) error {
	err := c.persistLocked(op, &op.St)
	if err == nil && op.resave {
		err = errUnconfirmed
	}
	op.dirty = err != nil
	return err
}

var errUnconfirmed = errors.New("saved, but not confirmed to survive a power loss (retrying)")

// discardLocked removes a request that was refused after it was stored.
func (c *Core) discardLocked(op *Op) {
	if err := c.store.discardOperation(op.Token); err != nil {
		c.problemLocked(fmt.Sprintf("request %s from %s was refused, but its files may not be gone, so a restart could queue it: reject it if it appears: %v", short(op.Token), op.Agent, err))
	}
}

// persistLocked writes a state for op without touching memory, so callers
// can make a transition only once it is on disk. After an error the file
// still has the old state. A state that is in place but might not survive a
// power loss counts as written, so memory and disk agree; it is retried.
func (c *Core) persistLocked(op *Op, st *State) error {
	err := c.store.saveState(op.Token, st)
	if err != nil {
		c.problemLocked(fmt.Sprintf("could not save the state of %s: %v", short(op.Token), err))
		if !durable.Unsynced(err) {
			return err
		}
	}
	op.dirty, op.resave = false, err != nil
	return nil
}

// auditLocked appends an audit line. Failures are reported and returned;
// callers decide whether the event may still happen.
func (c *Core) auditLocked(event string, op *Op, extra map[string]any) error {
	e := map[string]any{"time": c.now().UTC().Format(time.RFC3339Nano), "event": event}
	if op != nil {
		e["token"] = op.Token
		e["agent"] = op.Agent
		e["fingerprint"] = op.Fingerprint
		e["pairing_id"] = op.PairingID
		e["target"] = op.Target
		e["target_digest"] = op.TargetDigest
		e["body_sha256"] = op.BodySHA256
	}
	for k, v := range extra {
		e[k] = v
	}
	if err := c.store.appendAudit(e); err != nil {
		c.problemLocked("could not write the audit log: " + err.Error())
		return err
	}
	return nil
}

// problemLocked tells the approver about a problem. One that recurs, such as a save
// retried twice a second, is listed once, with its latest time, so it can't
// push the others out.
func (c *Core) problemLocked(msg string) {
	c.problems = slices.DeleteFunc(c.problems, func(p Problem) bool { return p.Message == msg })
	c.problems = append(c.problems, Problem{At: c.now(), Message: msg})
	if len(c.problems) > 50 {
		c.problems = c.problems[len(c.problems)-50:]
	}
	c.signal()
}

func (c *Core) signal() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// alert queues an alert. The queue is unbounded: every request and
// pairing request gets its bell and notification, however far behind the
// TUI is.
func (c *Core) alert(a Alert) {
	c.alertMu.Lock()
	c.alertQ = append(c.alertQ, a)
	c.alertMu.Unlock()
	select {
	case c.alertSig <- struct{}{}:
	default:
	}
}

// Changed fires (coalesced) whenever anything the TUI shows changes.
func (c *Core) Changed() <-chan struct{} { return c.changed }

// AlertReady fires (coalesced) when TakeAlerts has something.
func (c *Core) AlertReady() <-chan struct{} { return c.alertSig }

// TakeAlerts returns and clears the queued alerts, oldest first.
func (c *Core) TakeAlerts() []Alert {
	c.alertMu.Lock()
	defer c.alertMu.Unlock()
	q := c.alertQ
	c.alertQ = nil
	return q
}

func (c *Core) sortedLocked() []*Op {
	var list []*Op
	for _, op := range c.ops {
		list = append(list, op)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ReceivedAt.Before(list[j].ReceivedAt) })
	return list
}

func idemKey(fp, pairingID, key string) string { return fp + "\x00" + pairingID + "\x00" + key }

func short(token string) string {
	if len(token) > 8 {
		return token[:8]
	}
	return token
}

func newToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- Agents ----

// submitResult is what Submit decided, before it becomes an envelope.
type refusal struct {
	status int
	code   string
	msg    string
}

func (r *refusal) Error() string { return r.msg }

// submit locks in a request (spec §4.3). It runs under mu, so
// authorization and creation are one step.
func (c *Core) submitLocked(a *agents.Agent, fp string, body []byte, key string) (*Op, bool, error) {
	if len(key) > 200 {
		return nil, false, &refusal{400, "validation_error", "Idempotency-Key is longer than 200 characters"}
	}
	sum := sha256.Sum256(body)
	bodySum := hex.EncodeToString(sum[:])
	if key != "" {
		if tok, ok := c.idem[idemKey(fp, a.PairingID, key)]; ok {
			op := c.ops[tok]
			if op == nil {
				// Its state could not be read at startup. It may have run,
				// so the same request is never taken as a new one.
				return nil, false, &refusal{503, "operation_unreadable", "this Idempotency-Key belongs to request " + tok + ", whose record can't be read; ask the approver, and do not send it under a new key"}
			}
			if op.BodySHA256 != bodySum {
				return nil, false, &refusal{409, "idempotency_conflict", "this Idempotency-Key was already used with a different request body"}
			}
			return op, true, nil
		}
	}
	b, err := request.Parse(body)
	if err != nil {
		var re *request.Error
		if errors.As(err, &re) {
			status := 400
			if re.Code == "too_large" {
				status = 413
			}
			return nil, false, &refusal{status, re.Code, re.Msg}
		}
		return nil, false, err
	}
	name := b.Target
	if name == "" {
		name = a.DefaultTarget
		if name == "" {
			return nil, false, &refusal{400, "no_target", "no target given and this agent has no default target; GET /targets lists the targets you may use"}
		}
	}
	t := c.cfg.Targets[name]
	if t == nil || !a.Allowed(name) {
		return nil, false, &refusal{400, "target_not_allowed", fmt.Sprintf("you may not use target %q; GET /targets lists the targets you may use", name)}
	}
	timeout := min(request.DefaultTimeout, t.MaxTimeout)
	if b.HasTimeout {
		if b.Timeout > t.MaxTimeout {
			return nil, false, &refusal{400, "validation_error", fmt.Sprintf("timeout %d is over this target's limit of %d seconds", b.Timeout, t.MaxTimeout)}
		}
		timeout = b.Timeout
	}
	an := sqlscan.Analyze(b.SQL)
	if t.ReadOnly {
		if badge := an.ReadOnlyRefusal(); badge != "" {
			return nil, false, &refusal{400, "read_only_target", fmt.Sprintf(
				"%s is a read-only target and this SQL has the %s badge (from %q). This check is advisory keyword matching, not a security feature; it saves the approver's time. Ask for a writable target if you need one.",
				name, badge, an.Trigger[badge])}
		}
	}
	now := c.now().UTC()
	op := &Op{Operation: Operation{
		Token: newToken(), Fingerprint: fp, PairingID: a.PairingID, Agent: a.Name,
		Target: name, TargetDigest: t.Digest, ReadOnly: t.ReadOnly, Why: b.Why, SQL: b.SQL, Timeout: timeout,
		BodySHA256: bodySum, IdempotencyKey: key, ReceivedAt: now, ExpiresAt: now.Add(c.cfg.QueueExpiry),
		Badges: an.Badges, Statements: an.Statements,
	}, St: State{State: AwaitingDecision}}
	if err := c.store.createOperation(&op.Operation, &op.St); err != nil {
		// Leave nothing a restart would load: the agent is told it failed.
		c.discardLocked(op)
		c.problemLocked("could not store a new request: " + err.Error())
		return nil, false, &refusal{500, "internal_error", "the request could not be stored; try again later"}
	}
	if err := c.auditLocked("received", op, map[string]any{"why": op.Why, "sql": op.SQL, "timeout": op.Timeout, "badges": op.Badges}); err != nil {
		c.discardLocked(op)
		return nil, false, &refusal{500, "internal_error", "the request could not be recorded; try again later"}
	}
	c.ops[op.Token] = op
	if key != "" {
		c.idem[idemKey(fp, a.PairingID, key)] = op.Token
	}
	c.alert(Alert{Kind: "request", Agent: a.Name, Target: name, Token: op.Token})
	c.signal()
	return op, false, nil
}

// ---- the approver's decisions ----

// ErrStale means the operation is no longer in a state that allows the
// action: the TUI should close its dialog and say why.
type ErrStale struct{ State string }

func (e *ErrStale) Error() string { return "this request is now " + e.State }

func (c *Core) opLocked(token string, want ...string) (*Op, error) {
	op := c.ops[token]
	if op == nil {
		return nil, errors.New("no such operation")
	}
	for _, s := range want {
		if op.St.State == s {
			return op, nil
		}
	}
	return nil, &ErrStale{op.St.State}
}

// Approve records the approver's decision and queues the run (spec §6.1 step 1).
func (c *Core) Approve(token, decision string) error {
	if decision != Respond && decision != Hold && decision != DontShare {
		return fmt.Errorf("unknown decision %q", decision)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expireLocked()
	op, err := c.opLocked(token, AwaitingDecision)
	if err != nil {
		return err
	}
	if !c.checkLocked(op) {
		return &ErrStale{op.St.State + " (" + op.St.Code + ")"}
	}
	now := c.now().UTC()
	next := op.St
	next.State = AwaitingDispatch
	next.Decision = decision
	next.ApprovedAt = &now
	next.ApprovalLost = false
	// An approval happens only once it is audited and on disk.
	if err := c.auditLocked("approved", op, map[string]any{"decision": decision}); err != nil {
		return fmt.Errorf("the approval could not be recorded, so nothing will run: %w", err)
	}
	if err := c.persistLocked(op, &next); err != nil {
		c.auditLocked("approval_not_recorded", op, nil)
		return fmt.Errorf("the approval could not be recorded, so nothing will run: %w", err)
	}
	op.St = next
	c.signal()
	c.dispatchLocked()
	return nil
}

// Reject refuses a request that has not run.
func (c *Core) Reject(token, reason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	op, err := c.opLocked(token, AwaitingDecision, AwaitingDispatch)
	if err != nil {
		return err
	}
	if err := c.rejectLocked(op, HumanDenied, reason); err != nil {
		return fmt.Errorf("rejected here, but it could not be recorded: %w", err)
	}
	return nil
}

// Release decides a held result: share the rows, or the outcome only.
func (c *Core) Release(token string, share bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	op, err := c.opLocked(token, Held)
	if err != nil {
		return err
	}
	next := op.St
	next.State = Done
	next.Shared = &share
	event := "withheld"
	if share {
		event = "shared"
	}
	if err := c.auditLocked(event, op, nil); err != nil {
		return fmt.Errorf("could not be recorded, so it is still held: %w", err)
	}
	if err := c.persistLocked(op, &next); err != nil {
		c.auditLocked("release_not_recorded", op, nil)
		return fmt.Errorf("could not be recorded, so it is still held: %w", err)
	}
	op.St = next
	c.signal()
	return nil
}

// Acknowledge records that the approver has seen that a run may have run. It changes
// nothing for the agent.
func (c *Core) Acknowledge(token string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	op, err := c.opLocked(token, Failed)
	if err != nil {
		return err
	}
	if !op.St.NeedsAck() {
		return errors.New("there is nothing to acknowledge")
	}
	now := c.now().UTC()
	next := op.St
	next.AcknowledgedAt = &now
	if err := c.auditLocked("acknowledged", op, map[string]any{"code": op.St.Code}); err != nil {
		return fmt.Errorf("could not be recorded, so it stays on the list: %w", err)
	}
	if err := c.persistLocked(op, &next); err != nil {
		c.auditLocked("acknowledged_not_recorded", op, nil)
		return fmt.Errorf("could not be recorded, so it stays on the list: %w", err)
	}
	op.St = next
	c.signal()
	return nil
}

// Cancel asks a running operation to stop.
func (c *Core) Cancel(token string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.opLocked(token, Running); err != nil {
		return err
	}
	if r := c.runs[token]; r != nil {
		r.cancel()
	}
	return nil
}

// ---- Access changes (spec §3.3) ----

func (c *Core) revokeLocked() {
	for _, op := range c.sortedLocked() {
		if op.St.State == AwaitingDecision || op.St.State == AwaitingDispatch {
			a := c.agents.Lookup(op.Fingerprint)
			if a == nil || a.PairingID != op.PairingID || !a.Allowed(op.Target) {
				c.rejectLocked(op, AccessRevoked, "")
			}
		}
	}
}

// changeLocked makes an access change that must be audited to happen: the
// audit line is written once the change is known to be valid and before it is
// made, and corrected if the change then can't be saved.
func (c *Core) changeLocked(event string, fields map[string]any, change func(agents.Record) error) error {
	recorded := false
	err := change(func(a agents.Agent) error {
		if a.PairingID != "" {
			fields["pairing_id"] = a.PairingID
		}
		if err := c.auditLocked(event, nil, fields); err != nil {
			return fmt.Errorf("could not be recorded in the audit log, so nothing changed: %w", err)
		}
		recorded = true
		return nil
	})
	if err != nil && recorded {
		c.auditLocked(event+"_not_recorded", nil, fields)
		return fmt.Errorf("could not be saved, so nothing changed: %w", err)
	}
	return err
}

// removeLocked finishes taking access away. That is the safe direction, so
// it stands whatever could not be written; the error says what is missing.
func (c *Core) removeLocked(event string, fields map[string]any, saveErr error) error {
	auditErr := c.auditLocked(event, nil, fields)
	c.revokeLocked()
	c.signal()
	if saveErr != nil {
		c.problemLocked("access was removed, but agents.toml could not be saved, so a restart would bring it back (retrying): " + saveErr.Error())
		return fmt.Errorf("access is off now, but could not be saved: a restart would bring it back (retrying): %w", saveErr)
	}
	c.retryAgentsLocked()
	if c.agents.Unsaved() {
		return fmt.Errorf("access is off now, but the change might not survive a power loss (retrying)")
	}
	if auditErr != nil {
		return fmt.Errorf("done, but it could not be recorded in the audit log: %w", auditErr)
	}
	return nil
}

// PairAgent pairs a fingerprint.
func (c *Core) PairAgent(fp, name string, targets []string, def string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range targets {
		if c.cfg.Targets[t] == nil {
			return fmt.Errorf("no target %q", t)
		}
	}
	err := c.changeLocked("paired", map[string]any{"fingerprint": fp, "agent": name, "targets": targets}, func(rec agents.Record) error {
		_, err := c.agents.Pair(fp, name, targets, def, rec)
		return err
	})
	if err != nil {
		return err
	}
	c.revokeLocked()
	c.signal()
	return nil
}

// SetTargets changes which targets an agent may use.
func (c *Core) SetTargets(fp string, targets []string, def string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range targets {
		if c.cfg.Targets[t] == nil {
			return fmt.Errorf("no target %q", t)
		}
	}
	err := c.changeLocked("targets_changed", map[string]any{"fingerprint": fp, "targets": targets, "default_target": def}, func(rec agents.Record) error {
		return c.agents.SetTargets(fp, targets, def, rec)
	})
	if err != nil {
		return err
	}
	c.revokeLocked()
	c.signal()
	return nil
}

// RenameAgent renames an agent.
func (c *Core) RenameAgent(fp, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.changeLocked("renamed", map[string]any{"fingerprint": fp, "agent": name}, func(rec agents.Record) error {
		return c.agents.Rename(fp, name, rec)
	})
	if err != nil {
		return err
	}
	c.signal()
	return nil
}

// Unpair removes an agent; block also refuses its key from then on.
func (c *Core) Unpair(fp string, block bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	name := ""
	if a := c.agents.Lookup(fp); a != nil {
		name = a.Name
	}
	event := "unpaired"
	if block {
		event = "blocked"
	}
	return c.removeLocked(event, map[string]any{"fingerprint": fp, "agent": name}, c.agents.Unpair(fp, block))
}

// Dismiss blocks a pending pairing request.
func (c *Core) Dismiss(fp string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.removeLocked("dismissed", map[string]any{"fingerprint": fp}, c.agents.Dismiss(fp))
}

// Unblock lets a blocked key ask to pair again.
func (c *Core) Unblock(fp string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.changeLocked("unblocked", map[string]any{"fingerprint": fp}, func(rec agents.Record) error {
		return c.agents.Unblock(fp, rec)
	})
	if err != nil {
		return err
	}
	c.signal()
	return nil
}

// ---- Views for the TUI ----

// Item is a copy of one operation for display.
type Item struct {
	Op       Operation
	St       State
	Progress string
}

// Snapshot is everything the TUI shows.
type Snapshot struct {
	Items    []Item // oldest first
	Pairing  []agents.PairRequest
	Agents   map[string]agents.Agent
	Blocked  []string
	Problems []Problem
}

// Snapshot copies the current state.
func (c *Core) Snapshot() Snapshot {
	c.mu.Lock()
	var s Snapshot
	for _, op := range c.sortedLocked() {
		s.Items = append(s.Items, Item{Op: op.Operation, St: op.St})
	}
	s.Problems = append(s.Problems, c.problems...)
	c.mu.Unlock()
	c.pmu.Lock()
	for i := range s.Items {
		if s.Items[i].St.State == Running {
			s.Items[i].Progress = c.progress[s.Items[i].Op.Token]
		}
	}
	c.pmu.Unlock()
	s.Pairing = c.agents.Pending()
	s.Agents = c.agents.All()
	s.Blocked = c.agents.BlockedList()
	return s
}

// Config is the instance configuration.
func (c *Core) Config() *config.Config { return c.cfg }

// Store is the instance directory.
func (c *Core) Store() *Store { return c.store }

// RunningCount is how many runs are in flight.
func (c *Core) RunningCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.runs)
}
