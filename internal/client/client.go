// Package client is the agent's side of sql-pending as a command: it makes
// and keeps the agent's key, pairs, submits a request, waits for the approver and
// prints the result. The rules an agent must not get wrong live here: never
// a duplicate request, and never a silent resend of SQL that may have run.
package client

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/durable"
	"github.com/pjlsergeant/sql-pending/internal/escape"
)

// Exit statuses. They are the contract with scripts and agents.
const (
	ExitOK       = 0  // the result was printed and the SQL succeeded
	ExitError    = 1  // usage, configuration, or an error from the server
	ExitNotRun   = 2  // rejected, expired or never sent: nothing ran
	ExitSQLError = 3  // it ran and the SQL failed or timed out; the result was printed
	ExitMayHave  = 4  // it may have run: do not send it again unchecked
	ExitWaiting  = 75 // not decided yet, or the server is not there: run the same command again
)

// Commands are the first arguments this package handles.
var Commands = map[string]bool{"keygen": true, "connect": true, "whoami": true, "targets": true, "ask": true, "result": true, "withdraw": true}

// The environment is where an agent's identity belongs: a secret store
// puts it there, and nothing about it need touch the disk.
const (
	EnvKey    = "SQL_PENDING_AGENT_KEY"  // the agent's private key (from keygen)
	EnvServer = "SQL_PENDING_SERVER"     // HOST:PORT
	EnvPin    = "SQL_PENDING_SERVER_KEY" // the server's fingerprint, sha256//…
	EnvDir    = "SQL_PENDING_AGENT"      // where open requests are kept
)

// Usage is the client's part of the usage text.
const Usage = `As an agent. Identity comes from the environment:
  SQL_PENDING_AGENT_KEY   the agent's private key, from "sql-pending keygen"
  SQL_PENDING_SERVER      HOST:PORT
  SQL_PENDING_SERVER_KEY  the server's fingerprint (sha256//…)
Open requests are kept in --agent DIR, $SQL_PENDING_AGENT or ./sql-pending-agent.
Files there (agent.key, server.json) are used when the environment has
nothing, but the environment is the better place for a key.

  sql-pending keygen [--file]
        print a new key for SQL_PENDING_AGENT_KEY and its fingerprint; it is
        saved nowhere. With --file, write it to agent.key instead.
  sql-pending connect [HOST:PORT SERVER-FINGERPRINT] [--name NAME]
        ask to be paired. With arguments, remember the server in server.json.
  sql-pending whoami
        show this agent's fingerprint and where its key and server come from
  sql-pending targets
        list the targets you may use
  sql-pending ask --why "REASON" [--target T] [--timeout SECS] [--wait 90s] [--table] [-e SQL | FILE]
        submit SQL (from -e, a file or stdin), wait for the decision, print the result
  sql-pending result TOKEN [--wait 90s] [--table]
        go on waiting for a request, or fetch its result
  sql-pending withdraw TOKEN
        take back a request that hasn't been decided

Exit status: 0 result printed; 2 nothing ran (rejected, expired, not sent);
3 the SQL failed (result printed); 4 it MAY HAVE RUN: check before sending it
again; 75 still waiting: run the same command again, it never duplicates.
`

// Env is what a run of the client can touch. Tests replace the clock.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Sleep          func(time.Duration)
	Now            func() time.Time
	Getenv         func(string) string
}

type server struct {
	URL string `json:"url"`
	Pin string `json:"pin"`
}

// entry is one request this agent has made and not finished with. It is
// saved before the request is sent, so nothing that happens to this process
// can turn one request into two.
type entry struct {
	Key     string `json:"key"`   // sha256 of who asks, whom, and the body
	Agent   string `json:"agent"` // the asking key's fingerprint
	Server  string `json:"server"`
	Idem    string `json:"idempotency_key"` // sent with every attempt
	Body    string `json:"body"`
	Token   string `json:"token,omitempty"`
	MayHave bool   `json:"may_have_run,omitempty"`
	// Again is the idempotency key of the request that --again is sending in
	// place of one that may have run. The mark stays until that one exists.
	Again string `json:"again_idempotency_key,omitempty"`
}

type envelope struct {
	Type         string          `json:"type"`
	Reason       string          `json:"reason"`
	Fingerprint  string          `json:"fingerprint"`
	Targets      []target        `json:"targets"`
	Default      string          `json:"default_target"`
	Token        string          `json:"token"`
	RetryAfterMs int             `json:"retryAfterMs"`
	Certainty    string          `json:"certainty"`
	Consumed     bool            `json:"consumed"`
	Error        *envError       `json:"error"`
	Data         json.RawMessage `json:"data"`
	Guidance     string          `json:"_guidanceForAgents"`
}

