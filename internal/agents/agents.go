// Package agents keeps an instance's paired agents, blocked keys and
// pending pairing requests (spec §3).
package agents

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/pjlsergeant/sql-pending/internal/durable"
)

// Fingerprint is "sha256//" + base64 of the SHA-256 of the certificate's
// SubjectPublicKeyInfo: the form curl's --pinnedpubkey takes.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256//" + base64.StdEncoding.EncodeToString(sum[:])
}

// Agent is a paired client.
type Agent struct {
	Name          string    `toml:"name"`
	Targets       []string  `toml:"targets"`
	DefaultTarget string    `toml:"default_target"`
	PairedAt      time.Time `toml:"paired_at"`
	PairingID     string    `toml:"pairing_id"`
}

// Allowed reports whether the agent may use a target.
func (a *Agent) Allowed(target string) bool {
	for _, t := range a.Targets {
		if t == target {
			return true
		}
	}
	return false
}

// PairRequest is an unpaired client asking to be paired.
type PairRequest struct {
	Fingerprint string
	NameHint    string // untrusted, claimed by the client
	RemoteAddr  string
	FirstSeen   time.Time
	LastSeen    time.Time
}

type file struct {
	Agents  map[string]*Agent `toml:"agents"`
	Blocked struct {
		Fingerprints []string `toml:"fingerprints"`
	} `toml:"blocked"`
}

// Registry is agents.toml plus pending pairing requests (in memory only:
// an agent asks again after a restart).
type Registry struct {
	mu      sync.Mutex
	path    string
	agents  map[string]*Agent
	blocked map[string]bool
	pending map[string]*PairRequest
	unsaved bool // agents.toml may not match memory, or not survive a power loss
	now     func() time.Time
}

// Open reads home/agents.toml (missing is fine).
func Open(home string) (*Registry, error) {
	r := &Registry{
		path: filepath.Join(home, "agents.toml"), agents: map[string]*Agent{},
		blocked: map[string]bool{}, pending: map[string]*PairRequest{}, now: time.Now,
	}
	data, err := os.ReadFile(r.path)
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	md, err := toml.Decode(string(data), &f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, fmt.Errorf("%s: unknown keys %v", r.path, und)
	}
	names := map[string]bool{}
	for fp, a := range f.Agents {
		if a.Name == "" || a.PairingID == "" {
			return nil, fmt.Errorf("%s: agent %s needs a name and pairing_id", r.path, fp)
		}
		if names[a.Name] {
			return nil, fmt.Errorf("%s: two agents are named %q", r.path, a.Name)
		}
		names[a.Name] = true
		r.agents[fp] = a
	}
	for _, fp := range f.Blocked.Fingerprints {
		if r.agents[fp] != nil {
			return nil, fmt.Errorf("%s: %s is both paired and blocked; remove one", r.path, fp)
		}
		r.blocked[fp] = true
	}
	return r, nil
}

// save writes agents.toml. An error means the file still has its old
// contents. A write that is in place but might not survive a power loss is
// not an error: the change is made, and Retry writes it again. Call with mu
// held.
func (r *Registry) save() error {
	err := r.write()
	r.unsaved = err != nil
	if durable.Unsynced(err) {
		return nil
	}
	return err
}

// Retry writes agents.toml again if the last write wasn't certain. It reports
// whether that brought the file up to date.
func (r *Registry) Retry() (saved bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.unsaved {
		return false, nil
	}
	err = r.write()
	r.unsaved = err != nil
	return err == nil, err
}

// Unsaved reports whether agents.toml may be out of date.
func (r *Registry) Unsaved() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unsaved
}

func (r *Registry) write() error {
	var f file
	f.Agents = r.agents
	for fp := range r.blocked {
		f.Blocked.Fingerprints = append(f.Blocked.Fingerprints, fp)
	}
	sort.Strings(f.Blocked.Fingerprints)
	var buf bytes.Buffer
	buf.WriteString("# sql-pending paired agents. Edit only while the app is stopped.\n\n")
	if err := toml.NewEncoder(&buf).Encode(f); err != nil {
		return err
	}
	return durable.WriteFile(r.path, buf.Bytes())
}

// Lookup returns a copy of a paired agent, or nil.
func (r *Registry) Lookup(fp string) *Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a := r.agents[fp]; a != nil && !r.blocked[fp] {
		c := *a
		c.Targets = append([]string(nil), a.Targets...)
		return &c
	}
	return nil
}

// Blocked reports a dismissed key.
func (r *Registry) Blocked(fp string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blocked[fp]
}

// All returns every paired agent by fingerprint (copies).
func (r *Registry) All() map[string]Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]Agent{}
	for fp, a := range r.agents {
		out[fp] = *a
	}
	return out
}

// RequestPairing records a pairing request. It returns true when the
// request is new (so the TUI should ring), false for a repeat.
// MaxPending bounds the pairing requests waiting for the approver: anyone who can
// reach the port can make a key, and each new one rings their bell.
const MaxPending = 20

// ErrPairingFull means MaxPending requests are already waiting.
var ErrPairingFull = errors.New("too many pairing requests are waiting")

