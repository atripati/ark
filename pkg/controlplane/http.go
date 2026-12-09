package controlplane

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// ---- external ingestion wire schema ----
//
// These request types deliberately expose ONLY observational fields. There is no field to set a
// verdict, an authorization/consume state, an evidence-trust level, an "executed-as-ARK-verified"
// flag, an intervention, or the provenance/origin. Combined with strict decoding
// (DisallowUnknownFields), an external reporter literally cannot express ARK-derived authority:
// any such field makes the request a 400. The server stamps Provenance=REPORTED itself.

type registerRequest struct {
	Source string            `json:"source"`
	Labels map[string]string `json:"labels"`
}

type registerResponse struct {
	SessionID string `json:"session_id"`
}

type eventRequest struct {
	EventID          string            `json:"event_id"`
	Kind             string            `json:"kind"`
	AgentID          string            `json:"agent_id"`
	DisplayName      string            `json:"display_name"`
	TaskID           string            `json:"task_id"`
	Tool             string            `json:"tool"`
	TransactionID    string            `json:"transaction_id"`
	ReportedSequence int64             `json:"reported_sequence"`
	ReportedAtUnix   int64             `json:"reported_at_unix"`
	Fields           map[string]string `json:"fields"`
}

type eventsRequest struct {
	Events []eventRequest `json:"events"`
}

type eventsResponse struct {
	Accepted  int `json:"accepted"`
	Duplicate int `json:"duplicate"`
}

// ---- DERIVED decision wire schema (token-gated) ----
//
// Unlike the event schema, this one DOES carry authoritative fields (verdict, evidence binding,
// executed state) — because this endpoint is reachable only by the trusted integration that holds
// the control token. There is still NO `provenance` field: the server stamps DERIVED itself, so even
// the trusted caller cannot relabel a record's provenance. Strict decoding rejects unknown fields.

type decisionRequest struct {
	DecisionID       string  `json:"decision_id"`
	Verdict          string  `json:"verdict"`
	AgentID          string  `json:"agent_id"`
	DisplayName      string  `json:"display_name"`
	TaskID           string  `json:"task_id"`
	Tool             string  `json:"tool"`
	Constraint       string  `json:"constraint"`
	Scope            string  `json:"scope"`
	TransactionID    string  `json:"transaction_id"`
	ProposedFP       string  `json:"proposed_fingerprint"`
	EvidenceFP       string  `json:"evidence_fingerprint"`
	EvidenceProvider string  `json:"evidence_provider"`
	EvidenceTrust    string  `json:"evidence_trust"`
	Executed         bool    `json:"executed"`
	AuthState        string  `json:"auth_state"`
	Reason           string  `json:"reason"`
	CostUSD          float64 `json:"cost_usd"`
	LatencyMs        float64 `json:"latency_ms"`
	Retry            int     `json:"retry"`
	ReportedAtUnix   int64   `json:"reported_at_unix"`
}

type decisionsRequest struct {
	Decisions []decisionRequest `json:"decisions"`
}

type decisionsResponse struct {
	Accepted  int `json:"accepted"`
	Duplicate int `json:"duplicate"`
}

// ---- task lifecycle wire schema (token-gated: tasks define the reliability measurement) ----

type taskStartRequest struct {
	TaskID         string `json:"task_id"`
	AgentID        string `json:"agent_id"`
	DisplayName    string `json:"display_name"`
	Description    string `json:"description"`
	ReportedAtUnix int64  `json:"reported_at_unix"`
}

type taskCompleteRequest struct {
	Outcome  string  `json:"outcome"` // completed / failed / abandoned
	Verified bool    `json:"verified"`
	CostUSD  float64 `json:"cost_usd"`
	AtUnix   int64   `json:"at_unix"`
}

// Handler wires the loopback control-plane routes. The Go 1.22 mux enforces methods, so a matched
// path with the wrong method returns 405 automatically.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("POST /v1/sessions", s.handleRegister)
	mux.HandleFunc("POST /v1/sessions/{id}/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("POST /v1/sessions/{id}/events", s.handleEvents)
	mux.HandleFunc("POST /v1/sessions/{id}/decisions", s.handleDecisions)
	mux.HandleFunc("POST /v1/sessions/{id}/tasks", s.handleTaskStart)
	mux.HandleFunc("POST /v1/sessions/{id}/tasks/{taskID}/complete", s.handleTaskComplete)
	mux.HandleFunc("POST /v1/sessions/{id}/end", s.handleEnd)
	mux.HandleFunc("GET /v1/agents", s.handleAgents)
	mux.HandleFunc("GET /v1/agents/{ref}", s.handleAgent)
	return mux
}

