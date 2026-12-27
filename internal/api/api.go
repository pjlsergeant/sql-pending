// Package api is the HTTPS listener (spec §3, §4): mTLS identity, routing
// and envelopes on the wire. Every decision is the operation core's.
package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pjlsergeant/sql-pending/internal/agents"
	"github.com/pjlsergeant/sql-pending/internal/durable"
	"github.com/pjlsergeant/sql-pending/internal/ops"
	"github.com/pjlsergeant/sql-pending/internal/request"
)

// Server is one instance's listener.
type Server struct {
	core        *ops.Core
	reg         *agents.Registry
	pairing     bool
	cert        tls.Certificate
	Fingerprint string // the server key, as curl --pinnedpubkey takes it
	http        *http.Server
	inflight    sync.WaitGroup
}

// HaveCert reports whether the instance already has its certificate.
func HaveCert(home string) bool {
	_, err := os.Stat(filepath.Join(home, "server.crt"))
	return err == nil
}

// LoadOrCreateCert reads home/server.crt and server.key, creating a
// self-signed pair on first start. Hold the instance lock unless HaveCert.
func LoadOrCreateCert(home string) (tls.Certificate, string, error) {
	crtPath, keyPath := filepath.Join(home, "server.crt"), filepath.Join(home, "server.key")
	if _, err := os.Stat(crtPath); errors.Is(err, fs.ErrNotExist) {
		if err := createCert(crtPath, keyPath); err != nil {
			return tls.Certificate{}, "", err
		}
	}
	cert, err := tls.LoadX509KeyPair(crtPath, keyPath)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return tls.Certificate{}, "", err
	}
	cert.Leaf = leaf
	return cert, agents.Fingerprint(leaf), nil
}

func createCert(crtPath, keyPath string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	host, _ := os.Hostname()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "sql-pending"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost", host},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	// The certificate goes last: once it exists, so does its key.
	if err := durable.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})); err != nil {
		return err
	}
	return durable.WriteFile(crtPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// New builds a server. errLog receives HTTP and TLS errors (never the
// terminal: it would draw over the TUI).
func New(core *ops.Core, reg *agents.Registry, cert tls.Certificate, fingerprint string, pairing bool, errLog io.Writer) *Server {
	s := &Server{core: core, reg: reg, pairing: pairing, cert: cert, Fingerprint: fingerprint}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pair", s.handle(s.pair))
	mux.HandleFunc("GET /targets", s.handle(func(fp string, r *http.Request) ops.Response { return core.Targets(fp) }))
	mux.HandleFunc("POST /operations", s.handle(s.submit))
	mux.HandleFunc("GET /operations/{token}", s.handle(func(fp string, r *http.Request) ops.Response {
		return core.Get(fp, r.PathValue("token"))
	}))
	mux.HandleFunc("DELETE /operations/{token}", s.handle(func(fp string, r *http.Request) ops.Response {
		return core.Withdraw(fp, r.PathValue("token"))
	}))
	// Also reached by a wrong method on a real path.
	mux.HandleFunc("/", s.handle(func(fp string, r *http.Request) ops.Response {
		if resp := core.Refused(fp); resp != nil {
			return *resp
		}
		return ops.Response{Status: 404, Envelope: ops.Envelope{Type: "error",
			Error:    &ops.EnvError{Code: "not_found", Message: "no such endpoint"},
			Guidance: "Endpoints: POST /pair, GET /targets, POST /operations, GET and DELETE /operations/{token}."}}
	}))
	s.http = &http.Server{
		Handler:           mux,
		TLSConfig:         s.tlsConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          log.New(errLog, "", log.LstdFlags),
	}
	return s
}

func (s *Server) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{s.cert},
		ClientAuth:   tls.RequireAnyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("a client certificate is required")
			}
			if !s.pairing && s.reg.Lookup(agents.Fingerprint(cs.PeerCertificates[0])) == nil {
				return errors.New("unknown client key and pairing is closed")
			}
			return nil
		},
	}
}

// Serve accepts connections on l until Shutdown.
func (s *Server) Serve(l net.Listener) error {
	err := s.http.ServeTLS(l, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops the listener and waits for every handler to finish, so
// none touches the store after the instance is released.
func (s *Server) Shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if s.http.Shutdown(ctx) != nil {
		s.http.Close()
	}
	s.inflight.Wait()
}

// handle wraps an endpoint: identity from the client certificate, checked
// on every request, and the envelope written with no-store.
func (s *Server) handle(fn func(fp string, r *http.Request) ops.Response) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.inflight.Add(1)
		defer s.inflight.Done()
		if r.Method == http.MethodHead {
			// ServeMux routes HEAD to GET handlers; a HEAD must never count
			// as a delivery, so it is refused outright.
			w.Header().Set("Allow", "GET, POST, DELETE")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client certificate required", http.StatusForbidden)
			return
		}
		fp := agents.Fingerprint(r.TLS.PeerCertificates[0])
		write(w, fn(fp, r))
	}
}

func write(w http.ResponseWriter, resp ops.Response) {
	body, err := json.Marshal(resp.Envelope)
	if err != nil {
		resp = ops.Response{Status: 500, Envelope: ops.Envelope{Type: "error", Error: &ops.EnvError{Code: "internal_error", Message: err.Error()}}}
		body, _ = json.Marshal(resp.Envelope)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.Status)
	w.Write(body)
}

// readBody reads at most limit bytes; more is a 413.
func readBody(r *http.Request, limit int64) ([]byte, *ops.Response) {
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		resp := ops.Response{Status: 400, Envelope: ops.Envelope{Type: "error", Error: &ops.EnvError{Code: "validation_error", Message: "could not read the request body"}, Guidance: "Send the request again."}}
		return nil, &resp
	}
	if int64(len(data)) > limit {
		resp := ops.Response{Status: 413, Envelope: ops.Envelope{Type: "error",
			Error:    &ops.EnvError{Code: "too_large", Message: fmt.Sprintf("request bodies are at most %d bytes", limit)},
			Guidance: "Nothing was queued. Make the request smaller."}}
		return nil, &resp
	}
	return data, nil
}

func (s *Server) pair(fp string, r *http.Request) ops.Response {
	if resp := s.core.Refused(fp); resp != nil && resp.Envelope.Error.Code == "blocked" {
		return *resp
	}
	body, resp := readBody(r, 4<<10)
	if resp != nil {
		return *resp
	}
	return s.core.Pair(fp, body, r.RemoteAddr)
}

func (s *Server) submit(fp string, r *http.Request) ops.Response {
	// Checked again, under the lock, when the request is created.
	if resp := s.core.Refused(fp); resp != nil {
		return *resp
	}
	body, resp := readBody(r, request.MaxBody)
	if resp != nil {
		return *resp
	}
	return s.core.Submit(fp, body, r.Header.Get("Idempotency-Key"))
}

// CappedLog is an append-only log file that stops growing at max bytes.
type CappedLog struct {
	mu      sync.Mutex
	f       *os.File
	written int64
	max     int64
}

// OpenCappedLog opens path for appending.
func OpenCappedLog(path string, max int64) (*CappedLog, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, _ := f.Stat()
	return &CappedLog{f: f, written: st.Size(), max: max}, nil
}

func (l *CappedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.written+int64(len(p)) > l.max {
		return len(p), nil
	}
	l.written += int64(len(p))
	return l.f.Write(p)
}
