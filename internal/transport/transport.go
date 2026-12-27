// Package transport defines how an approved operation reaches a database
// (spec §12). The core knows nothing about how a transport works; it only
// starts runs, streams their results into a sink, and judges their outcome.
package transport

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// Value is one cell or column name: NULL, or raw bytes (maybe not UTF-8).
type Value struct {
	Null bool
	S    string
}

// Destination is where a run connected, as the database server reports it.
type Destination struct {
	Host   string `json:"host" toml:"host"`
	Port   int    `json:"port" toml:"port"`
	User   string `json:"user" toml:"user"`
	Schema string `json:"schema" toml:"schema"`
}

func (d Destination) String() string {
	return fmt.Sprintf("%s@%s:%d/%s", d.User, d.Host, d.Port, d.Schema)
}

// Request is one run.
type Request struct {
	SQL      string
	Timeout  time.Duration
	ReadOnly bool
	Expect   Destination
	// Progress receives short hints for the TUI, e.g. "waiting for SSH".
	// It may be called from any goroutine.
	Progress func(string)
}

// Sink receives results as they stream in. Methods return an error when the
// result can't be stored; the transport must then stop the run.
type Sink interface {
	ResultSet(columns []Value) error
	Row(values []Value) error
	// Affected records a statement that returned no result set.
	Affected(rows int64) error
}

// Statuses.
const (
	StatusOK      = "ok"
	StatusError   = "error"   // the SQL failed
	StatusTimeout = "timeout" // stopped at the timeout, and confirmed stopped
	StatusFailed  = "failed"  // could not run, or the outcome is unknown
)

// Certainty: did the SQL reach the database?
const (
	NotSent    = "not_sent"     // positive evidence that it did not
	Completed  = "completed"    // the database answered; Executed says how much
	MayHaveRun = "may_have_run" // anything in doubt
)

// Executed: how much of the SQL took effect, when Certainty is Completed.
const (
	ExecAll     = "all"
	ExecPartial = "partial"
	ExecNone    = "none"
)

// Failure codes (spec §6.3).
const (
	FailTransport           = "transport_error"
	FailDestinationMismatch = "destination_mismatch"
	FailWrongDestination    = "wrong_destination"
	FailCancelled           = "cancelled"
	FailOutcomeUnknown      = "outcome_unknown"
	FailInternal            = "internal_error"
)

// SQLError is a database error.
type SQLError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Outcome is how a run ended.
type Outcome struct {
	Status      string
	Certainty   string
	Executed    string // when Certainty is Completed
	FailureCode string // when Status is failed
	Message     string // one line for the approver; may quote data
	Destination *Destination
	ReadOnly    bool // the database confirmed a read-only session
	Error       *SQLError
	Warnings    []string
	Log         string // complete transport log (capped by the transport)
	Duration    time.Duration
	// Unfinished: the last result set was cut off by the failure, so its
	// rows are not a whole result. The core keeps them out of delivery.
	Unfinished bool
}

// Run is a run in flight. The core owns it.
type Run interface {
	// Done delivers exactly one Outcome.
	Done() <-chan Outcome
	// Cancel asks the run to stop.
	Cancel()
	// Kill stops everything the run started. It must return within seconds.
	Kill()
}

// Runner runs operations for one target.
type Runner interface {
	MaxConcurrent() int
	Grace() time.Duration
	// Describe is a one-line summary for the approver (never shown to agents).
	Describe() string
	Start(req Request, sink Sink) (Run, error)
}

// Factory validates a target's transport table and returns its Runner.
type Factory func(target string, table map[string]any) (Runner, error)

var (
	mu       sync.Mutex
	registry = map[string]Factory{}
)

// Register adds a transport by name. Call it from an init function.
func Register(name string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	registry[name] = f
}

// Lookup returns a registered transport.
func Lookup(name string) (Factory, bool) {
	mu.Lock()
	defer mu.Unlock()
	f, ok := registry[name]
	return f, ok
}

// Names lists registered transports.
func Names() []string {
	mu.Lock()
	defer mu.Unlock()
	var names []string
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
