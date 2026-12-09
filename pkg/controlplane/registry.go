package controlplane

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
)

// This file holds the OBSERVABILITY + reliability state of the live control plane. It is deliberately
// separate from ARK's supervision/authorization kernel (pkg/supervise, pkg/authz): nothing here
// decides ALLOW/REJECT or consumes an authorization.
//
// Three provenance/trust classes, never conflated:
//   - REPORTED observations (events): submitted by UNTRUSTED agents. Never carry a verdict.
//   - DERIVED decisions: ARK kernel verdicts, submitted ONLY over the token-gated path.
//   - TASK lifecycle: the reliability unit (start + verified completion), also token-gated, because
//     "did the agent complete its assigned task" is the measurement we must not let an agent forge.
//
// And three ORTHOGONAL states per the design contract — authorization != execution != completion:
//   - authorization  = a decision's Verdict (DERIVED)
//   - execution      = a decision's Executed flag (did the side effect actually run)
//   - completion     = a Task's Outcome (did the assigned task finish), separately Verified
// A blocked action is NOT a failed task; a rejection then a corrected ALLOW that completes is a
// reliability *improvement*, measured explicitly as a recovery.

type Provenance string

const (
	ProvenanceReported Provenance = "REPORTED"
	ProvenanceDerived  Provenance = "DERIVED"
)

type EventKind string

const (
	KindAgentObserved    EventKind = "agent_observed"
	KindHandoffObserved  EventKind = "handoff_observed"
	KindToolCallObserved EventKind = "tool_call_observed"
	KindProposalObserved EventKind = "proposal_observed"
	// KindModelCallObserved is a model invocation the runtime reported (model, tokens and cost
	// travel in Fields). It lets a run's non-tool steps appear in the agent's history.
	KindModelCallObserved EventKind = "model_call_observed"
)

func validKind(k EventKind) bool {
	switch k {
	case KindAgentObserved, KindHandoffObserved, KindToolCallObserved, KindProposalObserved, KindModelCallObserved:
		return true
	}
	return false
}

type Verdict string

const (
	VerdictAllow             Verdict = "ALLOW"
	VerdictReject            Verdict = "REJECT"
	VerdictRequireEvidence   Verdict = "REQUIRE_EVIDENCE"
	VerdictRecoveryExhausted Verdict = "RECOVERY_EXHAUSTED"
)

func validVerdict(v Verdict) bool {
	switch v {
	case VerdictAllow, VerdictReject, VerdictRequireEvidence, VerdictRecoveryExhausted:
		return true
	}
	return false
}

// TaskOutcome is the completion state of an assigned task (distinct from any verdict or execution).
type TaskOutcome string

const (
	TaskInProgress TaskOutcome = "in_progress"
	TaskCompleted  TaskOutcome = "completed"
	TaskFailed     TaskOutcome = "failed"
	TaskAbandoned  TaskOutcome = "abandoned"
)

func validOutcome(o TaskOutcome) bool {
	switch o {
	case TaskCompleted, TaskFailed, TaskAbandoned:
		return true
	}
	return false
}

var (
	ErrSessionNotFound   = errors.New("controlplane: session not found")
	ErrSessionEnded      = errors.New("controlplane: session already ended")
	ErrInvalidKind       = errors.New("controlplane: invalid event kind")
	ErrMissingEventID    = errors.New("controlplane: event id required")
	ErrMissingDecisionID = errors.New("controlplane: decision id required")
	ErrInvalidVerdict    = errors.New("controlplane: invalid verdict")
	ErrMissingTaskID     = errors.New("controlplane: task id required")
	ErrTaskNotFound      = errors.New("controlplane: task not found")
	ErrInvalidOutcome    = errors.New("controlplane: invalid task outcome")
)

// ReportedEvent is an UNTRUSTED observation. It carries an agent identity and an optional task link,
// but never a verdict/authorization/execution-verified field.
type ReportedEvent struct {
	EventID          string
	Kind             EventKind
	AgentID          string // stable agent id (preferred); falls back to a name-derived id if empty
	DisplayName      string // human label
	TaskID           string // optional link to the task this observation belongs to
	Tool             string
	TransactionID    string
	ReportedSequence int64
	ReportedAtUnix   int64
	Fields           map[string]string
}

