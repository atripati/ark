// Package controlplane is ARK's local, loopback-only live control plane.
//
// It provides runtime OBSERVABILITY only: external agent integrations register live sessions and
// publish REPORTED observations, and an operator queries live status from another process. It does
// NOT perform supervision or authorization — that path lives entirely in ARK's kernel
// (pkg/supervise, pkg/authz), stays fail-closed, and is unaffected by this server. Loss of this
// observability server must never change an already-produced ARK verdict.
package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	// DefaultAddr is the loopback-only address the supervisor listens on.
	DefaultAddr = "127.0.0.1:7420"
	// DefaultSessionTTL is how long a session may go without a heartbeat/event before the janitor
	// marks it inactive.
	DefaultSessionTTL = 30 * time.Second
	// DefaultMaxBody caps an ingestion request body (defense against unbounded input).
	DefaultMaxBody = 1 << 20 // 1 MiB
)

// Status is the payload of GET /v1/status. `events` are REPORTED observations; `decisions` and the
// verdict counters are DERIVED ARK facts — the two provenance classes are reported separately.
type Status struct {
	Running           bool    `json:"running"`
	Version           string  `json:"version"`
	PID               int     `json:"pid"`
	StartedAtUnix     int64   `json:"started_at_unix"`
	UptimeSeconds     int64   `json:"uptime_seconds"`
	ActiveSessions    int     `json:"active_sessions"`
	Agents            int     `json:"agents"`
	Events            uint64  `json:"events"`
	Decisions         uint64  `json:"decisions"`
	Allow             uint64  `json:"allow"`
	Reject            uint64  `json:"reject"`
	RequireEvidence   uint64  `json:"require_evidence"`
	RecoveryExhausted uint64  `json:"recovery_exhausted"`
	Blocked           uint64  `json:"blocked"`
	Executed          uint64  `json:"executed"`
	TasksTotal        uint64  `json:"tasks_total"`
	TasksCompleted    uint64  `json:"tasks_completed"`
	Recoveries        uint64  `json:"recoveries"`
	CostUSD           float64 `json:"cost_usd"`
}

// Server is the live control-plane HTTP server. It owns a Registry (observability state) and a
// background janitor that expires abandoned sessions. It performs no supervision.
type Server struct {
	version      string
	startedAt    time.Time
	reg          Registry
	ttl          time.Duration
	maxBody      int64
	controlToken string           // bearer token gating the DERIVED decisions path (the trust boundary)
	now          func() time.Time // clock for uptime; overridable in tests
}

// NewServer builds a server backed by the in-memory registry. It generates a random control token;
// override it with WithControlToken (the CLI reads ARK_CONTROL_TOKEN). The token is what separates a
// trusted integration (which may submit DERIVED verdicts) from an untrusted agent (which may only
// submit REPORTED observations).
func NewServer(version string) *Server {
	return &Server{
		version:      version,
		startedAt:    time.Now(),
		reg:          NewMemRegistry(),
		ttl:          DefaultSessionTTL,
		maxBody:      DefaultMaxBody,
		controlToken: newControlToken(),
		now:          time.Now,
	}
}

// newControlToken returns a random bearer token (128 bits).
func newControlToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "ark-" + hex.EncodeToString([]byte(time.Now().UTC().Format("150405.000000000")))
	}
	return "ark-" + hex.EncodeToString(b[:])
}

// WithControlToken sets the bearer token for the DERIVED decisions path (empty value is ignored so
// a freshly generated token is kept). Returns the server for chaining.
func (s *Server) WithControlToken(tok string) *Server {
	if tok != "" {
		s.controlToken = tok
	}
	return s
}

// ControlToken returns the server's decisions-path bearer token (so the CLI can print it on serve).
func (s *Server) ControlToken() string { return s.controlToken }

// WithRegistry replaces the backing registry (e.g. a durable SQLiteRegistry) before serving.
func (s *Server) WithRegistry(reg Registry) *Server {
	if reg != nil {
		s.reg = reg
	}
	return s
}

