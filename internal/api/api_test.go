package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/config"
	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/transport"
)

type nopRunner struct{}

func (nopRunner) MaxConcurrent() int   { return 1 }
func (nopRunner) Grace() time.Duration { return 0 }
func (nopRunner) Describe() string     { return "nop" }
func (nopRunner) Start(transport.Request, transport.Sink) (transport.Run, error) {
	return nil, errors.New("not in these tests")
}

func init() {
	transport.Register("nop", func(string, map[string]any) (transport.Runner, error) { return nopRunner{}, nil })
}

const cfgText = `
[targets.dev]
description = "Dev db"
color = "green"
confirm = "key"
read_only = false
transport = "nop"
[targets.dev.expect]
host = "h"
port = 1
user = "u"
schema = "s"
[targets.dev.nop]
`

type harness struct {
	t    *testing.T
	core *ops.Core
	addr string
	srv  *Server
}

func start(t *testing.T, pairing bool) *harness {
	home := t.TempDir()
	cfg, err := config.Parse([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Pairing = pairing
	st, _ := ops.OpenStore(home)
	reg, _ := agents.Open(home)
	core, errs := ops.Open(st, cfg, reg)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	cert, fp, err := LoadOrCreateCert(home)
	if err != nil {
		t.Fatal(err)
	}
	srv := New(core, reg, cert, fp, pairing, io.Discard)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Shutdown(); core.Close() })
	return &harness{t: t, core: core, addr: l.Addr().String(), srv: srv}
}

type client struct {
	fp   string
	http *http.Client
	base string
}

// newClient makes a key and a self-signed certificate, and pins the
// server's key the way an agent would.
func (h *harness) newClient() *client {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "agent"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	leaf, _ := x509.ParseCertificate(der)
	pin := h.srv.Fingerprint
	tc := &tls.Config{
		Certificates:       []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}},
		InsecureSkipVerify: true, // replaced by the pin below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil || agents.Fingerprint(c) != pin {
				return errors.New("server key does not match the pin")
			}
			return nil
		},
	}
	return &client{fp: agents.Fingerprint(leaf), base: "https://" + h.addr,
		http: &http.Client{Transport: &http.Transport{TLSClientConfig: tc, MaxIdleConnsPerHost: 1}}}
}

type reply struct {
	status int
	header http.Header
	env    map[string]any
}

func (c *client) do(t *testing.T, method, path string, body []byte, hdr ...string) reply {
	t.Helper()
	req, _ := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var env map[string]any
	data, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("not JSON: %s", data)
	}
	if _, ok := env["_guidanceForAgents"]; !ok {
		t.Fatalf("no guidance: %s", data)
	}
	return reply{resp.StatusCode, resp.Header, env}
}