type StoredEvent struct {
	SessionID        string
	EventID          string
	Kind             EventKind
	AgentID          string
	DisplayName      string
	TaskID           string
	Tool             string
	TransactionID    string
	ReportedSequence int64
	IngestSequence   uint64
	ReportedAtUnix   int64
	IngestedAtUnix   int64
	Provenance       Provenance
	Fields           map[string]string
}

// DecisionEvent is an ARK-DERIVED verdict (token-gated path). Executed is the REPORTED execution
// result the integration attaches — authorization (Verdict) and execution (Executed) stay distinct.
type DecisionEvent struct {
	DecisionID       string
	Verdict          Verdict
	AgentID          string
	DisplayName      string
	TaskID           string // link to the task, so recovery can be measured per task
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
	LatencyMs        float64 // ARK gate latency for this decision
	Retry            int
	ReportedAtUnix   int64
}

type StoredDecision struct {
	SessionID        string
	DecisionID       string
	Verdict          Verdict
	AgentID          string
	DisplayName      string
	TaskID           string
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
	IngestSequence   uint64
	ReportedAtUnix   int64
	IngestedAtUnix   int64
	Provenance       Provenance
}

// TaskStart begins a measured task for an agent (token-gated).
type TaskStart struct {
	TaskID      string
	AgentID     string
	DisplayName string
	Description string // what the agent is trying to do
	ReportedAt  int64
}

// TaskComplete finalizes a task (token-gated). Verified distinguishes an independently-checked
// completion (e.g. the sandbox confirmed final state) from a mere claim.
type TaskComplete struct {
	TaskID   string
	Outcome  TaskOutcome // completed / failed / abandoned
	Verified bool
	CostUSD  float64 // optional extra task cost not captured on decisions
	At       int64
}

type Session struct {
	ID            string
	Source        string
	Labels        map[string]string
	StartedAtUnix int64
	LastSeenUnix  int64
	EndedAtUnix   int64
	Active        bool
	EventCount    int
	DecisionCount int
}

// StatusSnapshot is the fleet-level rollup for GET /v1/status.
type StatusSnapshot struct {
	ActiveSessions    int
	Agents            int
	Events            uint64
	Decisions         uint64
	Allow             uint64
	Reject            uint64
	RequireEvidence   uint64
	RecoveryExhausted uint64
	Blocked           uint64
	Executed          uint64
	TasksTotal        uint64
	TasksCompleted    uint64
	Recoveries        uint64 // tasks that recovered after a rejection and completed
	CostUSD           float64
}

// Registry is the state seam. In-memory now; a durable/remote implementation can replace it later.
type Registry interface {
	RegisterSession(source string, labels map[string]string) (Session, error)
	Heartbeat(id string) error
	EndSession(id string) error
	Ingest(id string, ev ReportedEvent) (StoredEvent, bool, error)
	IngestDecision(id string, d DecisionEvent) (StoredDecision, bool, error)
	StartTask(sessionID string, t TaskStart) error
	CompleteTask(sessionID string, c TaskComplete) error
	Snapshot() StatusSnapshot
	Agents() []AgentSummary
	Agent(ref string) (AgentDetail, bool)
	Expire(ttl time.Duration) int
}

// ---- strict idempotency (shared by every Registry implementation) ----
//
// An id may be re-sent (a client retrying after a timeout): the identical payload is a no-op. The
// same id carrying a DIFFERENT payload is never merged or silently dropped — it is ErrConflict, so
// two writers disagreeing about a fact is loud. The hash covers every semantic field the ingest API
// accepts. Transport metadata a client may legitimately regenerate on retry (reported timestamps
// and the reported sequence) is excluded.

// ErrConflict is returned when a record id is reused with a different payload.
var ErrConflict = errors.New("controlplane: id reused with a conflicting payload")