type target struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type envError struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	UserMessage string `json:"userMessage"`
}

type run struct {
	Env
	dir      string
	srv      server
	http     *http.Client
	fp       string
	keyFrom  string     // where the key came from, for whoami
	keyNote  string     // and what to say about that
	srvFrom  string     // and the server
	deadline time.Time  // of the whole command, if it has one
	held     []*os.File // locks, let go when the command ends
	calls    int        // made to the server by this command
}

// tokenForm is a request token: the only thing accepted as one, since
// tokens are printed and put in paths.
var tokenForm = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Main runs one client command and returns its exit status.
func Main(args []string, env Env) int {
	if env.Sleep == nil {
		env.Sleep = time.Sleep
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.Getenv == nil {
		env.Getenv = os.Getenv
	}
	r := &run{Env: env}
	defer func() {
		for _, f := range r.held {
			f.Close()
		}
	}()
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	fs.Usage = func() { fmt.Fprint(env.Stderr, Usage) }
	dir := fs.String("agent", "", "where open requests are kept (default $SQL_PENDING_AGENT or ./sql-pending-agent)")
	toFile := fs.Bool("file", false, "keygen: write the key to agent.key instead of printing it")
	name := fs.String("name", "", "connect: the name to suggest to the approver")
	why := fs.String("why", "", "ask: what you want and why, one line; the human reads it first")
	tgt := fs.String("target", "", "ask: the target to run on (default: your default)")
	timeout := fs.Int("timeout", 0, "ask: seconds the SQL may run (default: the server's)")
	wait := fs.Duration("wait", 90*time.Second, "ask, result: how long to wait for the decision before exiting 75")
	table := fs.Bool("table", false, "ask, result: print tables, escaped for a terminal, instead of JSON")
	sql := fs.String("e", "", "ask: the SQL")
	again := fs.Bool("again", false, "ask: send SQL again although an earlier run of it may have run")
	// Flags may come before or after the positional arguments.
	var pos []string
	rest := args[1:]
	for {
		if err := fs.Parse(rest); err != nil {
			return ExitError
		}
		if fs.NArg() == 0 {
			break
		}
		pos, rest = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	var err error
	if *dir == "" {
		if *dir = env.Getenv(EnvDir); *dir == "" {
			*dir = "sql-pending-agent"
		}
	}
	if r.dir, err = filepath.Abs(*dir); err != nil {
		return r.fail(err.Error())
	}
	for _, tok := range pos {
		if (args[0] == "result" || args[0] == "withdraw") && !tokenForm.MatchString(tok) {
			return r.fail("that is not a request token (32 hex digits)")
		}
	}
	code := ExitOK
	switch args[0] {
	case "keygen":
		err = r.keygen(*toFile)
	case "connect":
		if len(pos) != 0 && len(pos) != 2 {
			return r.fail("usage: sql-pending connect [HOST:PORT SERVER-FINGERPRINT] [--name NAME]")
		}
		code, err = r.connect(pos, *name)
	case "whoami":
		if err = r.open(); err == nil {
			r.identity(r.Stdout)
		}
	case "targets":
		code, err = r.targets()
	case "ask":
		if len(pos) > 1 {
			return r.fail("ask takes one file at most")
		}
		code, err = r.ask(*tgt, *why, *sql, pos, *timeout, *wait, *table, *again)
	case "result":
		if len(pos) != 1 {
			return r.fail("usage: sql-pending result TOKEN")
		}
		code, err = r.resume(pos[0], r.Now().Add(*wait), *table)
	case "withdraw":
		if len(pos) != 1 {
			return r.fail("usage: sql-pending withdraw TOKEN")
		}
		code, err = r.withdraw(pos[0])
	}
	if err != nil {
		return r.fail(err.Error())
	}
	return code
}

func (r *run) fail(msg string) int {
	fmt.Fprintln(r.Stderr, "sql-pending:", msg)
	return ExitError
}

func (r *run) say(format string, a ...any) { fmt.Fprintf(r.Stderr, format+"\n", a...) }

// ---- Identity ----

func (r *run) path(parts ...string) string {
	return filepath.Join(append([]string{r.dir}, parts...)...)
}

// writeFile replaces a file whole.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if e := tmp.Sync(); err == nil {
		err = e
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	// The name must survive a power loss too, or a request already sent
	// would be forgotten and sent again.
	return durable.SyncDir(filepath.Dir(path))
}

// keygen makes a key. It is printed for the operator to put in the agent's
// environment, and saved nowhere, unless a file was asked for.
func (r *run) keygen(toFile bool) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	_, leaf, err := selfSigned(key, r.Now())
	if err != nil {
		return err
	}
	fp := agents.Fingerprint(leaf)
	if toFile {
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			return err
		}
		// Created only if it isn't there: a key is never replaced, even by
		// two of these at once.
		f, err := os.OpenFile(r.path("agent.key"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists: it is this agent's identity, so it is not replaced", r.path("agent.key"))
		} else if err != nil {
			return err
		}
		_, err = f.Write(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
		if e := f.Sync(); err == nil {
			err = e
		}
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return fmt.Errorf("%s was not written whole (%w): remove it and run this again", r.path("agent.key"), err)
		}
		r.say("Wrote the key to %s", r.path("agent.key"))
		r.say("That works, but a key is better kept in the environment (%s), from a secret store.", EnvKey)
	} else {
		fmt.Fprintf(r.Stdout, "%s=%s\n", EnvKey, base64.StdEncoding.EncodeToString(der))
		r.say("")
		r.say("That line is the agent's private key. It has been saved nowhere:")
		r.say("put it in the agent's environment, from your secret store.")
	}
	r.say("Fingerprint: %s", fp)
	r.say("The approver checks that fingerprint when pairing this agent.")
	return nil
}