// handleTaskStart begins a measured task (token-gated: tasks are the reliability unit, not something
// an untrusted agent may declare).
func (s *Server) handleTaskStart(w http.ResponseWriter, r *http.Request) {
	if !s.requireToken(w, r) {
		return
	}
	var req taskStartRequest
	if !s.decodeOK(w, r, &req) {
		return
	}
	err := s.reg.StartTask(r.PathValue("id"), TaskStart{
		TaskID: req.TaskID, AgentID: req.AgentID, DisplayName: req.DisplayName,
		Description: req.Description, ReportedAt: req.ReportedAtUnix,
	})
	switch {
	case errors.Is(err, ErrSessionNotFound):
		writeErr(w, http.StatusNotFound, "session not found")
	case errors.Is(err, ErrSessionEnded):
		writeErr(w, http.StatusConflict, "session already ended")
	case errors.Is(err, ErrMissingTaskID):
		writeErr(w, http.StatusBadRequest, "task_id is required")
	case errors.Is(err, ErrConflict):
		writeErr(w, http.StatusConflict, "task_id already used with a different agent or description")
	case err != nil:
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "started"})
	}
}

// handleTaskComplete finalizes a task with an outcome and a verified flag (token-gated).
func (s *Server) handleTaskComplete(w http.ResponseWriter, r *http.Request) {
	if !s.requireToken(w, r) {
		return
	}
	var req taskCompleteRequest
	if !s.decodeOK(w, r, &req) {
		return
	}
	err := s.reg.CompleteTask(r.PathValue("id"), TaskComplete{
		TaskID: r.PathValue("taskID"), Outcome: TaskOutcome(req.Outcome),
		Verified: req.Verified, CostUSD: req.CostUSD, At: req.AtUnix,
	})
	switch {
	case errors.Is(err, ErrSessionNotFound):
		writeErr(w, http.StatusNotFound, "session not found")
	case errors.Is(err, ErrTaskNotFound):
		writeErr(w, http.StatusNotFound, "task not found")
	case errors.Is(err, ErrInvalidOutcome):
		writeErr(w, http.StatusBadRequest, "invalid task outcome (want completed/failed/abandoned)")
	case err != nil:
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "finalized"})
	}
}

// handleAgents / handleAgent are open READ endpoints (operators querying the fleet; no side effects).
func (s *Server) handleAgents(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.reg.Agents())
}

func (s *Server) handleAgent(w http.ResponseWriter, r *http.Request) {
	d, ok := s.reg.Agent(r.PathValue("ref"))
	if !ok {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.status())
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !s.decodeOK(w, r, &req) {
		return
	}
	sess, err := s.reg.RegisterSession(req.Source, req.Labels)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "register failed")
		return
	}
	writeJSON(w, http.StatusOK, registerResponse{SessionID: sess.ID})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	switch err := s.reg.Heartbeat(r.PathValue("id")); {
	case errors.Is(err, ErrSessionNotFound):
		writeErr(w, http.StatusNotFound, "session not found")
	case errors.Is(err, ErrSessionEnded):
		writeErr(w, http.StatusConflict, "session already ended")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "heartbeat failed")
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

func (s *Server) handleEnd(w http.ResponseWriter, r *http.Request) {
	switch err := s.reg.EndSession(r.PathValue("id")); {
	case errors.Is(err, ErrSessionNotFound):
		writeErr(w, http.StatusNotFound, "session not found")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "end failed")
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "ended"})
	}
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req eventsRequest
	if !s.decodeOK(w, r, &req) {
		return
	}
	if len(req.Events) == 0 {
		writeErr(w, http.StatusBadRequest, "no events supplied")
		return
	}
	// Validate the whole batch BEFORE ingesting any event, so a single malformed event increments
	// nothing.
	for _, e := range req.Events {
		if e.EventID == "" {
			writeErr(w, http.StatusBadRequest, "event_id is required")
			return
		}
		if !validKind(EventKind(e.Kind)) {
			writeErr(w, http.StatusBadRequest, "invalid event kind: "+e.Kind)
			return
		}
	}
	accepted, duplicate := 0, 0
	for _, e := range req.Events {
		_, ok, err := s.reg.Ingest(id, ReportedEvent{
			EventID:          e.EventID,
			Kind:             EventKind(e.Kind),
			AgentID:          e.AgentID,
			DisplayName:      e.DisplayName,
			TaskID:           e.TaskID,
			Tool:             e.Tool,
			TransactionID:    e.TransactionID,
			ReportedSequence: e.ReportedSequence,
			ReportedAtUnix:   e.ReportedAtUnix,
			Fields:           e.Fields,
		})
		switch {
		case errors.Is(err, ErrSessionNotFound):
			writeErr(w, http.StatusNotFound, "session not found")
			return
		case errors.Is(err, ErrSessionEnded):
			writeErr(w, http.StatusConflict, "session already ended")
			return
		case errors.Is(err, ErrConflict):
			// Same id, different payload: refuse loudly rather than merge or drop. Records earlier in
			// this batch are already stored; re-sending the corrected batch is safe (they are no-ops).
			writeErr(w, http.StatusConflict, "id already used with a different payload")
			return
		case err != nil:
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if ok {
			accepted++
		} else {
			duplicate++
		}
	}
	writeJSON(w, http.StatusOK, eventsResponse{Accepted: accepted, Duplicate: duplicate})
}