func (r *Registry) RequestPairing(fp, hint, addr string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.blocked[fp] {
		return false, errors.New("blocked")
	}
	if r.agents[fp] != nil {
		return false, errors.New("already paired")
	}
	now := r.now()
	if p := r.pending[fp]; p != nil {
		p.NameHint, p.RemoteAddr, p.LastSeen = hint, addr, now
		return false, nil
	}
	if len(r.pending) >= MaxPending {
		return false, ErrPairingFull
	}
	r.pending[fp] = &PairRequest{Fingerprint: fp, NameHint: hint, RemoteAddr: addr, FirstSeen: now, LastSeen: now}
	return true, nil
}

// Pending lists pairing requests, oldest first.
func (r *Registry) Pending() []PairRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []PairRequest
	for _, p := range r.pending {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FirstSeen.Before(out[j].FirstSeen) })
	return out
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

// Record puts a change on record (the audit log) once it is known to be
// valid and before it is made. If it fails, the change is not made. Taking
// access away has no Record: it must never wait for anything.
type Record func(a Agent) error

func (rec Record) run(a Agent) error {
	if rec == nil {
		return nil
	}
	return rec(a)
}

// Pair pairs a fingerprint with a fresh pairing id.
func (r *Registry) Pair(fp, name string, targets []string, defaultTarget string, rec Record) (*Agent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !namePattern.MatchString(name) {
		return nil, errors.New("name: 1–40 letters, digits, space, . _ -")
	}
	for other, a := range r.agents {
		if a.Name == name && other != fp {
			return nil, fmt.Errorf("another agent is already named %q", name)
		}
	}
	if err := checkTargets(targets, defaultTarget); err != nil {
		return nil, err
	}
	id := make([]byte, 8)
	rand.Read(id)
	a := &Agent{Name: name, Targets: targets, DefaultTarget: defaultTarget, PairedAt: r.now().UTC(), PairingID: hex.EncodeToString(id)}
	if err := rec.run(*a); err != nil {
		return nil, err
	}
	old, wasPending, wasBlocked := r.agents[fp], r.pending[fp], r.blocked[fp]
	r.agents[fp] = a
	delete(r.pending, fp)
	delete(r.blocked, fp)
	if err := r.save(); err != nil {
		delete(r.agents, fp)
		if old != nil {
			r.agents[fp] = old
		}
		if wasPending != nil {
			r.pending[fp] = wasPending
		}
		if wasBlocked {
			r.blocked[fp] = true
		}
		return nil, err
	}
	c := *a
	return &c, nil
}

func checkTargets(targets []string, def string) error {
	if def == "" {
		return nil
	}
	for _, t := range targets {
		if t == def {
			return nil
		}
	}
	return fmt.Errorf("default target %q is not one of its targets", def)
}

// SetTargets changes an agent's targets and default.
func (r *Registry) SetTargets(fp string, targets []string, defaultTarget string, rec Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.agents[fp]
	if a == nil {
		return errors.New("not paired")
	}
	if err := checkTargets(targets, defaultTarget); err != nil {
		return err
	}
	if err := rec.run(*a); err != nil {
		return err
	}
	old, oldDef := a.Targets, a.DefaultTarget
	a.Targets, a.DefaultTarget = targets, defaultTarget
	if err := r.save(); err != nil {
		a.Targets, a.DefaultTarget = old, oldDef
		return err
	}
	return nil
}

// Unpair removes an agent; with block, its key is refused from then on.
// Access is gone in memory even when the error says it could not be saved:
// Retry keeps trying, since a restart would otherwise bring it back.
func (r *Registry) Unpair(fp string, block bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.agents, fp)
	delete(r.pending, fp)
	if block {
		r.blocked[fp] = true
	}
	return r.save()
}

// Dismiss blocks a pending pairing request's key.
func (r *Registry) Dismiss(fp string) error { return r.Unpair(fp, true) }

// Unblock lets a blocked key ask to pair again.
func (r *Registry) Unblock(fp string, rec Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.blocked[fp] {
		return errors.New("not blocked")
	}
	if err := rec.run(Agent{}); err != nil {
		return err
	}
	delete(r.blocked, fp)
	if err := r.save(); err != nil {
		r.blocked[fp] = true
		return err
	}
	return nil
}

// BlockedList returns the blocked fingerprints, sorted.
func (r *Registry) BlockedList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for fp := range r.blocked {
		out = append(out, fp)
	}
	sort.Strings(out)
	return out
}

// Rename changes an agent's name. Operations belong to the key, so none
// move.
func (r *Registry) Rename(fp, name string, rec Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.agents[fp]
	if a == nil {
		return errors.New("not paired")
	}
	if !namePattern.MatchString(name) {
		return errors.New("name: 1–40 letters, digits, space, . _ -")
	}
	for other, b := range r.agents {
		if b.Name == name && other != fp {
			return fmt.Errorf("another agent is already named %q", name)
		}
	}
	if err := rec.run(*a); err != nil {
		return err
	}
	old := a.Name
	a.Name = name
	if err := r.save(); err != nil {
		a.Name = old
		return err
	}
	return nil
}
