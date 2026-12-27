// Package execplugin is the exec transport (spec §12): it runs a command
// the approver names in a target's config, the plugin, and hands it the run as one
// JSON request on stdin. The plugin reports back over the protocol in
// docs/PLUGINS.md: progress and outcome on stderr, results on stdout. What
// the plugin does is its own business; whether the SQL could have run is
// decided here, from what it said.
package execplugin

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/pjlsergeant/sql-pending/internal/jsonstrict"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

// Name is the transport's name in config.
const Name = "exec"

// ProtocolVersion is the request's "protocol" field.
const ProtocolVersion = 1

// Limits.
const (
	MaxLine      = 64 << 20 // one result line (one row)
	MaxLog       = 1 << 20  // kept transport log
	DefaultGrace = 60 * time.Second
)

// MaxWarnings is how many SQLP-WARN lines are kept; the rest are counted
// (all of them are in the log, up to its cap).
const MaxWarnings = 50

// DrainTime is how long the plugin's output may stay open after it exits.
var DrainTime = 3 * time.Second

func init() { transport.Register(Name, New) }

// Runner runs operations for one exec target.
type Runner struct {
	Target     string
	Command    []string
	Params     map[string]any // passed to the plugin as given
	GraceTime  time.Duration
	Concurrent int
	// TrustConnectFailure: the command is ssh or docker wrapping the plugin,
	// so their failure to connect proves the plugin never started.
	TrustConnectFailure bool
}

// New builds a Runner from a target's [targets.<name>.exec] table.
func New(target string, table map[string]any) (transport.Runner, error) {
	r := &Runner{Target: target, GraceTime: DefaultGrace, Concurrent: 1, Params: map[string]any{}}
	var errs []string
	for k, v := range table {
		switch k {
		case "command":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				errs = append(errs, "command must be a non-empty list of strings")
				continue
			}
			for _, a := range list {
				s, ok := a.(string)
				if !ok || s == "" {
					errs = append(errs, "command must be a non-empty list of strings")
					r.Command = nil
					break
				}
				r.Command = append(r.Command, s)
			}
		case "params":
			p, ok := v.(map[string]any)
			if !ok {
				errs = append(errs, "params must be a table")
				continue
			}
			if _, err := json.Marshal(p); err != nil {
				errs = append(errs, "params: "+err.Error())
				continue
			}
			r.Params = p
		case "grace_seconds":
			n, ok := v.(int64)
			if !ok || n < 0 || n > 600 {
				errs = append(errs, "grace_seconds must be 0–600")
			}
			r.GraceTime = time.Duration(n) * time.Second
		case "not_sent_on_connect_failure":
			b, ok := v.(bool)
			if !ok {
				errs = append(errs, "not_sent_on_connect_failure must be true or false")
			}
			r.TrustConnectFailure = b
		case "max_concurrent":
			n, ok := v.(int64)
			if !ok || n < 1 || n > 16 {
				errs = append(errs, "max_concurrent must be 1–16")
			}
			r.Concurrent = int(n)
		default:
			errs = append(errs, fmt.Sprintf("unknown key %q", k))
		}
	}
	if _, given := table["command"]; !given {
		errs = append(errs, "command is required")
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return r, nil
}

func (r *Runner) MaxConcurrent() int   { return r.Concurrent }
func (r *Runner) Grace() time.Duration { return r.GraceTime }
func (r *Runner) Describe() string     { return "exec " + strings.Join(r.Command, " ") }

// Request is what the plugin reads on stdin (docs/PLUGINS.md).
type Request struct {
	Protocol       int                   `json:"protocol"`
	Target         string                `json:"target"`
	SQL            string                `json:"sql"`
	SQLSHA256      string                `json:"sql_sha256"`
	TimeoutSeconds int                   `json:"timeout_seconds"`
	ReadOnly       bool                  `json:"read_only"`
	Expect         transport.Destination `json:"expect"`
	Params         map[string]any        `json:"params"`
}

