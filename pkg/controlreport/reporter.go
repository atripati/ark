// Package controlreport publishes one agent session's observations, ARK verdicts and task
// lifecycle to the ARK control plane (`ark serve`).
//
// It exists as its own package, with only standard-library dependencies, so that the SDK bridge
// can report without linking the control-plane server or its database driver.
//
// The contract with the supervision kernel is one-way and strict:
//
//   - Reporting never decides anything. No verdict, authorization or execution depends on it.
//   - Reporting never blocks. Every call here only enqueues; a single background worker talks to
//     the network. A slow, unreachable or misbehaving control plane costs a dropped report, never a
//     delayed or changed verdict.
//   - Loss is counted, not hidden. Everything that could not be delivered is tallied in Stats and
//     returned to the caller, so "the fleet view is missing this run" is a visible fact.
//
// Records are published in the order they were enqueued, and every record carries a stable id, so
// a retry after a timeout is a no-op on the server rather than a duplicate.
package controlreport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// EnvAddr turns reporting on: the control plane's host:port.
	EnvAddr = "ARK_CONTROL_ADDR"
	// EnvToken is the shared control token. Without it only untrusted observations can be sent;
	// verdicts and the task lifecycle are refused by the server.
	EnvToken = "ARK_CONTROL_TOKEN"

	defaultQueue       = 1024
	defaultCallTimeout = 2 * time.Second
	defaultHeartbeat   = 10 * time.Second
	// After a failed call the worker drops (and counts) further records until this much time has
	// passed, instead of spending a full timeout on each one while the server is down.
	defaultBackoff = time.Second
)

// Event is an untrusted observation of what the agent did. Kind is one of the control plane's
// event kinds (for example "tool_call_observed" or "model_call_observed").
type Event struct {
	EventID        string
	Kind           string
	Tool           string
	TransactionID  string
	Sequence       int64
	ReportedAtUnix int64
	Fields         map[string]string
}

// Decision is an ARK verdict together with the execution outcome the integration reported for it.
type Decision struct {
	DecisionID       string
	Verdict          string
	AgentID          string // the agent that proposed the action, when it differs from the session's
	Tool             string
	Constraint       string
	Scope            string
	TransactionID    string
	ProposedFP       string
	EvidenceFP       string
	EvidenceProvider string
	EvidenceTrust    string
	Executed         bool
	AuthState        string
	Reason           string
	CostUSD          float64
	LatencyMs        float64
	Retry            int
	ReportedAtUnix   int64
}

// Config describes one reporting session. Addr empty means reporting is off.
type Config struct {
	Addr        string
	Token       string
	Source      string            // who is reporting, e.g. "ark-bridge"
	Labels      map[string]string // session labels (run id, sdk, ...)
	AgentID     string            // stable agent identity
	AgentName   string            // human-readable agent name
	TaskID      string            // globally unique id of the task this session performs
	Description string            // what the agent is trying to do

	// Tunables; zero values select the defaults. Exposed for tests.
	QueueSize   int
	CallTimeout time.Duration
	Heartbeat   time.Duration
	Backoff     time.Duration
	HTTPClient  *http.Client
}

// Stats is the delivery account for one session.
type Stats struct {
	Enabled bool   `json:"enabled"`
	Addr    string `json:"addr,omitempty"`
	// Sent counts records the control plane accepted (including ones it already had).
	Sent int `json:"sent"`
	// Dropped counts records that were not delivered: the queue was full, the server was
	// unreachable or refused them, or the session ended before they could be sent.
	Dropped int `json:"dropped"`
	// Complete is true only when every record was delivered.
	Complete bool `json:"complete"`
	// Error is the most recent delivery problem, empty when there was none.
	Error string `json:"error,omitempty"`
}

// Reporter publishes one session. A nil *Reporter is valid and does nothing, so callers never
// need to guard a call.
type Reporter struct {
	cfg    Config
	base   string
	client *http.Client

	queue chan op
	done  chan struct{} // closed when the worker has exited
	stop  chan struct{} // closed to tell the worker to stop waiting for more work

	mu      sync.Mutex
	stats   Stats
	closed  bool
	final   bool // Close has returned its account; late worker results no longer change it
	pending int  // enqueued but not yet settled (sent or dropped)
	idle    *sync.Cond
}

type op struct {
	path  string
	body  any
	auth  bool // requires the control token
	label string
}

// FromEnv builds a reporter from ARK_CONTROL_ADDR / ARK_CONTROL_TOKEN. It returns nil when no
// address is configured, which is the default: reporting is strictly opt-in.
func FromEnv(cfg Config) *Reporter {
	cfg.Addr = strings.TrimSpace(os.Getenv(EnvAddr))
	cfg.Token = strings.TrimSpace(os.Getenv(EnvToken))
	return New(cfg)
}