// selfSigned mints the certificate a key presents. The agent's identity is
// the key alone, so the certificate is made fresh each run and kept nowhere.
func selfSigned(key crypto.Signer, now time.Time) (tls.Certificate, *x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "sql-pending agent"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(7 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, leaf, nil
}

// parseKey reads a private key: what keygen prints (base64 of PKCS#8), or
// PEM, with real newlines or the two characters \n.
func parseKey(text string) (crypto.Signer, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, `\n`, "\n"))
	var der []byte
	if strings.Contains(text, "-----BEGIN") {
		block, _ := pem.Decode([]byte(text))
		if block == nil {
			return nil, errors.New("it is not valid PEM")
		}
		der = block.Bytes
	} else {
		var err error
		if der, err = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), "")); err != nil {
			return nil, errors.New("it is neither PEM nor what `sql-pending keygen` prints")
		}
	}
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
		return nil, errors.New("that kind of key cannot sign")
	}
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	return nil, errors.New("it is not a private key this understands (PKCS#8, EC or RSA)")
}

// loadKey finds the agent's key: the environment first, then a file.
func (r *run) loadKey() (crypto.Signer, error) {
	text := r.Getenv(EnvKey)
	r.keyFrom = "$" + EnvKey
	if text == "" {
		data, err := os.ReadFile(r.path("agent.key"))
		if err != nil {
			return nil, fmt.Errorf("this agent has no key: run `sql-pending keygen` and put what it prints in the environment (%s)", EnvKey)
		}
		text, r.keyFrom = string(data), r.path("agent.key")
		r.keyNote = "  (a file works, but the environment is the better place: " + EnvKey + ")"
	}
	key, err := parseKey(text)
	if err != nil {
		return nil, fmt.Errorf("the key from %s can't be used: %w", r.keyFrom, err)
	}
	return key, nil
}

// loadServer finds the server and its pin: the environment, then a file.
func (r *run) loadServer() error {
	host, pin := r.Getenv(EnvServer), r.Getenv(EnvPin)
	switch {
	case host != "" && pin != "":
		r.srvFrom = "$" + EnvServer + " and $" + EnvPin
	case host != "" || pin != "":
		return fmt.Errorf("set both %s and %s, or neither", EnvServer, EnvPin)
	default:
		data, err := os.ReadFile(r.path("server.json"))
		if err != nil {
			return fmt.Errorf("no server: set %s (HOST:PORT) and %s (its fingerprint), or run `sql-pending connect HOST:PORT SERVER-FINGERPRINT`", EnvServer, EnvPin)
		}
		var s server
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("%s: %w", r.path("server.json"), err)
		}
		host, pin, r.srvFrom = s.URL, s.Pin, r.path("server.json")
	}
	if !strings.HasPrefix(pin, "sha256//") {
		return errors.New("the server fingerprint looks like sha256//…=  (the approver gets it from `sql-pending fingerprint`)")
	}
	r.srv = server{URL: "https://" + strings.TrimSuffix(strings.TrimPrefix(host, "https://"), "/"), Pin: pin}
	return nil
}

// identity says who this agent is and where that comes from. Nothing about
// it is hidden from whoever runs it.
func (r *run) identity(w io.Writer) {
	fmt.Fprintf(w, "Fingerprint  %s\n", r.fp)
	fmt.Fprintf(w, "Key from     %s%s\n", r.keyFrom, r.keyNote)
	fmt.Fprintf(w, "Server       %s\n", r.srv.URL)
	fmt.Fprintf(w, "Server key   %s\n", r.srv.Pin)
	fmt.Fprintf(w, "Server from  %s\n", r.srvFrom)
	fmt.Fprintf(w, "Requests in  %s\n", r.path("requests"))
}