// BuildRequest returns the plugin's stdin for one run.
func (r *Runner) BuildRequest(req transport.Request) ([]byte, error) {
	if req.SQL == "" {
		return nil, fmt.Errorf("empty SQL")
	}
	if !utf8.ValidString(req.SQL) {
		return nil, fmt.Errorf("SQL is not valid UTF-8") // JSON could not carry it exactly
	}
	secs := int((req.Timeout + time.Second - 1) / time.Second)
	if secs < 1 || secs > 86400 {
		return nil, fmt.Errorf("timeout out of range: %v", req.Timeout)
	}
	sum := sha256.Sum256([]byte(req.SQL))
	return json.Marshal(Request{
		Protocol: ProtocolVersion, Target: r.Target, SQL: req.SQL, SQLSHA256: hex.EncodeToString(sum[:]),
		TimeoutSeconds: secs, ReadOnly: req.ReadOnly, Expect: req.Expect, Params: r.Params,
	})
}

// run is one run in flight.
type run struct {
	cmd       *exec.Cmd
	done      chan transport.Outcome
	cancelled atomic.Bool
	killed    atomic.Bool
	started   bool
}

func (x *run) Done() <-chan transport.Outcome { return x.done }

func (x *run) signal(sig syscall.Signal) {
	if x.started && x.cmd.Process != nil {
		syscall.Kill(-x.cmd.Process.Pid, sig)
	}
}

// Cancel asks the plugin to stop: SIGTERM to its process group, which lets
// an ssh in the command close its connections and hang up the remote side.
func (x *run) Cancel() {
	x.cancelled.Store(true)
	x.signal(syscall.SIGTERM)
}

// Kill stops the process group at once.
func (x *run) Kill() {
	x.killed.Store(true)
	x.signal(syscall.SIGKILL)
}

// Start begins a run.
func (r *Runner) Start(req transport.Request, sink transport.Sink) (transport.Run, error) {
	stdin, err := r.BuildRequest(req)
	if err != nil {
		return nil, err
	}
	progress := req.Progress
	if progress == nil {
		progress = func(string) {}
	}

	x := &run{done: make(chan transport.Outcome, 1)}
	x.cmd = exec.Command(r.Command[0], r.Command[1:]...)
	x.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// All three are real pipes handled here, so Wait returns as soon as the
	// plugin exits, and "its output was read to the end" is known here
	// rather than inferred from Wait.
	var pipes [3][2]*os.File // stdin, stdout, stderr: {read, write}
	for i := range pipes {
		rd, wr, err := os.Pipe()
		if err != nil {
			for _, p := range pipes[:i] {
				p[0].Close()
				p[1].Close()
			}
			return nil, err
		}
		pipes[i] = [2]*os.File{rd, wr}
	}
	inR, inW := pipes[0][0], pipes[0][1]
	outR, outW := pipes[1][0], pipes[1][1]
	errR, errW := pipes[2][0], pipes[2][1]
	x.cmd.Stdin, x.cmd.Stdout, x.cmd.Stderr = inR, outW, errW

	st := &state{}
	startTime := time.Now()
	progress("starting the plugin")
	err = x.cmd.Start()
	inR.Close() // the child has its own copies now
	outW.Close()
	errW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		errR.Close()
		x.done <- transport.Outcome{
			Status: transport.StatusFailed, Certainty: transport.NotSent, FailureCode: transport.FailTransport,
			Message: "could not start the command: " + err.Error(),
		}
		return x, nil
	}
	x.started = true

	go func() {
		// A plugin may stop reading early; closing inW below unblocks this.
		inW.Write(stdin)
		inW.Close()
	}()
	outWatch, errWatch := &watchedReader{f: outR}, &watchedReader{f: errR}
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		st.readStderr(errWatch, progress)
	}()
	go func() {
		defer readers.Done()
		out := readStdout(outWatch, sink, func(err error) {
			st.setStdoutErr(err)
			x.Kill()
		})
		st.mu.Lock()
		st.out = out
		st.mu.Unlock()
	}()
	go func() {
		waitErr := x.cmd.Wait()
		inW.Close()
		drained := make(chan struct{})
		go func() {
			readers.Wait()
			close(drained)
		}()
		exitAt := time.Now()
		outWatch.exited(exitAt)
		errWatch.exited(exitAt)
		tick := time.NewTicker(DrainTime / 10)
	wait:
		for {
			select {
			case <-drained:
				break wait
			case <-tick.C:
				// Held open: with the plugin gone, a reader has spent
				// DrainTime in all waiting for more data. Time spent storing
				// rows doesn't count. After Kill, nobody waits for the outcome.
				if outWatch.waitedAfterExit() > DrainTime || errWatch.waitedAfterExit() > DrainTime || x.killed.Load() {
					st.setStdoutErr(fmt.Errorf("the plugin exited but its output was held open by another process, so it could not be read to the end"))
					syscall.Kill(-x.cmd.Process.Pid, syscall.SIGKILL)
					outR.Close()
					errR.Close()
					<-drained
					break wait
				}
			}
		}
		tick.Stop()
		// The readers may have finished between ticks after waiting too long.
		if outWatch.waitedAfterExit() > DrainTime || errWatch.waitedAfterExit() > DrainTime {
			st.setStdoutErr(fmt.Errorf("the plugin exited but its output was held open by another process, so it could not be read to the end"))
		}
		outR.Close()
		errR.Close()
		// Make sure nothing in the group outlives the run.
		syscall.Kill(-x.cmd.Process.Pid, syscall.SIGKILL)
		exit := -1
		if x.cmd.ProcessState != nil && x.cmd.ProcessState.Exited() {
			exit = x.cmd.ProcessState.ExitCode()
		}
		var exitErr *exec.ExitError
		if waitErr != nil && !errors.As(waitErr, &exitErr) {
			st.setStdoutErr(fmt.Errorf("the plugin's run could not be completed cleanly (%v)", waitErr))
		}
		o := st.classify(exit, x.cancelled.Load(), x.killed.Load(), r.TrustConnectFailure)
		o.Duration = time.Since(startTime)
		x.done <- o
	}()
	return x, nil
}

