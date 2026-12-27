package ops

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// MaxData is the most the serialised data object of one response may be
// (spec §4.6). A variable only so tests can lower it.
var MaxData = 10 << 20

// maxErrorMessage is where a delivered error message is cut.
const maxErrorMessage = 4 << 10

// Response is an HTTP status and an envelope, ready to send.
type Response struct {
	Status   int
	Envelope Envelope
}

// EnvError is an envelope's error object.
type EnvError struct {
	Code        string `json:"code"`
	Message     string `json:"message,omitempty"`
	UserMessage string `json:"userMessage,omitempty"`
}

// TargetInfo is what agents see of a target.
type TargetInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Envelope is every API response body (spec §4.1).
type Envelope struct {
	Type          string          `json:"type"`
	Reason        string          `json:"reason,omitempty"`
	Fingerprint   string          `json:"fingerprint,omitempty"`
	Targets       *[]TargetInfo   `json:"targets,omitempty"`
	DefaultTarget *string         `json:"default_target,omitempty"`
	Token         string          `json:"token,omitempty"`
	SHA256        string          `json:"sha256,omitempty"`
	Target        string          `json:"target,omitempty"`
	Timeout       int             `json:"timeout,omitempty"`
	ExpiresAt     *time.Time      `json:"expiresAt,omitempty"`
	RetryAfterMs  int             `json:"retryAfterMs,omitempty"`
	Certainty     string          `json:"certainty,omitempty"`
	Executed      string          `json:"executed,omitempty"`
	Consumed      bool            `json:"consumed,omitempty"`
	Error         *EnvError       `json:"error,omitempty"`
	Data          json.RawMessage `json:"data,omitempty"`
	Guidance      string          `json:"_guidanceForAgents"`
}

func errorResponse(status int, code, msg, guidance string) Response {
	return Response{status, Envelope{Type: "error", Error: &EnvError{Code: code, Message: msg}, Guidance: guidance}}
}

// identify returns the caller's current pairing, or the response to send
// instead. Called with mu held.
func (c *Core) identify(fp string) (*agents.Agent, *Response) {
	if c.agents.Blocked(fp) {
		r := errorResponse(403, "blocked", "this client key is blocked",
			"The approver has blocked this client key. Do not retry; tell your operator.")
		return nil, &r
	}
	a := c.agents.Lookup(fp)
	if a == nil {
		r := errorResponse(403, "not_paired", "this client key is not paired",
			fmt.Sprintf("This client key (%s) is not paired. POST /pair with {\"name_hint\": \"…\"}, then ask the approver to pair it, giving them this fingerprint through a channel they trust so they can check it.", fp))
		return nil, &r
	}
	return a, nil
}

// Refused returns the response for a caller that isn't paired, or nil. It
// lets the listener refuse before it looks at anything else in a request.
func (c *Core) Refused(fp string) *Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, resp := c.identify(fp)
	return resp
}

