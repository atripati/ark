package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Client is a thin control-plane client. It hides the HTTP wire so integrations do not hand-build
// requests. It returns errors ACCURATELY and never swallows them — the CALLER (an integration)
// decides whether an observability failure is non-fatal. Publishing observations must never sit on
// an agent's critical path, but that fail-soft policy belongs to the caller, not this client.
type Client struct {
	addr  string
	token string // control token; required only to publish DERIVED decisions
	http  *http.Client
}

// NewClient builds a client for the given loopback address (DefaultAddr when empty).
func NewClient(addr string) *Client {
	if addr == "" {
		addr = DefaultAddr
	}
	return &Client{addr: addr, http: &http.Client{Timeout: 3 * time.Second}}
}

// WithToken sets the control token used to authorize DERIVED-decision publishing. A trusted
// integration holds this; an untrusted agent does not. Returns the client for chaining.
func (c *Client) WithToken(tok string) *Client {
	c.token = tok
	return c
}

// RegisterSession registers a live session and returns the server-assigned session id.
func (c *Client) RegisterSession(ctx context.Context, source string, labels map[string]string) (string, error) {
	var out registerResponse
	if err := c.post(ctx, "/v1/sessions", registerRequest{Source: source, Labels: labels}, &out); err != nil {
		return "", err
	}
	return out.SessionID, nil
}

// Heartbeat refreshes a session's liveness.
func (c *Client) Heartbeat(ctx context.Context, id string) error {
	return c.post(ctx, "/v1/sessions/"+id+"/heartbeat", nil, nil)
}

// EndSession marks a session inactive immediately.
func (c *Client) EndSession(ctx context.Context, id string) error {
	return c.post(ctx, "/v1/sessions/"+id+"/end", nil, nil)
}

// PublishEvents submits a batch of REPORTED observations. It returns how many were newly accepted
// versus recognized as duplicates (idempotent retry).
func (c *Client) PublishEvents(ctx context.Context, id string, events []ReportedEvent) (accepted, duplicate int, err error) {
	reqEvents := make([]eventRequest, 0, len(events))
	for _, e := range events {
		reqEvents = append(reqEvents, eventRequest{
			EventID:          e.EventID,
			Kind:             string(e.Kind),
			AgentID:          e.AgentID,
			DisplayName:      e.DisplayName,
			TaskID:           e.TaskID,
			Tool:             e.Tool,
			TransactionID:    e.TransactionID,
			ReportedSequence: e.ReportedSequence,
			ReportedAtUnix:   e.ReportedAtUnix,
			Fields:           e.Fields,
		})
	}
	var out eventsResponse
	if err := c.post(ctx, "/v1/sessions/"+id+"/events", eventsRequest{Events: reqEvents}, &out); err != nil {
		return 0, 0, err
	}
	return out.Accepted, out.Duplicate, nil
}

// PublishDecisions submits a batch of ARK-DERIVED supervision verdicts. This requires a control
// token (set via WithToken); without it the server returns 401. Returns accepted vs duplicate counts.
func (c *Client) PublishDecisions(ctx context.Context, id string, decisions []DecisionEvent) (accepted, duplicate int, err error) {
	reqDecisions := make([]decisionRequest, 0, len(decisions))
	for _, d := range decisions {
		reqDecisions = append(reqDecisions, decisionRequest{
			DecisionID:       d.DecisionID,
			Verdict:          string(d.Verdict),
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
	}
	var out decisionsResponse
	if err := c.post(ctx, "/v1/sessions/"+id+"/decisions", decisionsRequest{Decisions: reqDecisions}, &out); err != nil {
		return 0, 0, err
	}
	return out.Accepted, out.Duplicate, nil
}

// StartTask begins a measured task (token-gated).
func (c *Client) StartTask(ctx context.Context, sessionID string, t TaskStart) error {
	return c.post(ctx, "/v1/sessions/"+sessionID+"/tasks", taskStartRequest{
		TaskID: t.TaskID, AgentID: t.AgentID, DisplayName: t.DisplayName,
		Description: t.Description, ReportedAtUnix: t.ReportedAt,
	}, nil)
}

// CompleteTask finalizes a task with an outcome and a verified flag (token-gated).
func (c *Client) CompleteTask(ctx context.Context, sessionID, taskID string, outcome TaskOutcome, verified bool, costUSD float64) error {
	return c.post(ctx, "/v1/sessions/"+sessionID+"/tasks/"+taskID+"/complete", taskCompleteRequest{
		Outcome: string(outcome), Verified: verified, CostUSD: costUSD,
	}, nil)
}

// ListAgents / GetAgent are read queries for the fleet.
func (c *Client) ListAgents(ctx context.Context) ([]AgentSummary, error) {
	return FetchAgents(ctx, c.addr)
}
func (c *Client) GetAgent(ctx context.Context, ref string) (AgentDetail, bool, error) {
	return FetchAgent(ctx, c.addr, ref)
}

// FetchStatus queries live status (convenience wrapper over the package FetchStatus).
func (c *Client) FetchStatus(ctx context.Context) (Status, error) {
	return FetchStatus(ctx, c.addr)
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+c.addr+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("ARK control plane unavailable at %s: %w", c.addr, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("ARK control plane returned %s for POST %s", resp.Status, path)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode control-plane response: %w", err)
		}
	}
	return nil
}