// watchedReader adds up the time Reads spend waiting for data after the
// plugin exits. Time spent between Reads (storing rows) isn't counted, and
// data trickling in doesn't reset the total.
type watchedReader struct {
	f      *os.File
	mu     sync.Mutex
	since  time.Time // when the pending Read began; zero if none
	exitAt time.Time // zero until the plugin has exited
	waited time.Duration
}

func (w *watchedReader) Read(p []byte) (int, error) {
	w.mu.Lock()
	w.since = time.Now()
	w.mu.Unlock()
	n, err := w.f.Read(p)
	w.mu.Lock()
	w.waited += w.pendingLocked(time.Now())
	w.since = time.Time{}
	w.mu.Unlock()
	return n, err
}

// pendingLocked is the part of the pending Read's wait that falls after exit.
func (w *watchedReader) pendingLocked(now time.Time) time.Duration {
	if w.since.IsZero() || w.exitAt.IsZero() {
		return 0
	}
	start := w.since
	if start.Before(w.exitAt) {
		start = w.exitAt
	}
	return now.Sub(start)
}

func (w *watchedReader) exited(at time.Time) {
	w.mu.Lock()
	w.exitAt = at
	w.mu.Unlock()
}

// waitedAfterExit is the total time Reads have waited since the exit.
func (w *watchedReader) waitedAfterExit() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waited + w.pendingLocked(time.Now())
}

// stream is what stdout carried, checked line by line: a result set is
// "result", its rows (as wide as its columns), then "result_end" with the
// right count; "affected" stands alone. Each completed one is a statement.
type stream struct {
	lines      int   // result lines accepted
	open       bool  // a result set has started and not ended
	cols       int   // width of the open result set
	rows       int64 // rows in the open result set
	statements int   // result sets ended plus affected lines
}

// readStdout streams result lines into the sink. On the first failure it
// calls fail at once (which kills the run), then drains the rest. A result
// set left open at the end is not an error here: classify decides.
func readStdout(r io.Reader, sink transport.Sink, fail func(error)) *stream {
	s := &stream{}
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		line, err := readLine(br)
		if len(line) > 0 && err != errLineTooLong {
			if lerr := s.handle(line, sink); lerr != nil {
				fail(lerr)
				io.Copy(io.Discard, br)
				return s
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				fail(err)
				io.Copy(io.Discard, br)
			}
			return s
		}
	}
}