func payloadHash(v any) string {
	b, _ := json.Marshal(v) // maps marshal with sorted keys, so the encoding is deterministic
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func eventPayloadHash(agentID string, ev ReportedEvent) string {
	fields := ev.Fields
	if len(fields) == 0 {
		fields = nil // an absent map and an empty one are the same payload
	}
	return payloadHash([]any{ev.Kind, agentID, ev.DisplayName, ev.TaskID, ev.Tool, ev.TransactionID, fields})
}

func decisionPayloadHash(agentID string, d DecisionEvent) string {
	return payloadHash([]any{d.Verdict, agentID, d.DisplayName, d.TaskID, d.Tool, d.Constraint, d.Scope,
		d.TransactionID, d.ProposedFP, d.EvidenceFP, d.EvidenceProvider, d.EvidenceTrust, d.Executed,
		d.AuthState, d.Reason, d.CostUSD, d.LatencyMs, d.Retry})
}

func taskPayloadHash(agentID string, ts TaskStart) string {
	return payloadHash([]any{agentID, ts.DisplayName, ts.Description})
}

// ---- in-memory implementation ----

type MemRegistry struct {
	mu        sync.RWMutex
	sessions  map[string]*sessionState
	agents    map[string]*agentState // keyed by stable agent id
	tasks     map[string]*taskState  // keyed by task id
	ingestSeq uint64
	now       func() time.Time
	idgen     func() string

	// fleet aggregates
	events, decisions                      uint64
	allow, reject, reqEv, recExh           uint64
	blocked, executed                      uint64
	tasksTotal, tasksCompleted, recoveries uint64
	costUSD                                float64
}

type sessionState struct {
	s       Session
	seen    map[string]string // event id -> payload hash
	seenDec map[string]string // decision id -> payload hash
}

type agentState struct {
	id          string
	displayName string
	firstSeen   int64
	lastSeen    int64

	decisions                    uint64
	allow, reject, reqEv, recExh uint64
	executed                     uint64
	costUSD                      float64
	latencySumMs                 float64
	latencyN                     uint64

	tasksTotal, tasksCompleted, tasksFailed, tasksAbandoned uint64
	recoveryEligible, recoveries                            uint64
	completedCostUSD                                        float64

	taskOrder []string // task ids in creation order (bounded view built on read)
}

type taskState struct {
	id, agentID, displayName, description string
	startedAt, endedAt                    int64
	status                                TaskOutcome
	verified                              bool
	costUSD                               float64

	payloadHash        string // identity of the task-start payload (strict idempotency)
	hadRejection       bool   // >=1 non-ALLOW decision
	allowExecutedAfter bool   // an ALLOW with Executed=true occurred after a rejection
	timeline           []TimelineEntry
}

func NewMemRegistry() *MemRegistry {
	return &MemRegistry{
		sessions: make(map[string]*sessionState),
		agents:   make(map[string]*agentState),
		tasks:    make(map[string]*taskState),
		now:      time.Now,
		idgen:    newSessionID,
	}
}

func newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "sess-" + hex.EncodeToString([]byte(time.Now().UTC().Format("150405.000000000")))
	}
	return "sess-" + hex.EncodeToString(b[:])
}

// agentKey resolves a stable agent id from (agentID, displayName): the explicit id wins; otherwise a
// name-derived id keeps the same display name mapping to the same agent. Reliable attribution does
// not depend on the display name alone.
func agentKey(agentID, displayName string) string {
	if agentID != "" {
		return agentID
	}
	if displayName != "" {
		return "name:" + displayName
	}
	return "unknown"
}

// agentFor gets or creates the agentState (caller holds the write lock).
func (r *MemRegistry) agentFor(agentID, displayName string) *agentState {
	key := agentKey(agentID, displayName)
	a := r.agents[key]
	if a == nil {
		a = &agentState{id: key, displayName: displayName, firstSeen: r.now().Unix()}
		r.agents[key] = a
	}
	if displayName != "" {
		a.displayName = displayName
	}
	a.lastSeen = r.now().Unix()
	return a
}

