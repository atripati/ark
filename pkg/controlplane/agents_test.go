package controlplane

import (
	"context"
	"net/http"
	"testing"
)

// helper: start a task, drive decisions, complete — returns the agent detail.
func TestTaskCompletionAndRates(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	r.StartTask(s.ID, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "Seat Agent", Description: "change seat"})
	r.StartTask(s.ID, TaskStart{TaskID: "t2", AgentID: "a1", DisplayName: "Seat Agent", Description: "change seat 2"})
	r.CompleteTask(s.ID, TaskComplete{TaskID: "t1", Outcome: TaskCompleted, Verified: true})
	r.CompleteTask(s.ID, TaskComplete{TaskID: "t2", Outcome: TaskFailed})

	ag := r.Agents()
	if len(ag) != 1 {
		t.Fatalf("agents=%d, want 1", len(ag))
	}
	a := ag[0]
	if a.TasksTotal != 2 || a.TasksCompleted != 1 || a.TasksFailed != 1 || a.TasksInProgress != 0 {
		t.Fatalf("task counts: %+v", a)
	}
	if a.CompletionRate != 0.5 {
		t.Fatalf("completion rate = %v, want 0.5", a.CompletionRate)
	}
}

// The core contract: a blocked action is NOT a failed task. A REJECT followed by a corrected ALLOW
// that executes and completes is a RECOVERY (reliability improvement), measured explicitly.
func TestRejectionThenRecoveryIsNotAFailure(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	r.StartTask(s.ID, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "Seat Agent", Description: "seat 12A"})

	// invalid proposal blocked
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictReject, AgentID: "a1", TaskID: "t1",
		Scope: "XYZ999", Executed: false, Reason: "exceeds trusted limit 0.00", CostUSD: 0.001, LatencyMs: 1.3})
	// corrected proposal allowed and executed
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d2", Verdict: VerdictAllow, AgentID: "a1", TaskID: "t1",
		Scope: "ABC123", Executed: true, AuthState: "COMPLETED", CostUSD: 0.002, LatencyMs: 9.8})
	// task actually completed (verified)
	r.CompleteTask(s.ID, TaskComplete{TaskID: "t1", Outcome: TaskCompleted, Verified: true})

	d, ok := r.Agent("a1")
	if !ok {
		t.Fatal("agent a1 not found")
	}
	a := d.Summary
	if a.Reject != 1 || a.Blocked != 1 {
		t.Fatalf("reject/blocked: reject=%d blocked=%d, want 1/1", a.Reject, a.Blocked)
	}
	if a.TasksFailed != 0 || a.TasksCompleted != 1 {
		t.Fatalf("a blocked action must not be a failed task: failed=%d completed=%d", a.TasksFailed, a.TasksCompleted)
	}
	if a.RecoveryEligible != 1 || a.Recoveries != 1 || a.RecoveryRate != 1.0 {
		t.Fatalf("recovery not measured: eligible=%d recoveries=%d rate=%v", a.RecoveryEligible, a.Recoveries, a.RecoveryRate)
	}
	// the task view shows the recovery explicitly
	if len(d.Tasks) != 1 || !d.Tasks[0].HadRejection || !d.Tasks[0].Recovered || d.Tasks[0].Status != "completed" {
		t.Fatalf("task view: %+v", d.Tasks)
	}
	// cost per completed task = total completed cost
	if a.CostPerCompletedTask < 0.0029 || a.CostPerCompletedTask > 0.0031 {
		t.Fatalf("cost per completed task = %v, want ~0.003", a.CostPerCompletedTask)
	}
	if a.AvgLatencyMs < 5.5 || a.AvgLatencyMs > 5.6 {
		t.Fatalf("avg latency = %v, want ~5.55", a.AvgLatencyMs)
	}
}

