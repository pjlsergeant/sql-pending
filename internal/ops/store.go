// Package ops is the operation core (spec §4–§6, §10): it locks in
// requests, keeps every operation's state on disk, applies the approver's decisions,
// dispatches runs to transports, and decides what agents may see.
package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/durable"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// States (spec §4.5).
const (
	AwaitingDecision = "awaiting_decision"
	AwaitingDispatch = "awaiting_dispatch"
	Running          = "running"
	Held             = "held"
	Done             = "done"
	Rejected         = "rejected"
	Expired          = "expired"
	Failed           = "failed"
)

// Decisions.
const (
	Respond   = "respond"
	Hold      = "hold"
	DontShare = "dont_share"
)

// Operation is a locked-in request. It never changes after it is written.
type Operation struct {
	Token          string    `json:"token"`
	Fingerprint    string    `json:"fingerprint"`
	PairingID      string    `json:"pairing_id"`
	Agent          string    `json:"agent"` // name at submission, for display
	Target         string    `json:"target"`
	TargetDigest   string    `json:"target_digest"`
	ReadOnly       bool      `json:"read_only"`
	Why            string    `json:"why"`
	SQL            string    `json:"sql"`
	Timeout        int       `json:"timeout"`
	BodySHA256     string    `json:"body_sha256"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	ReceivedAt     time.Time `json:"received_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Badges         []string  `json:"badges"`
	Statements     int       `json:"statements"`
}

// SetSummary describes one statement's result.
type SetSummary struct {
	Columns  int    `json:"columns"`
	Rows     int64  `json:"rows"`
	Affected *int64 `json:"affected,omitempty"` // statements with no result set
}

// RunRecord is how a run ended, after the core's own checks.
type RunRecord struct {
	Status      string                 `json:"status"`
	Certainty   string                 `json:"certainty"`
	Executed    string                 `json:"executed,omitempty"`
	FailureCode string                 `json:"failure_code,omitempty"`
	Message     string                 `json:"message,omitempty"`
	Destination *transport.Destination `json:"destination,omitempty"`
	ReadOnly    bool                   `json:"read_only"`
	SQLError    *transport.SQLError    `json:"sql_error,omitempty"`
	DurationMs  int64                  `json:"duration_ms"`
	Warnings    []string               `json:"warnings,omitempty"`
	Sets        []SetSummary           `json:"sets"`
	Unfinished  bool                   `json:"unfinished,omitempty"` // the last set was cut off: not delivered
	Output      string                 `json:"output,omitempty"`

	log string // the transport log: in the output file, not in state.json
}

// State is an operation's mutable state.
type State struct {
	State            string     `json:"state"`
	Decision         string     `json:"decision,omitempty"`
	Shared           *bool      `json:"shared,omitempty"` // done: were rows released to the agent?
	Code             string     `json:"code,omitempty"`   // rejected / failed code
	Reason           string     `json:"reason,omitempty"` // the approver's reason, or a message
	ApprovalLost     bool       `json:"approval_lost,omitempty"`
	ApprovedAt       *time.Time `json:"approved_at,omitempty"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	FirstDeliveredAt *time.Time `json:"first_delivered_at,omitempty"`
	// AcknowledgedAt is when the approver marked a run that may have run as seen.
	AcknowledgedAt *time.Time `json:"acknowledged_at,omitempty"`
	Run            *RunRecord `json:"run,omitempty"`
}

// NeedsAck reports a failed run whose SQL may have run and that the approver hasn't
// marked as seen. Only proof that nothing was sent makes a failure harmless.
func (st *State) NeedsAck() bool {
	return st.State == Failed && st.AcknowledgedAt == nil && (st.Run == nil || st.Run.Certainty != transport.NotSent)
}

// Store is the instance directory.
type Store struct{ Home string }

// Folders under the instance home.
const (
	OperationsDir = "operations"
	OutDir        = "out"
	AuditFile     = "audit.jsonl"
	LockFile      = ".lock"
)

// OpenStore creates the folder tree and tightens permissions.
func OpenStore(home string) (*Store, error) {
	for _, d := range []string{home, filepath.Join(home, OperationsDir), filepath.Join(home, OutDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return nil, err
		}
	}
	return &Store{Home: home}, nil
}

// Path joins parts under home.
func (s *Store) Path(parts ...string) string {
	return filepath.Join(append([]string{s.Home}, parts...)...)
}

func (s *Store) opDir(token string) string { return s.Path(OperationsDir, token) }

func (s *Store) createOperation(op *Operation, st *State) error {
	dir := s.opDir(op.Token)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(op, "", "  ")
	if err != nil {
		return err
	}
	if err := durable.WriteFile(filepath.Join(dir, "operation.json"), data); err != nil {
		return err
	}
	if err := s.saveState(op.Token, st); err != nil {
		return err
	}
	return durable.SyncDir(s.Path(OperationsDir)) // the new folder itself
}

// discardOperation removes a request that was never accepted. Its files go
// by name, operation.json first: without it a restart can't load the rest,
// whatever else fails. An error means it might come back after a restart.
func (s *Store) discardOperation(token string) error {
	dir := s.opDir(token)
	err := os.Remove(filepath.Join(dir, "operation.json"))
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	for _, f := range []string{"state.json", "operation.json.tmp", "state.json.tmp"} {
		os.Remove(filepath.Join(dir, f))
	}
	if err == nil {
		err = durable.SyncDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil // never created
		}
	}
	os.Remove(dir)
	return err
}

func (s *Store) saveState(token string, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return durable.WriteFile(filepath.Join(s.opDir(token), "state.json"), data)
}

// loadAll reads every operation. Unreadable ones are reported, not fatal.
// Those whose request can be read but whose state cannot come back apart:
// they are not shown, but their idempotency keys still stand.
func (s *Store) loadAll() (map[string]*Op, []Operation, []error) {
	out := map[string]*Op{}
	var lost []Operation
	var errs []error
	entries, err := os.ReadDir(s.Path(OperationsDir))
	if err != nil {
		return out, nil, []error{err}
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := s.opDir(e.Name())
		var op Operation
		var st State
		if err := readJSON(filepath.Join(dir, "operation.json"), &op); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Name(), err))
			continue
		}
		if op.Token != e.Name() {
			errs = append(errs, fmt.Errorf("%s: token mismatch", e.Name()))
			continue
		}
		if err := readJSON(filepath.Join(dir, "state.json"), &st); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Name(), err))
			lost = append(lost, op)
			continue
		}
		out[op.Token] = &Op{Operation: op, St: st}
	}
	return out, lost, errs
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// appendAudit appends one line to audit.jsonl and syncs it.
func (s *Store) appendAudit(e map[string]any) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, statErr := os.Lstat(s.Path(AuditFile))
	f, err := os.OpenFile(s.Path(AuditFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if statErr != nil { // new: its name must survive a power loss too
		if err := durable.SyncDir(filepath.Dir(s.Path(AuditFile))); err != nil {
			f.Close()
			return err
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ErrLocked means another process holds the instance.
var ErrLocked = errors.New("another sql-pending is already running on this instance")

// Lock takes the instance lock. Keep the file open while the app runs.
func (s *Store) Lock() (*os.File, error) {
	f, err := os.OpenFile(s.Path(LockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	f.Truncate(0)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	return f, nil
}