// open loads the agent's key and the server it talks to.
func (r *run) open() error {
	key, err := r.loadKey()
	if err != nil {
		return err
	}
	if err := r.loadServer(); err != nil {
		return err
	}
	cert, leaf, err := selfSigned(key, r.Now())
	if err != nil {
		return err
	}
	r.fp = agents.Fingerprint(leaf)
	pin := r.srv.Pin
	r.http = &http.Client{
		// A redirect would leave the pinned server, perhaps for plain HTTP.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{MaxIdleConnsPerHost: 1, TLSClientConfig: &tls.Config{
			Certificates:       []tls.Certificate{cert},
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // the server's certificate is self-signed: its key is pinned instead
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 {
					return errors.New("the server sent no certificate")
				}
				c, err := x509.ParseCertificate(raw[0])
				if err != nil {
					return err
				}
				if got := agents.Fingerprint(c); got != pin {
					return &errWrongServer{got, pin}
				}
				return nil
			},
		}}}
	return nil
}

// errWrongServer is a server whose key is not the pinned one. Nothing is
// sent to it, and it is never mistaken for a server that is merely away.
type errWrongServer struct{ got, want string }

func (e *errWrongServer) Error() string {
	return fmt.Sprintf("the server's key is %s, not the pinned %s: this is not the server you were given", e.got, e.want)
}

// errNoServer is a call that got no answer: the server not running is
// normal (it runs only while its approver's terminal is open).
type errNoServer struct{ err error }

func (e *errNoServer) Error() string { return e.err.Error() }

func (r *run) call(method, path string, body []byte, idem string) (int, *envelope, error) {
	// One call takes 30 seconds at most, and no more than the command has
	// left (but the first gets 10 seconds, or --wait 0 could never ask).
	limit := 30 * time.Second
	if !r.deadline.IsZero() {
		floor := time.Second
		if r.calls == 0 {
			floor = 10 * time.Second // once: later calls are not made past the deadline
		}
		limit = max(min(limit, r.deadline.Sub(r.Now())), floor)
	}
	r.calls++
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, r.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		var wrong *errWrongServer
		if errors.As(err, &wrong) {
			return 0, nil, wrong
		}
		return 0, nil, &errNoServer{err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return 0, nil, &errNoServer{err}
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil || env.Type == "" {
		return resp.StatusCode, nil, fmt.Errorf("the server answered %d with something that is not a sql-pending reply", resp.StatusCode)
	}
	return resp.StatusCode, &env, nil
}

// refused reports an error envelope.
func (r *run) refused(env *envelope) (int, error) {
	if env.Guidance != "" {
		r.say("%s", plain(env.Guidance))
	}
	code, msg := "", ""
	if env.Error != nil {
		code, msg = env.Error.Code, env.Error.Message
	}
	return ExitError, fmt.Errorf("the server refused: %s: %s", plain(code), plain(msg))
}

// plain makes server text safe to print.
func plain(s string) string { return escape.String(s, escape.Layout) }

// ---- Commands ----

func (r *run) connect(pos []string, name string) (int, error) {
	if len(pos) == 2 {
		if r.Getenv(EnvServer) != "" || r.Getenv(EnvPin) != "" {
			return 0, fmt.Errorf("the server already comes from the environment (%s, %s): run `sql-pending connect` without arguments", EnvServer, EnvPin)
		}
		if !strings.HasPrefix(pos[1], "sha256//") {
			return 0, errors.New("the server fingerprint looks like sha256//…=  (the approver gets it from `sql-pending fingerprint`)")
		}
		if _, err := r.loadKey(); err != nil {
			return 0, err // before anything is written
		}
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			return 0, err
		}
		data, _ := json.MarshalIndent(server{URL: pos[0], Pin: pos[1]}, "", "  ")
		if err := writeFile(r.path("server.json"), append(data, '\n')); err != nil {
			return 0, err
		}
	}
	if err := r.open(); err != nil {
		return 0, err
	}
	url := r.srv.URL
	r.identity(r.Stderr)
	r.say("")
	if status, env, err := r.call("GET", "/targets", nil, ""); err == nil && status == 200 {
		r.say("Already paired with %s.", url)
		return r.printTargets(env), nil
	}
	if name == "" {
		name, _ = os.Hostname()
	}
	body, _ := json.Marshal(map[string]string{"name_hint": name})
	_, env, err := r.call("POST", "/pair", body, "")
	if err != nil {
		var none *errNoServer
		if errors.As(err, &none) {
			r.say("%s did not answer (%v).", url, err)
			r.say("It runs only while its approver has it open. Run the same command again later.")
			return ExitWaiting, nil
		}
		return 0, err
	}
	if env.Type != "pairing_requested" {
		return r.refused(env)
	}
	fmt.Fprintln(r.Stdout, r.fp)
	r.say("Asked %s to pair this agent.", url)
	r.say("Give the fingerprint above to the approver, over a channel they trust:")
	r.say("they compare it with the one on their screen before pairing you.")
	r.say("Then `sql-pending targets` shows what you may use.")
	return ExitOK, nil
}