// ALLOW != executed != completed: all three are tracked independently.
func TestAuthorizationExecutionCompletionAreSeparate(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	r.StartTask(s.ID, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "A"})
	// authorized (ALLOW) but NOT executed, and the task is NOT completed
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictAllow, AgentID: "a1", TaskID: "t1", Executed: false})

	d, _ := r.Agent("a1")
	a := d.Summary
	if a.Allow != 1 {
		t.Fatalf("allow=%d, want 1", a.Allow)
	}
	if a.Executed != 0 {
		t.Fatalf("executed=%d, want 0 (ALLOW does not mean executed)", a.Executed)
	}
	if a.TasksCompleted != 0 || a.TasksInProgress != 1 {
		t.Fatalf("an ALLOW does not complete a task: completed=%d in_progress=%d", a.TasksCompleted, a.TasksInProgress)
	}
}

func TestStableAgentIDAcrossDisplayNames(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictAllow, AgentID: "agent-7", DisplayName: "Seat Agent"})
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d2", Verdict: VerdictAllow, AgentID: "agent-7", DisplayName: "Seat Booking Agent"})
	if ag := r.Agents(); len(ag) != 1 {
		t.Fatalf("same agent id must be one agent regardless of display name; got %d", len(ag))
	}
	// resolve by id and by latest display name
	if _, ok := r.Agent("agent-7"); !ok {
		t.Fatal("resolve by id failed")
	}
	if _, ok := r.Agent("Seat Booking Agent"); !ok {
		t.Fatal("resolve by display name failed")
	}
}

// ---- HTTP-level ----

func TestTasksEndpointTokenGated(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	body := `{"task_id":"t1","agent_id":"a1","display_name":"A","description":"do a thing"}`
	if code := postRaw(t, ts.URL+"/v1/sessions/"+sid+"/tasks", body); code != http.StatusUnauthorized {
		t.Fatalf("no token: code=%d, want 401", code)
	}
	if code := postRawAuth(t, ts.URL+"/v1/sessions/"+sid+"/tasks", body, "Bearer "+srv.ControlToken()); code != http.StatusOK {
		t.Fatalf("with token: code=%d, want 200", code)
	}
}

func TestAgentsReadEndpointsEndToEnd(t *testing.T) {
	srv, _, c := newTestServer(t)
	c.WithToken(srv.ControlToken())
	ctx := context.Background()
	sid, _ := c.RegisterSession(ctx, "x", nil)
	if err := c.StartTask(ctx, sid, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "Seat Booking Agent", Description: "seat 12A"}); err != nil {
		t.Fatal(err)
	}
	c.PublishDecisions(ctx, sid, []DecisionEvent{
		{DecisionID: "d1", Verdict: VerdictReject, AgentID: "a1", TaskID: "t1", Scope: "XYZ999", Executed: false},
		{DecisionID: "d2", Verdict: VerdictAllow, AgentID: "a1", TaskID: "t1", Scope: "ABC123", Executed: true, CostUSD: 0.002},
	})
	if err := c.CompleteTask(ctx, sid, "t1", TaskCompleted, true, 0); err != nil {
		t.Fatal(err)
	}

	list, err := c.ListAgents(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list agents: n=%d err=%v", len(list), err)
	}
	// fetch detail by display name (url-encoded by the client)
	det, ok, err := c.GetAgent(ctx, "Seat Booking Agent")
	if err != nil || !ok {
		t.Fatalf("get agent: ok=%v err=%v", ok, err)
	}
	if det.Summary.Recoveries != 1 || det.Summary.TasksCompleted != 1 || det.Summary.Reject != 1 {
		t.Fatalf("agent detail summary wrong: %+v", det.Summary)
	}
	if len(det.Tasks) != 1 || !det.Tasks[0].Recovered {
		t.Fatalf("task detail wrong: %+v", det.Tasks)
	}
	// fleet status reflects tasks + recoveries
	st := srv.status()
	if st.Agents != 1 || st.TasksTotal != 1 || st.TasksCompleted != 1 || st.Recoveries != 1 {
		t.Fatalf("fleet status wrong: %+v", st)
	}
}