// WithSessionTTL overrides the session TTL (used by the CLI/env and tests). Returns the server for
// chaining.
func (s *Server) WithSessionTTL(ttl time.Duration) *Server {
	if ttl > 0 {
		s.ttl = ttl
	}
	return s
}

// ErrNotLoopback is returned when the server is asked to listen on a non-loopback address.
var ErrNotLoopback = errors.New("controlplane: refusing to listen on a non-loopback address")

// ValidateLoopbackAddr reports whether addr (host:port) binds only the local machine. The control
// plane's read endpoints and its REPORTED-event ingest are unauthenticated by design, which is
// acceptable only on loopback. Until those paths carry authentication, any other bind address —
// including an empty host, which means "every interface" — is refused rather than quietly exposing
// fleet data and an open ingest endpoint to the network.
func ValidateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("controlplane: invalid listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%w: %q (use 127.0.0.1:<port>)", ErrNotLoopback, addr)
}

// Serve starts the session janitor and blocks serving HTTP on addr. addr must be a loopback
// address; see ValidateLoopbackAddr.
func (s *Server) Serve(addr string) error {
	if err := ValidateLoopbackAddr(addr); err != nil {
		return err
	}
	stop := s.startJanitor()
	defer close(stop)

	server := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return server.ListenAndServe()
}

// startJanitor periodically marks sessions with no recent heartbeat inactive. Returns a channel
// that stops the janitor when closed.
func (s *Server) startJanitor() chan struct{} {
	stop := make(chan struct{})
	interval := s.ttl / 3
	if interval <= 0 {
		interval = time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.reg.Expire(s.ttl)
			}
		}
	}()
	return stop
}

// status builds the live status from the registry snapshot.
func (s *Server) status() Status {
	snap := s.reg.Snapshot()
	return Status{
		Running:           true,
		Version:           s.version,
		PID:               os.Getpid(),
		StartedAtUnix:     s.startedAt.Unix(),
		UptimeSeconds:     int64(s.now().Sub(s.startedAt).Seconds()),
		ActiveSessions:    snap.ActiveSessions,
		Agents:            snap.Agents,
		Events:            snap.Events,
		Decisions:         snap.Decisions,
		Allow:             snap.Allow,
		Reject:            snap.Reject,
		RequireEvidence:   snap.RequireEvidence,
		RecoveryExhausted: snap.RecoveryExhausted,
		Blocked:           snap.Blocked,
		Executed:          snap.Executed,
		TasksTotal:        snap.TasksTotal,
		TasksCompleted:    snap.TasksCompleted,
		Recoveries:        snap.Recoveries,
		CostUSD:           snap.CostUSD,
	}
}

// FetchAgents queries the fleet's per-agent summaries from a running supervisor.
func FetchAgents(ctx context.Context, addr string) ([]AgentSummary, error) {
	var out []AgentSummary
	if err := fetchJSON(ctx, "http://"+addr+"/v1/agents", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// FetchAgent queries one agent's detail (ref = agent id or display name).
func FetchAgent(ctx context.Context, addr, ref string) (AgentDetail, bool, error) {
	var out AgentDetail
	err := fetchJSON(ctx, "http://"+addr+"/v1/agents/"+url.PathEscape(ref), &out)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return AgentDetail{}, false, nil
		}
		return AgentDetail{}, false, err
	}
	return out, true, nil
}

var errNotFound = errors.New("not found")

func fetchJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ARK supervisor unavailable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ARK supervisor returned %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// FetchStatus queries a running supervisor's status over the loopback endpoint. Used by
// `ark status`; a supervisor that is not running yields a clear "unavailable" error (this only
// fails the query — it never affects any ARK verdict).
func FetchStatus(ctx context.Context, addr string) (Status, error) {
	var status Status

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/status", nil)
	if err != nil {
		return status, err
	}

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return status, fmt.Errorf("ARK supervisor unavailable at %s: %w", addr, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return status, fmt.Errorf("ARK supervisor returned %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return status, fmt.Errorf("decode ARK status: %w", err)
	}
	return status, nil
}