// Pair records a pairing request (spec §3.2).
func (c *Core) Pair(fp string, body []byte, addr string) Response {
	var req struct {
		NameHint string `json:"name_hint"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return errorResponse(400, "validation_error", "body must be {\"name_hint\": \"…\"}", "Send a JSON object with a short name_hint describing this client.")
	}
	if utf8.RuneCountInString(req.NameHint) > 100 {
		r := []rune(req.NameHint)
		req.NameHint = string(r[:100])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agents.Blocked(fp) {
		return errorResponse(403, "blocked", "this client key is blocked", "The approver has blocked this client key. Do not retry; tell your operator.")
	}
	if !c.cfg.Pairing {
		return errorResponse(403, "pairing_closed", "this instance is not accepting pairing requests", "Do not retry; ask your operator to arrange pairing with the approver.")
	}
	if a := c.agents.Lookup(fp); a != nil {
		return errorResponse(409, "already_paired", "this client key is already paired as "+a.Name,
			"You are already paired. GET /targets lists the targets you may use.")
	}
	isNew, err := c.agents.RequestPairing(fp, req.NameHint, addr)
	if errors.Is(err, agents.ErrPairingFull) {
		return errorResponse(503, "pairing_full", err.Error(), "Too many unknown keys are waiting for the approver. Tell your operator, and try again later.")
	}
	if err != nil {
		return errorResponse(403, "blocked", err.Error(), "Do not retry; tell your operator.")
	}
	if isNew {
		c.auditLocked("pair_requested", nil, map[string]any{"fingerprint": fp, "name_hint": req.NameHint, "remote": addr})
		c.alert(Alert{Kind: "pairing"})
	}
	c.signal()
	return Response{202, Envelope{Type: "pairing_requested", Fingerprint: fp, RetryAfterMs: 30000,
		Guidance: fmt.Sprintf("Pairing requested. Give your operator this fingerprint so the approver can check it before pairing: %s. Then poll GET /targets every 30-60 seconds; it returns 403 not_paired until the approver pairs you. The approver may take hours.", fp)}}
}

// Targets lists the caller's targets (spec §4.2).
func (c *Core) Targets(fp string) Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, resp := c.identify(fp)
	if resp != nil {
		return *resp
	}
	list := []TargetInfo{}
	for _, name := range a.Targets {
		if t := c.cfg.Targets[name]; t != nil {
			list = append(list, TargetInfo{Name: name, Description: t.Description})
		}
	}
	def := a.DefaultTarget
	return Response{200, Envelope{Type: "targets", Targets: &list, DefaultTarget: &def,
		Guidance: "These are the targets you may use. POST /operations with target, why and sql; target may be left out to use default_target. Every request waits for the approver to decide, possibly for hours."}}
}

// Submit locks in a request (spec §4.3).
func (c *Core) Submit(fp string, body []byte, key string) Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, resp := c.identify(fp)
	if resp != nil {
		return *resp
	}
	op, repeat, err := c.submitLocked(a, fp, body, key)
	if err != nil {
		var r *refusal
		if errors.As(err, &r) {
			if r.status == 400 || r.status == 413 {
				c.auditLocked("refused", nil, map[string]any{"fingerprint": fp, "agent": a.Name, "pairing_id": a.PairingID, "code": r.code, "message": r.msg})
			}
			return errorResponse(r.status, r.code, r.msg, refusalGuidance(r.code))
		}
		return errorResponse(500, "internal_error", err.Error(), "Something went wrong in sql-pending. Try again later.")
	}
	if repeat {
		c.expireLocked()
		if op.dirty {
			return unrecorded
		}
		return Response{200, c.envelopeLocked(op)}
	}
	return Response{201, c.envelopeLocked(op)}
}

func refusalGuidance(code string) string {
	switch code {
	case "read_only_target":
		return "Nothing was queued. Rewrite the SQL as a read-only query, or use a writable target if you have one. The check is keyword matching: do not try to get around it, it is there to save the approver's time."
	case "target_not_allowed", "no_target":
		return "Nothing was queued. GET /targets lists the targets you may use."
	case "idempotency_conflict":
		return "Nothing was queued. Use a new Idempotency-Key for a different request."
	case "operation_unreadable":
		return "This request was taken before, and it MAY HAVE RUN: its record can't be read. Do not send it again, under this key or a new one. Ask the approver what happened."
	case "too_large":
		return "Nothing was queued. Make the request smaller."
	}
	return "Nothing was queued. Fix the request as the message says and send it again."
}

// ownLocked finds the caller's operation in its current pairing only.
func (c *Core) ownLocked(a *agents.Agent, fp, token string) *Op {
	op := c.ops[token]
	if op == nil || op.Fingerprint != fp || op.PairingID != a.PairingID {
		return nil
	}
	return op
}

var notFound = errorResponse(404, "not_found", "no such operation",
	"No operation with this token exists for you. Do not resubmit automatically: if you lost track of a request, ask the approver.")

// Get is the only way results leave the server (spec §4.6, §4.7).
func (c *Core) Get(fp, token string) Response {
	c.mu.Lock()
	a, resp := c.identify(fp)
	if resp != nil {
		c.mu.Unlock()
		return *resp
	}
	c.expireLocked()
	op := c.ownLocked(a, fp, token)
	if op == nil {
		c.mu.Unlock()
		return notFound
	}
	if op.dirty {
		c.mu.Unlock()
		return unrecorded
	}
	env := c.envelopeLocked(op)
	if op.St.State != Done {
		c.mu.Unlock()
		return Response{200, env}
	}
	if c.consumedLocked(op) {
		c.mu.Unlock()
		return consumed(env)
	}
	o, st := op.Operation, op.St
	c.mu.Unlock()

	// Build the data first: a failed read must not start the refetch clock.
	data, err := c.buildData(o, st)
	if err != nil {
		c.mu.Lock()
		c.problemLocked(fmt.Sprintf("could not read the results of %s: %v", short(o.Token), err))
		c.mu.Unlock()
		return errorResponse(500, "internal_error", "could not read the results", "Try again in a minute.")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Access may have changed while the data was read.
	if a, resp = c.identify(fp); resp != nil {
		return *resp
	}
	if op = c.ownLocked(a, fp, token); op == nil {
		return notFound
	}
	if c.consumedLocked(op) {
		return consumed(env)
	}
	if op.St.FirstDeliveredAt == nil {
		t := c.now().UTC()
		next := op.St
		next.FirstDeliveredAt = &t
		// Audited and on disk before the body is written, whatever happens next.
		if err := c.auditLocked("delivered", op, map[string]any{"shared": *op.St.Shared}); err != nil {
			return errorResponse(500, "internal_error", "could not record delivery", "Try again in a minute.")
		}
		if err := c.persistLocked(op, &next); err != nil {
			c.auditLocked("delivery_not_recorded", op, nil)
			return errorResponse(500, "internal_error", "could not record delivery", "Try again in a minute.")
		}
		op.St = next
		c.signal()
	}
	env.Data = data
	return Response{200, env}
}

func (c *Core) consumedLocked(op *Op) bool {
	return op.St.FirstDeliveredAt != nil && c.now().Sub(*op.St.FirstDeliveredAt) > c.cfg.RefetchWindow
}

func consumed(env Envelope) Response {
	env.Consumed = true
	env.Guidance = "This result was delivered earlier and its refetch window has passed, so it is no longer available over the API. The approver still has it; ask them if you need it."
	return Response{200, env}
}

// Withdraw takes back a request the approver has not decided on.
func (c *Core) Withdraw(fp, token string) Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, resp := c.identify(fp)
	if resp != nil {
		return *resp
	}
	c.expireLocked()
	op := c.ownLocked(a, fp, token)
	if op == nil {
		return notFound
	}
	if op.dirty {
		return unrecorded
	}
	if op.St.State != AwaitingDecision {
		return errorResponse(409, "not_withdrawable", "this operation is "+publicState(op)+" and can no longer be withdrawn",
			"Only requests still awaiting the approver's decision can be withdrawn. Keep polling GET for the result.")
	}
	if err := c.rejectLocked(op, Withdrawn, ""); err != nil {
		return errorResponse(500, "internal_error", "the withdrawal could not be recorded",
			"It will not run now, but the withdrawal is not on record: poll GET to see its state.")
	}
	return Response{200, c.envelopeLocked(op)}
}

func publicState(op *Op) string {
	switch op.St.State {
	case AwaitingDispatch:
		return "approved and waiting to run"
	case Running:
		return "running"
	case Held:
		return "finished and held"
	}
	return op.St.State
}

var unrecorded = errorResponse(503, "state_not_recorded", "this operation's latest state could not be recorded yet",
	"sql-pending could not save this operation's state. Try again in a minute; do not resubmit.")

// envelopeLocked is an operation's current state envelope, without data.
func (c *Core) envelopeLocked(op *Op) Envelope {
	e := Envelope{Token: op.Token, SHA256: op.BodySHA256, Target: op.Target, Timeout: op.Timeout}
	queued := func(reason string, retry int, guidance string) {
		e.Type, e.Reason, e.RetryAfterMs, e.Guidance = "queued", reason, retry, guidance
	}
	switch op.St.State {
	case AwaitingDecision:
		t := op.ExpiresAt
		e.ExpiresAt = &t
		queued("awaiting_decision", 5000,
			"Waiting for the approver to decide. This can take hours: they decide on their own schedule. Poll GET /operations/{token}, backing off from 5s up to 60s. Do not resubmit. DELETE withdraws it while it is still waiting.")
	case AwaitingDispatch:
		queued("approved_waiting", 5000, "This is approved and waiting to run. Keep polling.")
	case Running:
		queued("running", 5000, "Running now. Keep polling.")
	case Held:
		queued("held", 10000, "This has run. The approver is deciding whether to share the result. Keep polling, backing off up to 60s.")
	case Done:
		e.Type = "approved"
		e.Guidance = doneGuidance(op)
	case Rejected:
		e.Type = "rejected"
		e.Error = &EnvError{Code: op.St.Code, UserMessage: op.St.Reason}
		e.Guidance = map[string]string{
			HumanDenied:   "The approver rejected this request. Do not resubmit it unchanged; if userMessage says why, take that into account.",
			Withdrawn:     "You withdrew this request. Nothing was run.",
			AccessRevoked: "Your access to this target was removed before this ran. Nothing was run.",
			TargetChanged: "The target's configuration changed after you submitted this, so it was dropped without running. Resubmit if it still matters.",
			TargetRemoved: "The target no longer exists. Nothing was run. GET /targets lists the targets you may use.",
		}[op.St.Code]
	case Expired:
		e.Type = "timed_out"
		e.Guidance = "The approver did not decide on this in time, so it expired without running. Resubmit if it still matters."
	case Failed:
		e.Type = "failed"
		e.Error = &EnvError{Code: op.St.Code, Message: failureMessage(op.St.Code)}
		if op.St.Run != nil {
			e.Certainty = op.St.Run.Certainty
			e.Executed = op.St.Run.Executed
		}
		if e.Certainty == transport.NotSent {
			e.Guidance = "This did not run: the SQL never reached the database. You may submit it again; the approver will decide again."
		} else {
			e.Guidance = "The SQL MAY HAVE RUN, POSSIBLY PARTLY. Before resubmitting a write, check the data or ask the approver what happened. Nothing is retried automatically."
		}
	}
	return e
}

func failureMessage(code string) string {
	return map[string]string{
		transport.FailTransport:           "could not reach the database",
		transport.FailDestinationMismatch: "the connection was not where this target expects; nothing was sent",
		transport.FailWrongDestination:    "the run connected somewhere other than this target expects",
		transport.FailCancelled:           "cancelled before the SQL was sent",
		transport.FailOutcomeUnknown:      "the outcome is unknown",
		transport.FailInternal:            "an internal error in sql-pending",
	}[code]
}

func doneGuidance(op *Op) string {
	g := ""
	if op.St.Shared != nil && !*op.St.Shared {
		g = "The approver ran this but did not share the rows: you get the status, error number, row counts and timing only. "
	} else {
		g = "Here is the result. Values are strings as the database sent them, null, or {\"b64\": …} for bytes that are not UTF-8. "
	}
	if r := op.St.Run; r != nil {
		switch r.Status {
		case transport.StatusError:
			g += "The SQL failed with a database error. "
		case transport.StatusTimeout:
			if r.Executed == transport.ExecAll {
				g += "The SQL reached its timeout and was told to stop, but every statement completed: its changes STAND, unless your SQL opened a transaction it did not commit. Do not resubmit it. Results may be incomplete. "
			} else {
				g += "The SQL was stopped at its timeout. "
			}
		}
		if r.Executed == transport.ExecPartial {
			g += "Some statements completed before it stopped, and their changes stand: they are NOT rolled back unless your SQL used its own transaction. Do not resubmit the batch without checking. "
		}
	}
	return g + "Fetch again within the refetch window if you lost this response; after that it is gone."
}

// buildData serialises the data object for a finished operation, within
// MaxData (spec §4.6).
func (c *Core) buildData(op Operation, st State) (json.RawMessage, error) {
	r := st.Run
	if r == nil || st.Shared == nil {
		return nil, errors.New("no run record")
	}
	var head bytes.Buffer
	field := func(k string, v any) {
		b, _ := json.Marshal(v)
		head.WriteString(`"` + k + `":`)
		head.Write(b)
		head.WriteByte(',')
	}
	head.WriteByte('{')
	field("shared", *st.Shared)
	field("status", r.Status)
	field("executed", r.Executed)
	field("target", op.Target)
	field("duration_ms", r.DurationMs)

	// A set cut off by the failure isn't a result: the approver's output file has
	// its rows, the agent doesn't.
	deliverable := len(r.Sets)
	if r.Unfinished && deliverable > 0 {
		deliverable--
	}

	if !*st.Shared {
		if r.SQLError != nil {
			field("error", map[string]int{"code": r.SQLError.Code})
		} else {
			field("error", nil)
		}
		var counts, affected bytes.Buffer
		const fixed = len(`"row_counts":[],"affected_rows":[],"truncated":false,"results_omitted":}`) + 20
		size, omitted := head.Len()+fixed, 0
		for i, set := range r.Sets[:deliverable] {
			rc, af := "null", "null"
			if set.Affected != nil {
				af = strconv.FormatInt(*set.Affected, 10)
			} else {
				rc = strconv.FormatInt(set.Rows, 10)
			}
			need := len(rc) + len(af)
			if i > 0 {
				need += 2
			}
			if size+need > MaxData {
				omitted = deliverable - i
				break
			}
			if i > 0 {
				counts.WriteByte(',')
				affected.WriteByte(',')
			}
			counts.WriteString(rc)
			affected.WriteString(af)
			size += need
		}
		head.WriteString(`"row_counts":[` + counts.String() + `],"affected_rows":[` + affected.String() +
			`],"truncated":` + strconv.FormatBool(omitted > 0) + `,"results_omitted":` + strconv.Itoa(omitted) + `}`)
		return head.Bytes(), nil
	}

	if r.SQLError != nil {
		field("error", map[string]any{"code": r.SQLError.Code, "message": cutUTF8(r.SQLError.Message, maxErrorMessage)})
	} else {
		field("error", nil)
	}
	head.WriteString(`"results":[`)
	const suffixMax = len(`],"truncated":false,"results_omitted":}`) + 20
	budget := MaxData - suffixMax
	out := bytes.NewBuffer(head.Bytes())
	size := out.Len() // includes the reserved "]}" of an open result set
	items, open, rowsInSet := 0, false, 0
	truncated, omitted := false, 0
	idx := -1
	closeSet := func() {
		if open {
			out.WriteString("]}")
			open = false
		}
	}
	err := readSpool(filepath.Join(c.store.opDir(op.Token), "results.jsonl"), func(l *spoolLine, _ []byte) error {
		switch l.Type {
		case "result", "affected":
			idx++
			if idx >= deliverable {
				closeSet() // the unfinished set: neither it nor its rows
				return nil
			}
			if truncated {
				omitted++
				return nil
			}
			var item []byte
			if l.Type == "result" {
				rows := int64(0)
				if idx < len(r.Sets) {
					rows = r.Sets[idx].Rows
				}
				cols, _ := json.Marshal(l.Columns)
				item = []byte(`{"columns":` + string(cols) + `,"row_count":` + strconv.FormatInt(rows, 10) + `,"affected_rows":null,"rows":[`)
			} else {
				item = []byte(`{"columns":null,"row_count":null,"affected_rows":` + strconv.FormatInt(*l.Rows, 10) + `,"rows":null}`)
			}
			need := len(item)
			if items > 0 {
				need++
			}
			if l.Type == "result" {
				need += 2
			}
			if size+need > budget {
				truncated = true
				omitted++
				return nil
			}
			closeSet()
			if items > 0 {
				out.WriteByte(',')
			}
			out.Write(item)
			items++
			size += need
			open, rowsInSet = l.Type == "result", 0
		case "row":
			if truncated || !open {
				return nil
			}
			vals, _ := json.Marshal(l.Values)
			need := len(vals)
			if rowsInSet > 0 {
				need++
			}
			if size+need > budget {
				truncated = true
				return nil
			}
			if rowsInSet > 0 {
				out.WriteByte(',')
			}
			out.Write(vals)
			size += need
			rowsInSet++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	closeSet()
	out.WriteString(`],"truncated":` + strconv.FormatBool(truncated) + `,"results_omitted":` + strconv.Itoa(omitted) + `}`)
	return out.Bytes(), nil
}

func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