var errLineTooLong = fmt.Errorf("a result line was longer than %d MB", MaxLine>>20)

func readLine(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > MaxLine {
			return nil, errLineTooLong
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimRight(buf, "\n"), err
	}
}

type outLine struct {
	Type    string
	Columns *[]json.RawMessage
	Values  *[]json.RawMessage
	Rows    *int64
}

// parseOutLine reads a result line by exact key. encoding/json would match
// "VALUES" to Values, and the last of the two would win.
func parseOutLine(line []byte) (outLine, bool) {
	var l outLine
	if !utf8.Valid(line) || !jsonstrict.SurrogatesPaired(line) {
		return l, false // encoding/json would turn these into U+FFFD silently
	}
	m, ok := uniqueObject(string(line))
	if !ok || !isKind(m["type"], "string") || json.Unmarshal(m["type"], &l.Type) != nil {
		return l, false
	}
	for _, key := range []string{"columns", "values", "rows"} {
		if raw, ok := m[key]; ok && string(bytes.TrimSpace(raw)) == "null" {
			return l, false // encoding/json would read null as a zero count
		}
	}
	for key, dst := range map[string]**[]json.RawMessage{"columns": &l.Columns, "values": &l.Values} {
		if raw, ok := m[key]; ok {
			var v []json.RawMessage
			if json.Unmarshal(raw, &v) != nil || v == nil {
				return l, false
			}
			*dst = &v
		}
	}
	if raw, ok := m["rows"]; ok {
		var n int64
		if json.Unmarshal(raw, &n) != nil {
			return l, false
		}
		l.Rows = &n
	}
	return l, true
}

func (s *stream) handle(line []byte, sink transport.Sink) error {
	l, ok := parseOutLine(line)
	if !ok {
		return fmt.Errorf("bad result line from the plugin")
	}
	bad := func(what string) error { return fmt.Errorf("the plugin's results are malformed: %s", what) }
	switch l.Type {
	case "result":
		if s.open {
			return bad("a result set started inside another")
		}
		if l.Columns == nil || len(*l.Columns) == 0 {
			return bad("a result set without columns")
		}
		cols, err := cells(*l.Columns)
		if err != nil {
			return err
		}
		s.open, s.cols, s.rows = true, len(cols), 0
		s.lines++
		return storeErr(sink.ResultSet(cols))
	case "row":
		if !s.open {
			return bad("a row outside a result set")
		}
		if l.Values == nil || len(*l.Values) != s.cols {
			return bad("a row whose width doesn't match its columns")
		}
		vals, err := cells(*l.Values)
		if err != nil {
			return err
		}
		s.rows++
		s.lines++
		return storeErr(sink.Row(vals))
	case "result_end":
		if !s.open {
			return bad("result_end outside a result set")
		}
		if l.Rows == nil || *l.Rows != s.rows {
			return bad("result_end's row count doesn't match the rows sent")
		}
		s.open = false
		s.statements++
		s.lines++
		return nil
	case "affected":
		if s.open {
			return bad("affected inside a result set")
		}
		if l.Rows == nil || *l.Rows < 0 {
			return bad("affected without a row count")
		}
		s.statements++
		s.lines++
		return storeErr(sink.Affected(*l.Rows))
	}
	return fmt.Errorf("unknown result line type %q", l.Type)
}

// errStore marks a failure to store results (as opposed to bad input).
type errStore struct{ error }

func storeErr(err error) error {
	if err == nil {
		return nil
	}
	return errStore{err}
}

func cells(raws []json.RawMessage) ([]transport.Value, error) {
	out := make([]transport.Value, 0, len(raws))
	for _, raw := range raws {
		raw = bytes.TrimSpace(raw)
		var str string
		switch {
		case string(raw) == "null":
			out = append(out, transport.Value{Null: true})
		case len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &str) == nil:
			out = append(out, transport.Value{S: str})
		case len(raw) > 0 && raw[0] == '{':
			// Exactly {"b64": "..."}: no other key, not even "B64".
			m, ok := uniqueObject(string(raw))
			var enc string
			if !ok || len(m) != 1 || !isKind(m["b64"], "string") || json.Unmarshal(m["b64"], &enc) != nil {
				return nil, fmt.Errorf("bad value from the plugin")
			}
			v, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				return nil, fmt.Errorf("bad base64 value from the plugin")
			}
			out = append(out, transport.Value{S: string(v)})
		default:
			return nil, fmt.Errorf("bad value from the plugin")
		}
	}
	return out, nil
}