func (r *run) printTargets(env *envelope) int {
	for _, t := range env.Targets {
		def := ""
		if t.Name == env.Default {
			def = "  (default)"
		}
		fmt.Fprintf(r.Stdout, "%s\t%s%s\n", plain(t.Name), escape.String(t.Description, escape.Inline), def)
	}
	if len(env.Targets) == 0 {
		r.say("Paired, but with no targets: ask the approver to give you one.")
	}
	return ExitOK
}

func (r *run) targets() (int, error) {
	if err := r.open(); err != nil {
		return 0, err
	}
	_, env, err := r.call("GET", "/targets", nil, "")
	if err != nil {
		return r.unreachable(err)
	}
	if env.Type != "targets" {
		return r.refused(env)
	}
	return r.printTargets(env), nil
}

func (r *run) unreachable(err error) (int, error) {
	var none *errNoServer
	if !errors.As(err, &none) {
		return 0, err
	}
	r.say("The server did not answer (%v).", err)
	r.say("That is normal while its approver has it closed. Run the same command again later.")
	return ExitWaiting, nil
}

func (r *run) withdraw(token string) (int, error) {
	if err := r.open(); err != nil {
		return 0, err
	}
	_, env, err := r.call("DELETE", "/operations/"+token, nil, "")
	if err != nil {
		return r.unreachable(err)
	}
	if env.Type == "error" {
		return r.refused(env)
	}
	// Its record goes, under its lock and only if it is still this request's:
	// a run that is at work on it clears up after itself.
	if e := r.find(token); e != nil && r.lock(e.Key) == nil {
		if e = r.find(token); e != nil && !e.MayHave {
			os.Remove(r.entryPath(e.Key))
		}
	}
	r.say("Withdrawn. Nothing ran.")
	return ExitOK, nil
}

// ---- Asking ----

func (r *run) entryPath(key string) string { return r.path("requests", key+".json") }

func (r *run) save(e *entry) error {
	data, _ := json.MarshalIndent(e, "", "  ")
	return writeFile(r.entryPath(e.Key), append(data, '\n'))
}