func errCode(r reply) string {
	e, _ := r.env["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestUnpairedCanOnlyPair(t *testing.T) {
	h := start(t, true)
	c := h.newClient()
	r := c.do(t, "GET", "/targets", nil)
	if r.status != 403 || errCode(r) != "not_paired" || !strings.Contains(r.env["_guidanceForAgents"].(string), c.fp) {
		t.Fatalf("%+v", r)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("no Cache-Control: no-store")
	}
	if r := c.do(t, "POST", "/operations", []byte(`{"why":"w","sql":"SELECT 1"}`)); r.status != 403 {
		t.Fatalf("%+v", r)
	}
	big := []byte(strings.Repeat("x", 300<<10))
	for _, req := range []struct{ method, path string }{{"GET", "/nope"}, {"POST", "/targets"}, {"POST", "/operations"}} {
		if r := c.do(t, req.method, req.path, big); r.status != 403 || errCode(r) != "not_paired" {
			t.Fatalf("%v: %+v", req, r)
		}
	}
	r = c.do(t, "POST", "/pair", []byte(`{"name_hint":"tester"}`))
	if r.status != 202 || r.env["type"] != "pairing_requested" || r.env["fingerprint"] != c.fp {
		t.Fatalf("%+v", r)
	}
	if p := h.core.Snapshot().Pairing; len(p) != 1 || p[0].NameHint != "tester" {
		t.Fatalf("%+v", p)
	}

	// Pairing and unpairing take effect on the same open connection.
	h.core.PairAgent(c.fp, "tester", []string{"dev"}, "dev")
	r = c.do(t, "GET", "/targets", nil)
	targets, _ := r.env["targets"].([]any)
	if r.status != 200 || len(targets) != 1 || r.env["default_target"] != "dev" {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(strings.ToLower(jsonOf(r.env)), "green") || strings.Contains(jsonOf(r.env), "nop") {
		t.Fatalf("target details leaked: %v", r.env)
	}
	h.core.Unpair(c.fp, false)
	if r := c.do(t, "GET", "/targets", nil); r.status != 403 {
		t.Fatalf("unpair did not apply on an open connection: %+v", r)
	}
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOperationsOverTheWire(t *testing.T) {
	h := start(t, true)
	a, b := h.newClient(), h.newClient()
	h.core.PairAgent(a.fp, "alpha", []string{"dev"}, "dev")
	h.core.PairAgent(b.fp, "beta", []string{"dev"}, "dev")
	r := a.do(t, "POST", "/operations", []byte(`{"why":"count","sql":"SELECT 1","timeout":5}`), "Idempotency-Key", "k")
	if r.status != 201 || r.env["type"] != "queued" || r.env["reason"] != "awaiting_decision" {
		t.Fatalf("%+v", r)
	}
	tok := r.env["token"].(string)
	if r := a.do(t, "POST", "/operations", []byte(`{"why":"count","sql":"SELECT 1","timeout":5}`), "Idempotency-Key", "k"); r.status != 200 || r.env["token"] != tok {
		t.Fatalf("%+v", r)
	}
	if r := a.do(t, "GET", "/operations/"+tok, nil); r.status != 200 || r.env["type"] != "queued" {
		t.Fatalf("%+v", r)
	}
	if r := b.do(t, "GET", "/operations/"+tok, nil); r.status != 404 {
		t.Fatalf("other agent saw it: %+v", r)
	}
	if r := b.do(t, "DELETE", "/operations/"+tok, nil); r.status != 404 {
		t.Fatalf("other agent withdrew it: %+v", r)
	}
	if r := a.do(t, "DELETE", "/operations/"+tok, nil); r.status != 200 || r.env["type"] != "rejected" || errCode(r) != "withdrawn" {
		t.Fatalf("%+v", r)
	}
	if r := a.do(t, "POST", "/operations", []byte(`{"why":"w","sql":"`+strings.Repeat("x", 300<<10)+`"}`)); r.status != 413 || errCode(r) != "too_large" {
		t.Fatalf("%+v", r.status)
	}
	if r := a.do(t, "POST", "/operations", []byte(`{"why":"w","sql":"SELECT 1","timout":5}`)); r.status != 400 || !strings.Contains(jsonOf(r.env), "timout") {
		t.Fatalf("%+v", r)
	}
	if r := a.do(t, "GET", "/nope", nil); r.status != 404 || r.env["type"] != "error" {
		t.Fatalf("%+v", r)
	}
	req, _ := http.NewRequest("HEAD", a.base+"/operations/"+tok, nil)
	if resp, err := a.http.Do(req); err != nil || resp.StatusCode != 405 {
		t.Fatalf("HEAD: %v %v", resp, err)
	}
}

func TestHandshakeRules(t *testing.T) {
	h := start(t, false)
	c := h.newClient()
	if _, err := c.http.Get(c.base + "/targets"); err == nil {
		t.Fatal("unknown key accepted with pairing closed")
	}
	h.core.PairAgent(c.fp, "known", []string{"dev"}, "")
	c2 := &client{fp: c.fp, base: c.base, http: &http.Client{Transport: &http.Transport{TLSClientConfig: c.http.Transport.(*http.Transport).TLSClientConfig}}}
	if r := c2.do(t, "GET", "/targets", nil); r.status != 200 {
		t.Fatalf("%+v", r)
	}
	noCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if resp, err := noCert.Get(c.base + "/targets"); err == nil {
		resp.Body.Close()
		t.Fatal("no client certificate accepted")
	}
}

func TestBlockedIsRefusedBeforeTheBody(t *testing.T) {
	h := start(t, true)
	c := h.newClient()
	h.core.Dismiss(c.fp)
	for _, path := range []string{"/pair", "/operations", "/nope"} {
		if r := c.do(t, "POST", path, []byte(strings.Repeat("x", 300<<10))); r.status != 403 || errCode(r) != "blocked" {
			t.Fatalf("%s: %+v", path, r)
		}
	}
}