// state is what the stderr protocol told us.
type state struct {
	mu        sync.Mutex
	hello     bool
	sending   bool
	dest      *transport.Destination
	session   *session
	aborted   *aborted
	sqlErr    *scriptError
	done      *doneLine
	warnings  []string
	dropped   int    // warnings beyond MaxWarnings, counted but not kept
	lastOther string // the last non-protocol line: an ssh error followed by anything else isn't "never started"
	lastCut   bool   // lastOther was cut at 64 KB
	refused   bool   // an ssh agent refused an operation
	log       bytes.Buffer
	logCut    bool
	stdoutErr error
	out       *stream // what stdout carried; set once it is read to the end
	malformed string  // the first protocol line that didn't parse or validate
}

var knownCommand = map[string]bool{
	"SQLP-HELLO": true, "SQLP-DEST": true, "SQLP-SESSION": true, "SQLP-WARN": true,
	"SQLP-ABORTED": true, "SQLP-SENDING": true, "SQLP-ERROR": true, "SQLP-DONE": true,
}

// decode parses a protocol line's JSON object into v, and checks that each
// "name:type" field is present with that JSON type (string, number, bool).
func decode(arg string, v any, fields ...string) bool {
	if !utf8.ValidString(arg) || !jsonstrict.SurrogatesPaired([]byte(arg)) {
		return false // encoding/json would turn these into U+FFFD silently
	}
	m, ok := uniqueObject(arg)
	if !ok {
		return false
	}
	// encoding/json matches struct fields case-insensitively, under Unicode
	// folding ("ho\u017ft" fills Host), so only keys spelled exactly like a
	// field's tag are handed to it. Variants are just unknown extra keys.
	exact := map[string]json.RawMessage{}
	for _, tag := range jsonTags(v) {
		if raw, ok := m[tag]; ok {
			exact[tag] = raw
		}
	}
	b, err := json.Marshal(exact)
	if err != nil || json.Unmarshal(b, v) != nil {
		return false
	}
	for _, f := range fields {
		name, kind, _ := strings.Cut(f, ":")
		if !isKind(m[name], kind) {
			return false
		}
	}
	return true
}

// jsonTags lists the JSON names of the struct v points to.
func jsonTags(v any) []string {
	t := reflect.TypeOf(v).Elem()
	var tags []string
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			tags = append(tags, name)
		}
	}
	return tags
}

// uniqueObject parses one JSON object with no repeated key and nothing
// after it.
func uniqueObject(arg string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(strings.NewReader(arg))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	m := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey {
			return nil, false
		}
		if _, dup := m[key]; dup {
			return nil, false
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return nil, false
		}
		m[key] = raw
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false // trailing data
	}
	return m, true
}

func isKind(raw json.RawMessage, kind string) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch kind {
	case "string":
		return raw[0] == '"'
	case "bool":
		return string(raw) == "true" || string(raw) == "false"
	case "number":
		return raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9')
	}
	return false
}

// inOrder reports whether a protocol line may come now. Call with mu held.
// HELLO comes first and once; DEST and SESSION at most once each, before
// SENDING; then SENDING once; then exactly one of ABORTED (before SENDING),
// or ERROR or DONE (after it); nothing but WARN after that.
func (st *state) inOrder(cmd string) bool {
	ended := st.aborted != nil || st.sqlErr != nil || st.done != nil || st.malformed != ""
	switch {
	case cmd == "SQLP-HELLO":
		return !st.hello
	case !st.hello:
		return false
	case cmd == "SQLP-WARN":
		return true
	case ended:
		return false
	}
	switch cmd {
	case "SQLP-DEST":
		return !st.sending && st.dest == nil
	case "SQLP-SESSION":
		return !st.sending && st.session == nil
	case "SQLP-SENDING", "SQLP-ABORTED":
		return !st.sending
	case "SQLP-ERROR", "SQLP-DONE":
		return st.sending
	}
	return false
}