// New starts a reporter for one session, or returns nil if cfg.Addr is empty or not a usable
// host:port. It does not contact the network; registration happens on the background worker.
func New(cfg Config) *Reporter {
	if cfg.Addr == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(cfg.Addr); err != nil {
		// A malformed address must not take the session down. Reporting is simply off, and says so.
		r := &Reporter{cfg: cfg, done: make(chan struct{})}
		r.idle = sync.NewCond(&r.mu)
		r.stats = Stats{Enabled: false, Addr: cfg.Addr, Error: "invalid " + EnvAddr + ": " + err.Error()}
		r.closed = true
		close(r.done)
		return r
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueue
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = defaultCallTimeout
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = defaultHeartbeat
	}
	if cfg.Backoff <= 0 {
		cfg.Backoff = defaultBackoff
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.CallTimeout}
	}
	r := &Reporter{
		cfg: cfg, base: "http://" + cfg.Addr, client: client,
		queue: make(chan op, cfg.QueueSize),
		done:  make(chan struct{}), stop: make(chan struct{}),
		stats: Stats{Enabled: true, Addr: cfg.Addr},
	}
	r.idle = sync.NewCond(&r.mu)
	if cfg.Token == "" {
		r.stats.Error = EnvToken + " is not set: ARK verdicts and task outcomes cannot be published, only observations"
	}
	go r.run()
	return r
}

// ---- enqueue side (called on the supervision path; must never block) ----

// StartTask announces the task this session performs. Call it once, before any decision.
func (r *Reporter) StartTask() {
	if r == nil {
		return
	}
	r.enqueue(op{label: "task start", auth: true, path: "/tasks", body: map[string]any{
		"task_id": r.cfg.TaskID, "agent_id": r.cfg.AgentID, "display_name": r.cfg.AgentName,
		"description": r.cfg.Description, "reported_at_unix": time.Now().Unix(),
	}})
}

// Event publishes one untrusted observation.
func (r *Reporter) Event(e Event) {
	if r == nil {
		return
	}
	r.enqueue(op{label: "event " + e.EventID, path: "/events", body: map[string]any{
		"events": []map[string]any{{
			"event_id": e.EventID, "kind": e.Kind, "agent_id": r.cfg.AgentID,
			"display_name": r.cfg.AgentName, "task_id": r.cfg.TaskID, "tool": e.Tool,
			"transaction_id": e.TransactionID, "reported_sequence": e.Sequence,
			"reported_at_unix": e.ReportedAtUnix, "fields": e.Fields,
		}},
	}})
}

// Decision publishes one ARK verdict. Publish a decision once, when its outcome is known: the
// control plane is append-only and refuses a second, different record under the same id.
func (r *Reporter) Decision(d Decision) {
	if r == nil {
		return
	}
	agentID, name := r.cfg.AgentID, r.cfg.AgentName
	if d.AgentID != "" && d.AgentID != agentID {
		agentID, name = d.AgentID, "" // another agent's proposal: do not lend it this session's name
	}
	r.enqueue(op{label: "decision " + d.DecisionID, auth: true, path: "/decisions", body: map[string]any{
		"decisions": []map[string]any{{
			"decision_id": d.DecisionID, "verdict": d.Verdict, "agent_id": agentID,
			"display_name": name, "task_id": r.cfg.TaskID, "tool": d.Tool,
			"constraint": d.Constraint, "scope": d.Scope, "transaction_id": d.TransactionID,
			"proposed_fingerprint": d.ProposedFP, "evidence_fingerprint": d.EvidenceFP,
			"evidence_provider": d.EvidenceProvider, "evidence_trust": d.EvidenceTrust,
			"executed": d.Executed, "auth_state": d.AuthState, "reason": d.Reason,
			"cost_usd": d.CostUSD, "latency_ms": d.LatencyMs, "retry": d.Retry,
			"reported_at_unix": d.ReportedAtUnix,
		}},
	}})
}

// CompleteTask finalizes the task. outcome is "completed", "failed" or "abandoned". extraCostUSD
// is spend not already attached to a published decision. verified must be true only when
// something other than the agent confirmed the result.
func (r *Reporter) CompleteTask(outcome string, verified bool, extraCostUSD float64) {
	if r == nil {
		return
	}
	r.enqueue(op{label: "task complete", auth: true,
		path: "/tasks/" + url.PathEscape(r.cfg.TaskID) + "/complete",
		body: map[string]any{"outcome": outcome, "verified": verified, "cost_usd": extraCostUSD,
			"at_unix": time.Now().Unix()}})
}

func (r *Reporter) enqueue(o op) {
	r.mu.Lock()
	if r.closed {
		if r.stats.Enabled {
			r.stats.Dropped++
		}
		r.mu.Unlock()
		return
	}
	if o.auth && r.cfg.Token == "" {
		// The server would answer 401; do not spend a round trip to learn it. Counted as dropped so
		// the run reports that its verdicts are missing from the fleet view.
		r.stats.Dropped++
		r.mu.Unlock()
		return
	}
	r.pending++
	r.mu.Unlock()

	select {
	case r.queue <- o:
	default: // full: drop rather than stall the caller
		r.settle(false, "report queue full; "+o.label+" dropped")
	}
}