func (r *MemRegistry) RegisterSession(source string, labels map[string]string) (Session, error) {
	now := r.now().Unix()
	s := Session{ID: r.idgen(), Source: source, Labels: labels, StartedAtUnix: now, LastSeenUnix: now, Active: true}
	r.mu.Lock()
	r.sessions[s.ID] = &sessionState{s: s, seen: make(map[string]string), seenDec: make(map[string]string)}
	r.mu.Unlock()
	return s, nil
}

func (r *MemRegistry) Heartbeat(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[id]
	if !ok {
		return ErrSessionNotFound
	}
	if !st.s.Active {
		return ErrSessionEnded
	}
	st.s.LastSeenUnix = r.now().Unix()
	return nil
}

func (r *MemRegistry) EndSession(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[id]
	if !ok {
		return ErrSessionNotFound
	}
	if st.s.Active {
		st.s.Active = false
		st.s.EndedAtUnix = r.now().Unix()
	}
	return nil
}

func (r *MemRegistry) Ingest(id string, ev ReportedEvent) (StoredEvent, bool, error) {
	if ev.EventID == "" {
		return StoredEvent{}, false, ErrMissingEventID
	}
	if !validKind(ev.Kind) {
		return StoredEvent{}, false, ErrInvalidKind
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[id]
	if !ok {
		return StoredEvent{}, false, ErrSessionNotFound
	}
	if !st.s.Active {
		return StoredEvent{}, false, ErrSessionEnded
	}
	hash := eventPayloadHash(agentKey(ev.AgentID, ev.DisplayName), ev)
	if prev, dup := st.seen[ev.EventID]; dup {
		if prev != hash {
			return StoredEvent{}, false, ErrConflict
		}
		return StoredEvent{}, false, nil
	}
	st.seen[ev.EventID] = hash
	r.ingestSeq++
	r.events++
	now := r.now().Unix()
	st.s.LastSeenUnix = now
	st.s.EventCount++

	a := r.agentFor(ev.AgentID, ev.DisplayName)
	// a proposal/tool-call observation is part of an agent's action history; attach to its task.
	if t := r.tasks[ev.TaskID]; t != nil && t.agentID == a.id {
		t.timeline = append(t.timeline, TimelineEntry{
			Seq: r.ingestSeq, Kind: "proposal", Provenance: ProvenanceReported,
			Actor: a.displayName, Tool: ev.Tool, AtUnix: now,
			Detail: string(ev.Kind),
		})
	}

	stored := StoredEvent{
		SessionID: id, EventID: ev.EventID, Kind: ev.Kind, AgentID: a.id, DisplayName: a.displayName,
		TaskID: ev.TaskID, Tool: ev.Tool, TransactionID: ev.TransactionID, ReportedSequence: ev.ReportedSequence,
		IngestSequence: r.ingestSeq, ReportedAtUnix: ev.ReportedAtUnix, IngestedAtUnix: now,
		Provenance: ProvenanceReported, Fields: ev.Fields,
	}
	return stored, true, nil
}

func (r *MemRegistry) IngestDecision(id string, d DecisionEvent) (StoredDecision, bool, error) {
	if d.DecisionID == "" {
		return StoredDecision{}, false, ErrMissingDecisionID
	}
	if !validVerdict(d.Verdict) {
		return StoredDecision{}, false, ErrInvalidVerdict
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[id]
	if !ok {
		return StoredDecision{}, false, ErrSessionNotFound
	}
	if !st.s.Active {
		return StoredDecision{}, false, ErrSessionEnded
	}
	hash := decisionPayloadHash(agentKey(d.AgentID, d.DisplayName), d)
	if prev, dup := st.seenDec[d.DecisionID]; dup {
		if prev != hash {
			return StoredDecision{}, false, ErrConflict
		}
		return StoredDecision{}, false, nil
	}
	st.seenDec[d.DecisionID] = hash
	r.ingestSeq++
	r.decisions++
	switch d.Verdict {
	case VerdictAllow:
		r.allow++
	case VerdictReject:
		r.reject++
	case VerdictRequireEvidence:
		r.reqEv++
	case VerdictRecoveryExhausted:
		r.recExh++
	}
	if d.Verdict != VerdictAllow {
		r.blocked++
	}
	if d.Executed {
		r.executed++
	}
	r.costUSD += d.CostUSD
	now := r.now().Unix()
	st.s.LastSeenUnix = now
	st.s.DecisionCount++

	// per-agent attribution
	a := r.agentFor(d.AgentID, d.DisplayName)
	a.decisions++
	switch d.Verdict {
	case VerdictAllow:
		a.allow++
	case VerdictReject:
		a.reject++
	case VerdictRequireEvidence:
		a.reqEv++
	case VerdictRecoveryExhausted:
		a.recExh++
	}
	if d.Executed {
		a.executed++
	}
	a.costUSD += d.CostUSD
	if d.LatencyMs > 0 {
		a.latencySumMs += d.LatencyMs
		a.latencyN++
	}

	// per-task recovery bookkeeping: a blocked action is not a failed task. Track whether this task
	// had a rejection and, if so, whether a later ALLOW actually executed (the correction).
	if t := r.tasks[d.TaskID]; t != nil {
		if d.Verdict != VerdictAllow {
			t.hadRejection = true
		} else if d.Executed && t.hadRejection {
			t.allowExecutedAfter = true
		}
		t.costUSD += d.CostUSD
		t.timeline = append(t.timeline, TimelineEntry{
			Seq: r.ingestSeq, Kind: "decision", Provenance: ProvenanceDerived,
			Verdict: string(d.Verdict), Actor: a.displayName, Tool: d.Tool, Scope: d.Scope,
			Reason: d.Reason, EvidenceFP: d.EvidenceFP, Executed: d.Executed, CostUSD: d.CostUSD,
			LatencyMs: d.LatencyMs, AtUnix: now,
		})
	}

	stored := StoredDecision{
		SessionID: id, DecisionID: d.DecisionID, Verdict: d.Verdict, AgentID: a.id, DisplayName: a.displayName,
		TaskID: d.TaskID, Tool: d.Tool, Constraint: d.Constraint, Scope: d.Scope, TransactionID: d.TransactionID,
		ProposedFP: d.ProposedFP, EvidenceFP: d.EvidenceFP, EvidenceProvider: d.EvidenceProvider,
		EvidenceTrust: d.EvidenceTrust, Executed: d.Executed,
		AuthState: d.AuthState, Reason: d.Reason, CostUSD: d.CostUSD, LatencyMs: d.LatencyMs, Retry: d.Retry,
		IngestSequence: r.ingestSeq, ReportedAtUnix: d.ReportedAtUnix, IngestedAtUnix: now, Provenance: ProvenanceDerived,
	}
	return stored, true, nil
}

func (r *MemRegistry) StartTask(sessionID string, ts TaskStart) error {
	if ts.TaskID == "" {
		return ErrMissingTaskID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if !st.s.Active {
		return ErrSessionEnded
	}
	hash := taskPayloadHash(agentKey(ts.AgentID, ts.DisplayName), ts)
	if prev, exists := r.tasks[ts.TaskID]; exists {
		if prev.payloadHash != hash {
			return ErrConflict // same task id, different agent or description
		}
		return nil // idempotent start
	}
	now := r.now().Unix()
	st.s.LastSeenUnix = now
	a := r.agentFor(ts.AgentID, ts.DisplayName)
	t := &taskState{
		payloadHash: hash,
		id:          ts.TaskID, agentID: a.id, displayName: a.displayName, description: ts.Description,
		startedAt: now, status: TaskInProgress,
		timeline: []TimelineEntry{{Seq: r.ingestSeq, Kind: "task_start", Actor: a.displayName, AtUnix: now, Detail: ts.Description}},
	}
	r.tasks[ts.TaskID] = t
	a.taskOrder = append(a.taskOrder, ts.TaskID)
	a.tasksTotal++
	r.tasksTotal++
	return nil
}

func (r *MemRegistry) CompleteTask(sessionID string, c TaskComplete) error {
	if c.TaskID == "" {
		return ErrMissingTaskID
	}
	if !validOutcome(c.Outcome) {
		return ErrInvalidOutcome
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	t, ok := r.tasks[c.TaskID]
	if !ok {
		return ErrTaskNotFound
	}
	if t.status != TaskInProgress {
		return nil // idempotent: already finalized
	}
	now := r.now().Unix()
	st.s.LastSeenUnix = now
	t.status = c.Outcome
	t.verified = c.Verified
	t.endedAt = now
	t.costUSD += c.CostUSD
	// Spend reported at completion (cost not attached to any decision — typically the model calls)
	// is real spend whether or not the task succeeded, so it counts toward the agent and fleet
	// totals, not only toward the cost of completed tasks.
	r.costUSD += c.CostUSD
	a := r.agents[t.agentID]
	if a == nil { // defensive; task always has an agent
		a = r.agentFor(t.agentID, t.displayName)
	}
	a.costUSD += c.CostUSD
	// recovery eligibility and success are TASK-level, orthogonal to per-action blocks.
	if t.hadRejection {
		a.recoveryEligible++
	}
	switch c.Outcome {
	case TaskCompleted:
		a.tasksCompleted++
		a.completedCostUSD += t.costUSD
		r.tasksCompleted++
		// a successful recovery = the task had a rejection, a corrected ALLOW executed, and it completed.
		if t.hadRejection && t.allowExecutedAfter {
			a.recoveries++
			r.recoveries++
		}
	case TaskFailed:
		a.tasksFailed++
	case TaskAbandoned:
		a.tasksAbandoned++
	}
	t.timeline = append(t.timeline, TimelineEntry{
		Seq: r.ingestSeq, Kind: "task_end", Actor: a.displayName, AtUnix: now,
		Detail: string(c.Outcome), Verified: c.Verified, CostUSD: t.costUSD,
	})
	return nil
}

func (r *MemRegistry) Snapshot() StatusSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	active := 0
	for _, st := range r.sessions {
		if st.s.Active {
			active++
		}
	}
	return StatusSnapshot{
		ActiveSessions: active, Agents: len(r.agents), Events: r.events, Decisions: r.decisions,
		Allow: r.allow, Reject: r.reject, RequireEvidence: r.reqEv, RecoveryExhausted: r.recExh,
		Blocked: r.blocked, Executed: r.executed, TasksTotal: r.tasksTotal, TasksCompleted: r.tasksCompleted,
		Recoveries: r.recoveries, CostUSD: r.costUSD,
	}
}

func (r *MemRegistry) Expire(ttl time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := r.now().Add(-ttl).Unix()
	n := 0
	for _, st := range r.sessions {
		if st.s.Active && st.s.LastSeenUnix < cutoff {
			st.s.Active = false
			st.s.EndedAtUnix = r.now().Unix()
			n++
		}
	}
	return n
}

// Get returns a copy of a session (test/inspection helper; not in the Registry interface).
func (r *MemRegistry) Get(id string) (Session, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	st, ok := r.sessions[id]
	if !ok {
		return Session{}, false
	}
	return st.s, true
}

// agentActiveCutoff: an agent is "active" if seen within the default TTL (read-only heuristic).
func (r *MemRegistry) agentActive(lastSeen int64) bool {
	return r.now().Unix()-lastSeen <= int64(DefaultSessionTTL/time.Second)
}

// stable ordering helper for deterministic listings
func sortedAgentKeys(m map[string]*agentState) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// resolveAgent finds an agent by exact id, name-derived id, or case-insensitive display name.
func (r *MemRegistry) resolveAgent(ref string) *agentState {
	if a := r.agents[ref]; a != nil {
		return a
	}
	if a := r.agents["name:"+ref]; a != nil {
		return a
	}
	lower := strings.ToLower(ref)
	for _, k := range sortedAgentKeys(r.agents) {
		if strings.ToLower(r.agents[k].displayName) == lower {
			return r.agents[k]
		}
	}
	return nil
}