func (st *state) malform(cmd string) {
	if st.malformed == "" {
		st.malformed = cmd
	}
}

var validAbortCode = map[string]bool{
	transport.FailDestinationMismatch: true, transport.FailTransport: true, transport.FailInternal: true,
}

var validExecuted = map[string]bool{transport.ExecAll: true, transport.ExecPartial: true, transport.ExecNone: true}

func (e *scriptError) valid(arg string) bool {
	switch e.Kind {
	case "sql", "timeout":
		var x scriptError
		if !decode(arg, &x, "code:number", "executed:string", "statement:number") || !validExecuted[e.Executed] || e.Message == "" {
			return false
		}
		// "none" ran nothing; "partial" means some statements completed.
		return e.Statement >= 0 && (e.Executed != transport.ExecNone || e.Statement == 0) &&
			(e.Executed != transport.ExecPartial || e.Statement > 0)
	case "unknown":
		return true
	}
	return false
}

type session struct {
	ReadOnly bool `json:"read_only"`
}

type aborted struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type scriptError struct {
	Kind      string `json:"kind"` // sql | timeout | unknown
	Code      int    `json:"code"`
	Message   string `json:"message"`
	Statement int    `json:"statement"`
	Executed  string `json:"executed"`
}

type doneLine struct {
	Statements int    `json:"statements"`
	Executed   string `json:"executed"`
}

func (st *state) setStdoutErr(err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stdoutErr == nil {
		st.stdoutErr = err
	}
}

const logCutMarker = "[the transport log stops here: it is capped at 1 MB]\n"

// appendLog keeps the log within MaxLog, marker included, and says so
// wherever something was left out. Call with mu held.
func (st *state) appendLog(line string, lineCut bool) {
	if st.logCut {
		return
	}
	entry := line
	if lineCut {
		entry += " [line cut at 64 KB]"
	}
	entry += "\n"
	if st.log.Len()+len(entry)+len(logCutMarker) > MaxLog {
		st.log.WriteString(logCutMarker)
		st.logCut = true
		return
	}
	st.log.WriteString(entry)
}

func (st *state) readStderr(r io.Reader, progress func(string)) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		raw, cut, err := readCapped(br, 64<<10)
		if err != nil && len(raw) == 0 {
			return
		}
		line := strings.TrimRight(string(raw), "\r")
		st.mu.Lock()
		st.appendLog(line, cut)
		cmd, arg, _ := strings.Cut(line, " ")
		bare := cmd == "SQLP-HELLO" || cmd == "SQLP-SENDING"
		if strings.HasPrefix(cmd, "SQLP-") && (cut || !knownCommand[cmd] || !st.inOrder(cmd) || bare && line != cmd) {
			// Cut short, unknown to this version, out of order (a second
			// DEST, results claimed before SENDING, anything after the end…),
			// or with text after a line that takes none.
			st.malform(cmd)
			st.mu.Unlock()
			continue
		}
		switch cmd {
		case "SQLP-HELLO":
			st.hello = true
			st.mu.Unlock()
			progress("plugin started; checking destination")
			continue
		case "SQLP-DEST":
			var d transport.Destination
			if decode(arg, &d, "host:string", "port:number", "user:string", "schema:string") && d.Port > 0 {
				st.dest = &d
			} else {
				st.malform(cmd)
			}
		case "SQLP-SESSION":
			var s session
			if decode(arg, &s, "read_only:bool") {
				st.session = &s
			} else {
				st.malform(cmd)
			}
		case "SQLP-ABORTED":
			var a aborted
			if decode(arg, &a, "code:string", "message:string") && validAbortCode[a.Code] && a.Message != "" {
				st.aborted = &a
			} else {
				st.malform(cmd)
			}
		case "SQLP-SENDING":
			st.sending = true
			st.mu.Unlock()
			progress("running")
			continue
		case "SQLP-ERROR":
			var e scriptError
			if decode(arg, &e, "kind:string", "message:string") && e.valid(arg) {
				st.sqlErr = &e
			} else {
				st.malform(cmd)
			}
		case "SQLP-DONE":
			var d doneLine
			if decode(arg, &d, "statements:number", "executed:string") && d.Executed == transport.ExecAll && d.Statements >= 0 {
				st.done = &d
			} else {
				st.malform(cmd)
			}
		case "SQLP-WARN":
			if len(st.warnings) < MaxWarnings {
				st.warnings = append(st.warnings, arg)
			} else {
				st.dropped++
			}
		default:
			st.lastOther = line // even "": certainty needs the very last line
			st.lastCut = cut    // and all of it
			if line != "" {
				st.refused = st.refused || strings.Contains(line, "agent refused operation")
			}
		}
		st.mu.Unlock()
	}
}