// settle records the fate of one enqueued record.
func (r *Reporter) settle(sent bool, problem string) {
	r.mu.Lock()
	if r.final {
		r.mu.Unlock()
		return
	}
	if sent {
		r.stats.Sent++
	} else {
		r.stats.Dropped++
	}
	if problem != "" {
		r.stats.Error = problem
	}
	r.pending--
	if r.pending == 0 {
		r.idle.Broadcast()
	}
	r.mu.Unlock()
}

// Close ends the session: it waits up to wait for queued records to be delivered, tells the
// control plane the session has ended, stops the worker and returns the delivery account. It is
// safe to call more than once and on a nil reporter. Anything still undelivered when the wait
// expires is counted as dropped.
func (r *Reporter) Close(wait time.Duration) Stats {
	if r == nil {
		return Stats{}
	}
	r.mu.Lock()
	if r.closed {
		s := r.stats
		r.mu.Unlock()
		return s
	}
	r.closed = true // no new records from here on
	r.mu.Unlock()

	// Wait for the queue to drain, bounded.
	drained := make(chan struct{})
	go func() {
		r.mu.Lock()
		for r.pending > 0 {
			r.idle.Wait()
		}
		r.mu.Unlock()
		close(drained)
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-drained:
	case <-timer.C:
	}

	close(r.stop)
	select {
	case <-r.done:
	case <-time.After(r.cfg.CallTimeout + 500*time.Millisecond):
		// The worker is stuck in a call that will time out on its own; do not wait for it.
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending > 0 { // never delivered
		r.stats.Dropped += r.pending
		r.pending = 0
		if r.stats.Error == "" {
			r.stats.Error = "session ended before all records could be delivered"
		}
		r.idle.Broadcast()
	}
	r.final = true
	r.stats.Complete = r.stats.Enabled && r.stats.Dropped == 0
	return r.stats
}

// ---- worker side ----

func (r *Reporter) run() {
	defer close(r.done)
	defer func() {
		// A bug in reporting must never take the bridge — and with it a supervised session — down.
		if p := recover(); p != nil {
			r.mu.Lock()
			r.stats.Error = fmt.Sprintf("reporter stopped after an internal error: %v", p)
			r.mu.Unlock()
		}
	}()

	var sessionID string
	var retryAt time.Time
	hb := time.NewTicker(r.cfg.Heartbeat)
	defer hb.Stop()

	// ensureSession registers lazily and again after a failure, so a control plane that starts
	// after the agent does is picked up without restarting the agent.
	ensureSession := func() bool {
		if sessionID != "" {
			return true
		}
		if time.Now().Before(retryAt) {
			return false
		}
		var out struct {
			SessionID string `json:"session_id"`
		}
		err := r.post("/v1/sessions", map[string]any{"source": r.cfg.Source, "labels": r.cfg.Labels}, false, &out)
		if err != nil || out.SessionID == "" {
			retryAt = time.Now().Add(r.cfg.Backoff)
			if err == nil {
				err = errors.New("control plane returned no session id")
			}
			r.note("cannot register with the control plane: " + err.Error())
			return false
		}
		sessionID = out.SessionID
		return true
	}

	deliver := func(o op) {
		if !ensureSession() {
			r.settle(false, "")
			return
		}
		err := r.post("/v1/sessions/"+sessionID+o.path, o.body, o.auth, nil)
		if err == nil {
			r.settle(true, "")
			return
		}
		var se *statusError
		switch {
		case !errors.As(err, &se):
			// Network failure: back off, and register again once the server is reachable.
			retryAt = time.Now().Add(r.cfg.Backoff)
			sessionID = ""
		case se.code == http.StatusNotFound,
			se.code == http.StatusConflict && strings.Contains(se.msg, "session already ended"):
			// The server no longer has this session open (it restarted without durable storage, or
			// expired the session). Register a fresh one for the records that follow.
			sessionID = ""
		}
		r.settle(false, o.label+": "+err.Error())
	}

	for {
		select {
		case o := <-r.queue:
			deliver(o)
		case <-hb.C:
			if sessionID != "" {
				_ = r.post("/v1/sessions/"+sessionID+"/heartbeat", map[string]any{}, false, nil)
			}
		case <-r.stop:
			// Deliver whatever is already queued without waiting for more, then end the session.
			for {
				select {
				case o := <-r.queue:
					deliver(o)
					continue
				default:
				}
				break
			}
			if sessionID != "" {
				_ = r.post("/v1/sessions/"+sessionID+"/end", map[string]any{}, false, nil)
			}
			return
		}
	}
}

func (r *Reporter) note(problem string) {
	r.mu.Lock()
	r.stats.Error = problem
	r.mu.Unlock()
}

// statusError is a response the server sent on purpose (as opposed to a network failure).
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("control plane answered %d: %s", e.code, e.msg)
}

func (r *Reporter) post(path string, body any, auth bool, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.CallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if auth && r.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		return &statusError{code: resp.StatusCode, msg: e.Error}
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}