// handleDecisions ingests ARK-DERIVED supervision verdicts. It is TOKEN-GATED: only a caller holding
// the control token (the trusted integration that runs the ARK kernel) may submit a verdict. An
// untrusted agent, which can reach /events, cannot reach here — so it can never forge a DERIVED fact.
func (s *Server) handleDecisions(w http.ResponseWriter, r *http.Request) {
	if !s.requireToken(w, r) {
		return
	}
	id := r.PathValue("id")
	var req decisionsRequest
	if !s.decodeOK(w, r, &req) {
		return
	}
	if len(req.Decisions) == 0 {
		writeErr(w, http.StatusBadRequest, "no decisions supplied")
		return
	}
	// Validate the whole batch before ingesting any, so a malformed decision increments nothing.
	for _, d := range req.Decisions {
		if d.DecisionID == "" {
			writeErr(w, http.StatusBadRequest, "decision_id is required")
			return
		}
		if !validVerdict(Verdict(d.Verdict)) {
			writeErr(w, http.StatusBadRequest, "invalid verdict: "+d.Verdict)
			return
		}
	}
	accepted, duplicate := 0, 0
	for _, d := range req.Decisions {
		_, ok, err := s.reg.IngestDecision(id, DecisionEvent{
			DecisionID:       d.DecisionID,
			Verdict:          Verdict(d.Verdict),
			AgentID:          d.AgentID,
			DisplayName:      d.DisplayName,
			TaskID:           d.TaskID,
			Tool:             d.Tool,
			Constraint:       d.Constraint,
			Scope:            d.Scope,
			TransactionID:    d.TransactionID,
			ProposedFP:       d.ProposedFP,
			EvidenceFP:       d.EvidenceFP,
			EvidenceProvider: d.EvidenceProvider,
			EvidenceTrust:    d.EvidenceTrust,
			Executed:         d.Executed,
			AuthState:        d.AuthState,
			Reason:           d.Reason,
			CostUSD:          d.CostUSD,
			LatencyMs:        d.LatencyMs,
			Retry:            d.Retry,
			ReportedAtUnix:   d.ReportedAtUnix,
		})
		switch {
		case errors.Is(err, ErrSessionNotFound):
			writeErr(w, http.StatusNotFound, "session not found")
			return
		case errors.Is(err, ErrSessionEnded):
			writeErr(w, http.StatusConflict, "session already ended")
			return
		case errors.Is(err, ErrConflict):
			// Same id, different payload: refuse loudly rather than merge or drop. Records earlier in
			// this batch are already stored; re-sending the corrected batch is safe (they are no-ops).
			writeErr(w, http.StatusConflict, "id already used with a different payload")
			return
		case err != nil:
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if ok {
			accepted++
		} else {
			duplicate++
		}
	}
	writeJSON(w, http.StatusOK, decisionsResponse{Accepted: accepted, Duplicate: duplicate})
}

// requireToken enforces the control-token bearer on the DERIVED decisions path. A missing or wrong
// token is 401. Uses a constant-time compare so the token is not discoverable by timing.
func (s *Server) requireToken(w http.ResponseWriter, r *http.Request) bool {
	const prefix = "Bearer "
	got := r.Header.Get("Authorization")
	if !strings.HasPrefix(got, prefix) ||
		subtle.ConstantTimeCompare([]byte(got[len(prefix):]), []byte(s.controlToken)) != 1 {
		writeErr(w, http.StatusUnauthorized, "valid control token required to submit ARK decisions")
		return false
	}
	return true
}

// decodeOK strictly decodes a bounded JSON body into dst. On any problem it writes the appropriate
// error (413 for an over-limit body, 400 for malformed JSON, unknown/forbidden fields, or trailing
// data) and returns false. A rejected request never reaches the registry, so counters are never
// touched.
func (s *Server) decodeOK(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeErr(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return false
	}
	if dec.More() {
		writeErr(w, http.StatusBadRequest, "unexpected trailing data in request body")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