// readCapped reads one line, keeping at most max bytes of it; the rest of an
// over-long line is read and dropped, so the writer never blocks.
// cut reports whether content bytes (not the newline) were dropped.
func readCapped(br *bufio.Reader, max int) (line []byte, cut bool, err error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		content := bytes.TrimSuffix(chunk, []byte("\n"))
		n := min(len(content), max-len(buf))
		buf = append(buf, content[:n]...)
		if n < len(content) {
			cut = true
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, cut, err
	}
}

// Terminal failures of ssh or docker, common wrappers around a plugin, that
// happen before anything remote can have started. Only the last diagnostic
// line counts, and only with no sign of the plugin at all.
var preExec = regexp.MustCompile(`^(` +
	`ssh: connect to host \S+ port \d+: (Connection refused|Connection timed out|Operation timed out|No route to host|Network is unreachable)` +
	`|ssh: Could not resolve hostname \S+: .*` +
	`|\S+: Permission denied \(.*\)\.` +
	`|Host key verification failed\.` +
	`|Error response from daemon: (No such container|Container \S+ is not running).*` +
	`)$`)

// classify turns what happened into an Outcome. "Not sent" needs positive
// evidence (spec §6.3): a well-formed SQLP-ABORTED, or (where the target opts
// in with not_sent_on_connect_failure) an ssh or docker failure with no
// sign of the plugin.
func (st *state) classify(exit int, cancelled, killed, trustConnectFailure bool) transport.Outcome {
	st.mu.Lock()
	defer st.mu.Unlock()
	o := transport.Outcome{Destination: st.dest, Warnings: st.warnings, Log: st.log.String()}
	if st.out != nil {
		o.Unfinished = st.out.open
	}
	if st.session != nil {
		o.ReadOnly = st.session.ReadOnly
	}
	lastOther := st.lastOther
	if st.dropped > 0 {
		where := "in the transport log"
		if st.logCut {
			where = "not all of them kept: the transport log reached its cap"
		}
		o.Warnings = append(append([]string(nil), st.warnings...), fmt.Sprintf("… and %d more warnings, %s", st.dropped, where))
	}
	out := st.out
	if out == nil {
		out = &stream{}
	}
	unknown := func(msg string) transport.Outcome {
		o.Status, o.Certainty, o.FailureCode, o.Message = transport.StatusFailed, transport.MayHaveRun, transport.FailOutcomeUnknown, msg
		return o
	}

	switch {
	case st.stdoutErr != nil:
		var se errStore
		if errors.As(st.stdoutErr, &se) {
			return unknown("results could not be stored (" + se.Error() + "); the SQL may have run")
		}
		return unknown(st.stdoutErr.Error() + "; the SQL may have run")

	case st.malformed != "":
		return unknown("the plugin sent a malformed " + st.malformed + " line; the SQL may have run")

	case out.lines > 0 && !st.sending:
		return unknown("the plugin sent results without reporting SENDING; the SQL may have run")

	case st.done != nil && out.open:
		return unknown("the plugin reported success, but its last result set never ended; the SQL may have run")

	case st.done != nil && out.statements != st.done.Statements:
		return unknown(fmt.Sprintf("the plugin reported %d statements done, but its results show %d; the SQL may have run",
			st.done.Statements, out.statements))

	case st.sqlErr != nil && st.sqlErr.Kind != "unknown" && out.open && st.sqlErr.Executed == transport.ExecAll:
		return unknown("the plugin reported every statement complete, but a result set never ended; the SQL may have run")

	case st.sqlErr != nil && st.sqlErr.Kind != "unknown" && out.statements != st.sqlErr.Statement:
		return unknown(fmt.Sprintf("the plugin reported %d statements done before the error, but its results show %d; the SQL may have run",
			st.sqlErr.Statement, out.statements))

	case st.done != nil && st.sqlErr == nil && exit == 0:
		o.Status, o.Certainty, o.Executed = transport.StatusOK, transport.Completed, transport.ExecAll
		return o

	case st.sqlErr != nil && st.sqlErr.Kind != "unknown" && exit != map[string]int{"sql": 2, "timeout": 3}[st.sqlErr.Kind]:
		return unknown(fmt.Sprintf("the plugin reported a %s error but exited with status %d; the SQL may have run", st.sqlErr.Kind, exit))

	case st.sqlErr != nil && st.sqlErr.Kind == "sql":
		o.Status, o.Certainty, o.Executed = transport.StatusError, transport.Completed, st.sqlErr.Executed
		o.Error = &transport.SQLError{Code: st.sqlErr.Code, Message: st.sqlErr.Message}
		o.Message = fmt.Sprintf("[%d] %s", st.sqlErr.Code, st.sqlErr.Message)
		return o

	case st.sqlErr != nil && st.sqlErr.Kind == "timeout":
		o.Status, o.Certainty, o.Executed = transport.StatusTimeout, transport.Completed, st.sqlErr.Executed
		o.Error = &transport.SQLError{Code: st.sqlErr.Code, Message: st.sqlErr.Message}
		if o.Executed == transport.ExecAll {
			o.Message = "every statement completed around the timeout: " + st.sqlErr.Message
		} else {
			o.Message = "stopped at the timeout: " + st.sqlErr.Message
		}
		return o

	case st.sqlErr != nil:
		return unknown("the plugin failed after sending the SQL: " + st.sqlErr.Message)

	case st.aborted != nil && !st.sending && exit == 4:
		o.Status, o.Certainty, o.Message = transport.StatusFailed, transport.NotSent, st.aborted.Message
		switch st.aborted.Code {
		case transport.FailDestinationMismatch:
			o.FailureCode = transport.FailDestinationMismatch
		case transport.FailInternal:
			o.FailureCode = transport.FailInternal
		default:
			o.FailureCode = transport.FailTransport
		}
		if cancelled && o.FailureCode != transport.FailDestinationMismatch {
			o.FailureCode = transport.FailCancelled
			o.Message = "cancelled before the SQL was sent: " + o.Message
		}
		return o

	case !st.hello && st.dest == nil && st.session == nil && !st.sending && st.done == nil && st.sqlErr == nil &&
		!cancelled && !killed && (exit == 255 || exit == 1) && !st.lastCut && preExec.MatchString(lastOther):
		if !trustConnectFailure {
			// Only the target's config can say the plugin sits behind this
			// ssh or docker, so that their failure proves it never started.
			return unknown("the command exited with an ssh or docker connection error (" + lastOther +
				") and the plugin never reported in; whether the SQL ran can't be established")
		}
		msg := "the command failed before the plugin started: " + lastOther
		if st.refused {
			msg = "SSH agent refused to sign (key locked, or a confirmation declined or timed out?): " + lastOther
		}
		o.Status, o.Certainty, o.FailureCode, o.Message = transport.StatusFailed, transport.NotSent, transport.FailTransport, msg
		return o

	case cancelled || killed:
		why := "cancelled"
		if killed && !cancelled {
			why = "stopped at the app's deadline"
		}
		switch {
		case !st.hello:
			return unknown(why + " before the plugin reported in: no contact was made, so it very likely never ran, but that can't be confirmed")
		case !st.sending:
			return unknown(why + " while the plugin was preparing (before it reported sending the SQL); it may still have sent it")
		}
		return unknown(why + " after the SQL was sent; it may have run, possibly partly")
	}
	msg := fmt.Sprintf("the run ended without a result (exit %d)", exit)
	if lastOther != "" {
		msg += ": " + lastOther
	}
	return unknown(msg)
}