// load reads a request's record. Only a record that is plainly not there
// counts as none: one that can't be read or trusted stops the command, since
// it may be all that says the SQL may have run.
func (r *run) load(key string) (*entry, error) {
	data, err := os.ReadFile(r.entryPath(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var e entry
	if err == nil {
		if err = json.Unmarshal(data, &e); err == nil && (e.Key != key || e.Idem == "" || (e.Token != "" && !tokenForm.MatchString(e.Token))) {
			err = errors.New("it is not a whole record")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("the record of this request (%s) can't be used: %w. It may be all that says the SQL was sent: look at it, and remove it only if you know that request is over", r.entryPath(key), err)
	}
	return &e, nil
}

// errBusy is another run of the client working on the same request.
var errBusy = errors.New("busy")

// lock makes this run the only one working on a request, until the command
// ends. Two that both found no record would otherwise both send it.
func (r *run) lock(key string) error {
	if _, err := os.Lstat(r.path("requests")); err != nil {
		if err := os.MkdirAll(r.path("requests"), 0o700); err != nil {
			return err
		}
		if err := durable.SyncDir(r.dir); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(r.path("requests", key+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errBusy
		}
		return err
	}
	r.held = append(r.held, f)
	return nil
}

func (r *run) busy() (int, error) {
	r.say("Another run of this same request is at work on it right now. Nothing was sent.")
	r.say("Wait for that one, or run this again when it has finished.")
	return ExitWaiting, nil
}

// find is the record of the request with a token, if there is one.
func (r *run) find(token string) *entry {
	names, _ := filepath.Glob(r.path("requests", "*.json"))
	for _, n := range names {
		var e entry
		// Only this agent's, on this server: another's token is not ours to act on.
		if data, err := os.ReadFile(n); err == nil && json.Unmarshal(data, &e) == nil && e.Token == token &&
			e.Key+".json" == filepath.Base(n) && e.Idem != "" && e.Agent == r.fp && e.Server == r.srv.URL {
			return &e
		}
	}
	return nil
}

// resume goes on with a request from its token.
func (r *run) resume(token string, deadline time.Time, table bool) (int, error) {
	if err := r.open(); err != nil {
		return 0, err
	}
	e := r.find(token)
	if e != nil {
		if err := r.lock(e.Key); err == errBusy {
			return r.busy()
		} else if err != nil {
			return 0, err
		}
		if e = r.find(token); e != nil && e.MayHave {
			r.say("Request %s MAY HAVE RUN. Check the data, or ask the approver.", token)
			return ExitMayHave, nil
		}
	}
	return r.poll(token, e, deadline, table)
}

func (r *run) readSQL(inline string, files []string) (string, error) {
	switch {
	case inline != "" && len(files) > 0:
		return "", errors.New("give the SQL with -e or as a file, not both")
	case inline != "":
		return inline, nil
	case len(files) == 1 && files[0] != "-":
		data, err := os.ReadFile(files[0])
		return string(data), err
	}
	if f, ok := r.Stdin.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			return "", errors.New("no SQL: give it with -e, as a file, or on stdin")
		}
	}
	data, err := io.ReadAll(io.LimitReader(r.Stdin, 1<<20))
	return string(data), err
}

func (r *run) ask(tgt, why, inline string, files []string, timeout int, wait time.Duration, table, again bool) (int, error) {
	if strings.TrimSpace(why) == "" {
		return 0, errors.New(`say why: --why "what you want and why" (the human reads it before the SQL)`)
	}
	sql, err := r.readSQL(inline, files)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(sql) == "" {
		return 0, errors.New("the SQL is empty")
	}
	if err := r.open(); err != nil {
		return 0, err
	}
	req := map[string]any{"why": why, "sql": sql}
	if tgt != "" {
		req["target"] = tgt
	}
	if timeout < 0 {
		return 0, errors.New("--timeout is a number of seconds, more than 0")
	}
	if timeout > 0 {
		req["timeout"] = timeout
	}
	body, _ := json.Marshal(req) // map keys are sorted: the same request is the same bytes
	// A request is the same request only from the same agent to the same
	// server: the server keeps idempotency keys per agent.
	sum := sha256.Sum256([]byte(r.fp + "\x00" + r.srv.URL + "\x00" + r.srv.Pin + "\x00" + string(body)))
	key := hex.EncodeToString(sum[:])
	if err := r.lock(key); err == errBusy {
		return r.busy()
	} else if err != nil {
		return 0, err
	}
	e, err := r.load(key)
	if err != nil {
		return 0, err
	}
	newIdem := func() (string, error) {
		b := make([]byte, 16)
		_, err := rand.Read(b)
		return hex.EncodeToString(b), err
	}
	idem := ""     // of the request to send, if one is to be sent
	first := false // whether no earlier run can have sent that key: a record with one may have been sent
	switch {
	case e == nil:
		e = &entry{Key: key, Agent: r.fp, Server: r.srv.URL, Body: string(body)}
		if e.Idem, err = newIdem(); err != nil {
			return 0, err
		}
		idem, first = e.Idem, true
	case e.Body != string(body):
		return 0, fmt.Errorf("the record of this request (%s) is of a different request: look at it before removing it", r.entryPath(key))
	case e.MayHave && !again:
		r.say("This exact request MAY HAVE RUN when it was sent before (request %s).", e.Token)
		r.say("It was not sent again. Check the data, or ask the approver.")
		r.say("To send it again knowing that, add --again.")
		return ExitMayHave, nil
	case e.MayHave:
		// Asked for knowingly. The mark stays until the new request exists.
		if e.Again == "" {
			if e.Again, err = newIdem(); err != nil {
				return 0, err
			}
			first = true
		}
		idem = e.Again
	case e.Token == "":
		idem = e.Idem // saved, but perhaps never received: the same request again
	default:
		r.say("This request is already waiting (%s): not sent again.", e.Token)
	}
	deadline := r.Now().Add(wait)
	r.deadline = deadline
	if idem != "" {
		if err := r.save(e); err != nil { // before it is sent
			return 0, err
		}
		for {
			status, env, err := r.call("POST", "/operations", body, idem)
			var none *errNoServer
			if err == nil && status == 503 && errCode(env) == "operation_unreadable" {
				// The server has this request and can't say what became of
				// it. The record stays, so it is never sent as a new one.
				return r.refused(env)
			}
			if errors.As(err, &none) || (err == nil && status == 503) {
				if err != nil {
					first = false // this send may have got through
				}
				if r.Now().Before(deadline) {
					r.Sleep(pause(5*time.Second, deadline.Sub(r.Now())))
				}
				if r.Now().Before(deadline) {
					continue
				}
				if err == nil {
					err = fmt.Errorf("status %d", status)
				}
				r.say("The server did not take the request (%v).", err)
				r.say("It is saved here. Run the same command again later: it will not be sent twice.")
				return ExitWaiting, nil
			}
			if err != nil {
				return 0, err
			}
			if env.Token == "" {
				// Refused: nothing was created. What was known before stands.
				if !first {
					// An earlier send may have got through, and this refusal
					// needn't speak for it. The same key is used next time.
				} else if e.MayHave {
					e.Again = ""
					r.save(e)
				} else {
					os.Remove(r.entryPath(key))
				}
				return r.refused(env)
			}
			if !tokenForm.MatchString(env.Token) {
				return 0, errors.New("the server answered with something that is not a request token")
			}
			e = &entry{Key: key, Agent: r.fp, Server: r.srv.URL, Body: string(body), Idem: idem, Token: env.Token}
			if err := r.save(e); err != nil {
				return 0, err
			}
			r.say("Request %s is with the approver.", e.Token)
			break
		}
	}
	return r.poll(e.Token, e, deadline, table)
}

func pause(want, left time.Duration) time.Duration {
	return max(min(want, left), 0)
}

// poll waits for a request's outcome until the deadline, and reports it.
func (r *run) poll(token string, e *entry, deadline time.Time, table bool) (int, error) {
	r.deadline = deadline
	done := func() {
		if e != nil {
			os.Remove(r.entryPath(e.Key))
		}
	}
	every, told := 5*time.Second, false
	stillWaiting := func(why string) (int, error) {
		r.say("Still waiting: %s.", why)
		r.say("Request %s is safe with the server; the approver may take hours.", token)
		r.say("Run the same command again, or `sql-pending result %s`. Do not submit it another way.", token)
		return ExitWaiting, nil
	}
	for {
		if r.calls > 0 && !r.Now().Before(deadline) {
			return stillWaiting("the request is with the approver") // out of time already: no further call
		}
		status, env, err := r.call("GET", "/operations/"+token, nil, "")
		var none *errNoServer
		waiting := "the server is not answering, which is normal while its approver has it closed"
		switch {
		case errors.As(err, &none):
			if !told {
				r.say("The server did not answer (%v). Still trying.", err)
				told = true
			}
		case err != nil:
			return 0, err
		case env.Type == "queued":
			waiting = map[string]string{"awaiting_decision": "the approver has not decided yet", "approved_waiting": "it is approved and waiting to run",
				"running": "it is running", "held": "it ran, and the approver is deciding what to share"}[env.Reason]
			if waiting == "" {
				waiting = plain(env.Reason)
			}
			if env.RetryAfterMs > 0 {
				every = max(every, time.Duration(env.RetryAfterMs)*time.Millisecond)
			}
		case env.Type == "approved":
			return r.result(env, table, done)
		case env.Type == "rejected":
			done()
			why := map[string]string{"human_denied": "The approver rejected it.", "withdrawn": "It was withdrawn.", "access_revoked": "Your access was removed.",
				"target_changed": "The target's configuration changed.", "target_removed": "The target no longer exists."}[errCode(env)]
			r.say("Not run. %s", why)
			if env.Error != nil && env.Error.UserMessage != "" {
				r.say("The approver says: %s", plain(env.Error.UserMessage))
			}
			return ExitNotRun, nil
		case env.Type == "timed_out":
			done()
			r.say("Not run: the approver did not decide in time. Ask again if it still matters.")
			return ExitNotRun, nil
		case env.Type == "failed" && env.Certainty == "not_sent":
			done()
			r.say("Not run: the SQL never reached the database. You may ask again.")
			r.say("%s", plain(env.Guidance))
			return ExitNotRun, nil
		case env.Type == "failed":
			if e != nil {
				e.MayHave = true
				if err := r.save(e); err != nil {
					r.say("(This could not be noted here: %v. Remember it yourself.)", err)
				}
			}
			r.say("THE SQL MAY HAVE RUN, possibly partly. Its outcome is unknown.")
			r.say("Do not send it again without checking the data or asking the approver.")
			r.say("%s", plain(env.Guidance))
			return ExitMayHave, nil
		case status == 503:
			waiting = "the server could not save its state yet"
		default:
			if status == 404 && e != nil {
				// The server took this request and no longer admits to it,
				// which is what one from an earlier pairing gets. Whether it
				// ran is not known here, so it is not forgotten.
				e.MayHave = true
				if err := r.save(e); err != nil {
					r.say("(This could not be noted here: %v. Remember it yourself.)", err)
				}
				r.say("The server no longer has request %s for this agent: it may belong to an earlier pairing.", token)
				r.say("Whether it ran is NOT KNOWN. Ask the approver, or check the data, before sending it again.")
				return ExitMayHave, nil
			}
			return r.refused(env)
		}
		if !r.Now().Before(deadline) {
			return stillWaiting(waiting)
		}
		r.Sleep(pause(every, deadline.Sub(r.Now())))
		every = min(every*3/2, 60*time.Second)
	}
}

func errCode(env *envelope) string {
	if env.Error == nil {
		return ""
	}
	return env.Error.Code
}

// ---- Results ----

type resultData struct {
	Shared   bool   `json:"shared"`
	Status   string `json:"status"`
	Executed string `json:"executed"`
	Results  []struct {
		Columns  []json.RawMessage   `json:"columns"`
		Rows     [][]json.RawMessage `json:"rows"`
		RowCount *int64              `json:"row_count"`
		Affected *int64              `json:"affected_rows"`
	} `json:"results"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Truncated bool `json:"truncated"`
	Omitted   int  `json:"results_omitted"`
}

func (r *run) result(env *envelope, table bool, done func()) (int, error) {
	if len(env.Data) == 0 {
		done()
		if env.Consumed {
			return 0, errors.New("this result was already fetched, and the time for fetching it again has passed")
		}
		return 0, errors.New("the server sent no result")
	}
	var d resultData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return 0, fmt.Errorf("the result could not be read: %w", err)
	}
	var buf bytes.Buffer
	if table {
		tables(&buf, &d)
	} else {
		json.Indent(&buf, env.Data, "", "  ")
		buf.WriteByte('\n')
	}
	if _, err := r.Stdout.Write(buf.Bytes()); err != nil {
		return 0, fmt.Errorf("the result could not be printed, so it is not forgotten; it can be fetched again: %w", err)
	}
	done()
	if !d.Shared {
		r.say("Approved and run, but the approver did not share the rows: only the outcome is above.")
	}
	if d.Truncated {
		r.say("The result was too big to send whole: it is cut short. The approver has all of it.")
	}
	switch d.Status {
	case "ok":
		return ExitOK, nil
	case "timeout":
		if d.Executed == "all" {
			r.say("The SQL reached its time limit, but every statement completed: its changes STAND. Do not send it again.")
			break
		}
		r.say("The SQL was stopped at its time limit. Statements executed: %s.", plain(d.Executed))
	default:
		if d.Error != nil {
			r.say("The SQL failed: error %d: %s", d.Error.Code, plain(d.Error.Message))
		}
		r.say("Statements executed: %s.", plain(d.Executed))
	}
	if d.Executed == "partial" {
		r.say("Earlier statements' changes STAND unless your SQL used its own transaction. Check before asking again.")
	}
	return ExitSQLError, nil
}

// cell is a value as text for a terminal: escaped, never raw.
func cell(raw json.RawMessage) string {
	var s string
	if string(raw) == "null" {
		return "NULL"
	}
	if json.Unmarshal(raw, &s) == nil {
		return escape.String(s, escape.Inline)
	}
	var b struct {
		B64 string `json:"b64"`
	}
	if json.Unmarshal(raw, &b) == nil {
		// Decoding skips line breaks, so only the canonical form is taken.
		if raw, err := base64.StdEncoding.DecodeString(b.B64); err == nil && base64.StdEncoding.EncodeToString(raw) == b.B64 {
			return "b64:" + b.B64
		}
	}
	return escape.String(string(raw), escape.Inline)
}

func tables(w io.Writer, d *resultData) {
	for i, res := range d.Results {
		if i > 0 {
			fmt.Fprintln(w)
		}
		if res.Affected != nil {
			fmt.Fprintf(w, "(%d rows affected)\n", *res.Affected)
			continue
		}
		rows := make([][]string, 0, len(res.Rows)+1)
		head := make([]string, len(res.Columns))
		for i, c := range res.Columns {
			head[i] = cell(c)
		}
		rows = append(rows, head)
		for _, row := range res.Rows {
			out := make([]string, len(row))
			for i, v := range row {
				out[i] = cell(v)
			}
			rows = append(rows, out)
		}
		width := make([]int, len(head))
		for _, row := range rows {
			for i, v := range row {
				if i < len(width) {
					width[i] = max(width[i], len([]rune(v)))
				}
			}
		}
		for n, row := range rows {
			var line []string
			for i, v := range row {
				pad := 0
				if i < len(width) {
					// One huge value must not pad every row to its width.
					pad = max(min(width[i], 80)-len([]rune(v)), 0)
				}
				line = append(line, v+strings.Repeat(" ", pad))
			}
			fmt.Fprintln(w, strings.TrimRight(strings.Join(line, "  "), " "))
			if n == 0 {
				var rule []string
				for _, n := range width {
					rule = append(rule, strings.Repeat("-", min(n, 80)))
				}
				fmt.Fprintln(w, strings.Join(rule, "  "))
			}
		}
		if res.RowCount != nil {
			fmt.Fprintf(w, "(%d rows)\n", *res.RowCount)
		}
	}
	if d.Omitted > 0 {
		fmt.Fprintf(w, "(%d more result sets were too big to send)\n", d.Omitted)
	}
}
