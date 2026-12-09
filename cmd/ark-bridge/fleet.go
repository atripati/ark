package main

// fleet.go publishes an external-agent session to the ARK control plane (`ark serve`), so a fleet
// operator can see what each agent proposed, what ARK decided and why, whether the action ran,
// what the task cost and how it ended.
//
// Rules this file must keep:
//
//   - Opt-in. Nothing is sent unless ARK_CONTROL_ADDR is set.
//   - Reporting never changes or delays a verdict. Every call into pkg/controlreport only enqueues.
//   - Each decision is published exactly once, when its execution outcome is known — the control
//     plane is append-only. A blocked action is published at check time (it can never execute). An
//     ALLOW is published when the integration first reports what happened to it, or at the end of
//     the session if it never does (then it is honestly "authorized, not reported as executed").
//   - A record() that did not come from a supervision check is an untrusted observation, published
//     as a REPORTED event, never as an ARK decision.
//   - Loss is visible: the finish reply carries the delivery account.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/atripati/ark/pkg/controlreport"
	"github.com/atripati/ark/pkg/telemetry"
)

// fleetCloseWait bounds how long finish waits for queued reports to be delivered. The run result
// is returned either way; anything undelivered is counted as dropped.
const fleetCloseWait = 3 * time.Second

// maxFieldLen bounds free-text values copied into a reported event.
const maxFieldLen = 512

// newRunID returns a run id that does not collide across processes or hosts started in the same
// instant. The run id doubles as the fleet-wide task id, so uniqueness matters.
func newRunID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ext-run-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("ext-run-%d-%s", time.Now().UnixNano(), hex.EncodeToString(b[:]))
}

// attachFleet starts control-plane reporting for the session when it is configured.
func (s *extSession) attachFleet() {
	s.published = map[string]bool{}
	s.gateMs = map[string]float64{}
	s.fleet = controlreport.FromEnv(controlreport.Config{
		Source:      "ark-bridge",
		Labels:      map[string]string{"run_id": s.runID, "supervision": s.supervision, "task_type": s.taskType},
		AgentID:     s.agentID,
		AgentName:   s.agentName,
		TaskID:      s.runID,
		Description: clip(s.task),
	})
	s.fleet.StartTask()
}

// publishDecision sends one supervised decision, once. Caller holds s.mu.
func (s *extSession) publishDecision(rec *telemetry.DecisionRecord) {
	if s.fleet == nil || rec == nil || rec.Supervision == nil || s.published[rec.ID] {
		return
	}
	s.published[rec.ID] = true
	sv := rec.Supervision
	retry := 0
	if sv.RetryNumber != nil {
		retry = *sv.RetryNumber
	}
	s.publishedCost += rec.Cost.TotalCost
	s.fleet.Decision(controlreport.Decision{
		DecisionID: rec.ID, Verdict: sv.Verdict, AgentID: rec.AgentID, Tool: rec.Tool,
		Constraint: sv.ApplicableConstraint, Scope: sv.Scope, TransactionID: sv.TransactionID,
		ProposedFP: sv.ProposedFingerprint, EvidenceFP: sv.EvidenceFingerprint,
		EvidenceProvider: sv.EvidenceProviderID, EvidenceTrust: sv.EvidenceTrust,
		Executed: rec.Executed, AuthState: sv.AuthState, Reason: sv.RejectionReason,
		CostUSD: rec.Cost.TotalCost, LatencyMs: s.gateMs[rec.ID], Retry: retry,
		ReportedAtUnix: rec.Timestamp.Unix(),
	})
}

// publishObservation sends a record() that no supervision check produced, as an untrusted event.
// Caller holds s.mu.
func (s *extSession) publishObservation(rec *telemetry.DecisionRecord) {
	if s.fleet == nil || rec == nil || rec.Supervision != nil || s.published[rec.ID] {
		return
	}
	s.published[rec.ID] = true
	kind := "model_call_observed"
	if rec.Tool != "" || rec.DecisionType == telemetry.DecisionToolCall {
		kind = "tool_call_observed"
	}
	f := map[string]string{"executed": strconv.FormatBool(rec.Executed)}
	put := func(k, v string) {
		if v != "" {
			f[k] = clip(v)
		}
	}
	put("action", rec.Action)
	put("model", rec.Model)
	put("outcome", rec.Outcome)
	put("error", rec.Error)
	if rec.Cost.InputTokens != 0 || rec.Cost.OutputTokens != 0 {
		f["input_tokens"] = strconv.Itoa(rec.Cost.InputTokens)
		f["output_tokens"] = strconv.Itoa(rec.Cost.OutputTokens)
	}
	if rec.Cost.TotalCost != 0 {
		f["cost_usd"] = strconv.FormatFloat(rec.Cost.TotalCost, 'f', -1, 64)
	}
	if rec.LatencyMs != 0 {
		f["latency_ms"] = strconv.FormatInt(rec.LatencyMs, 10)
	}
	s.fleet.Event(controlreport.Event{
		EventID: rec.ID, Kind: kind, Tool: rec.Tool, Sequence: int64(rec.Sequence),
		ReportedAtUnix: rec.Timestamp.Unix(), Fields: f,
	})
}

// closeFleet publishes whatever is still unpublished, finalizes the task and returns the delivery
// account (nil when reporting is off). totalCost is the run's full reported spend; the part not
// already attached to a published decision is reported with the task. Caller holds s.mu.
func (s *extSession) closeFleet(outcome string, totalCost float64) *controlreport.Stats {
	if s.fleet == nil {
		return nil
	}
	for _, rec := range s.decisions {
		if rec.Supervision != nil {
			s.publishDecision(rec) // an ALLOW whose outcome was never reported
		}
	}
	extra := totalCost - s.publishedCost
	if extra < 0 {
		extra = 0
	}
	// verified=false: the integration said how the run ended; nothing independent confirmed it.
	s.fleet.CompleteTask(outcome, false, extra)
	st := s.fleet.Close(fleetCloseWait)
	s.fleet = nil
	return &st
}

// abandon is called when the session's input ends without a finish command (the agent process
// died or dropped the connection): the task is reported as abandoned rather than left "running".
func (s *extSession) abandon() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total float64
	for _, d := range s.decisions {
		total += d.Cost.TotalCost
	}
	s.closeFleet("abandoned", total)
}

func clip(v string) string {
	if len(v) <= maxFieldLen {
		return v
	}
	return v[:maxFieldLen]
}
