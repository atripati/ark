package main

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/atripati/ark/pkg/controlplane"
	"github.com/atripati/ark/pkg/controlreport"
	"github.com/atripati/ark/pkg/supervise"
)

// These tests drive a real bridge session against the real control-plane handler, so they fail if
// the two ever disagree about the wire format.

const fleetToken = "test-control-token"

func startPlane(t *testing.T) (addr string) {
	t.Helper()
	srv := controlplane.NewServer("test").WithControlToken(fleetToken)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	addr = strings.TrimPrefix(ts.URL, "http://")
	t.Setenv(controlreport.EnvAddr, addr)
	t.Setenv(controlreport.EnvToken, fleetToken)
	return addr
}

func fleetStats(t *testing.T, reply map[string]any) controlreport.Stats {
	t.Helper()
	st, ok := reply["control_plane"].(*controlreport.Stats)
	if !ok {
		t.Fatalf("finish reply has no control_plane account: %v", reply["control_plane"])
	}
	return *st
}

func agentDetail(t *testing.T, addr, ref string) controlplane.AgentDetail {
	t.Helper()
	d, ok, err := controlplane.FetchAgent(context.Background(), addr, ref)
	if err != nil || !ok {
		t.Fatalf("agent %q not in the fleet view: ok=%v err=%v", ref, ok, err)
	}
	return d
}

func option(id string) supervise.ProposedAction { return supervise.ProposedAction{Option: id} }

func TestFleetOffByDefault(t *testing.T) {
	t.Setenv(controlreport.EnvAddr, "")
	s := newExtSession(sessionCmd{Task: "t"})
	reply := s.finish(sessionCmd{Success: true})
	if _, present := reply["control_plane"]; present {
		t.Fatal("with ARK_CONTROL_ADDR unset the finish reply must not mention the control plane")
	}
}

// The report card for one real session: a rejected proposal, the agent's corrected proposal that
// was allowed and executed, a model call, and a successful finish.
func TestFleetSeesRejectionRecoveryCostAndCompletion(t *testing.T) {
	addr := startPlane(t)
	s := newExtSession(sessionCmd{
		Task: "book the 2nd-cheapest direct flight", Supervision: "experimental",
		AgentID: "booker-1", AgentName: "Flight Booker",
	})

	// an un-supervised model call: an observation, with spend
	if r := s.record(sessionCmd{Action: "complete", Model: "gpt-4o", InputTokens: 1000, OutputTokens: 500}); r["error"] != nil {
		t.Fatal(r["error"])
	}
	bad := s.check(sessionCmd{Action: "tool_call", Tool: "book_flight", Constraint: "rank", Scope: "trip-1",
		Proposed: option("A"), Evidence: rankEvidenceRaw()})
	if bad["verdict"] != "REJECT" {
		t.Fatalf("want REJECT for the cheapest option, got %v", bad)
	}
	good := s.check(sessionCmd{Action: "tool_call", Tool: "book_flight", Constraint: "rank", Scope: "trip-1",
		Proposed: option("B"), Evidence: rankEvidenceRaw()})
	if good["verdict"] != "ALLOW" {
		t.Fatalf("want ALLOW for the corrected option, got %v", good)
	}
	b := option("B")
	toolCost := 0.02
	if r := s.record(sessionCmd{Of: good["decision_id"].(string), ExecutedAction: &b, Cost: &toolCost}); r["error"] != nil {
		t.Fatal(r["error"])
	}

	reply := s.finish(sessionCmd{Success: true})
	run := runResultOf(t, reply)
	st := fleetStats(t, reply)
	// task start + 1 observation + 2 decisions + task completion
	if !st.Complete || st.Sent != 5 || st.Dropped != 0 {
		t.Fatalf("want 5 records delivered, got %+v", st)
	}

	d := agentDetail(t, addr, "booker-1")
	sum := d.Summary
	if sum.DisplayName != "Flight Booker" {
		t.Fatalf("display name: %q", sum.DisplayName)
	}
	if sum.TasksTotal != 1 || sum.TasksCompleted != 1 || sum.TasksInProgress != 0 {
		t.Fatalf("tasks: %+v", sum)
	}
	if sum.Decisions != 2 || sum.Reject != 1 || sum.Allow != 1 || sum.Executed != 1 {
		t.Fatalf("decisions: %+v", sum)
	}
	if sum.RecoveryEligible != 1 || sum.Recoveries != 1 {
		t.Fatalf("a rejection followed by an executed ALLOW and a completed task is a recovery: %+v", sum)
	}
	// Every dollar the run reported must reach the fleet total, exactly once.
	if run.TotalCost <= toolCost || math.Abs(sum.CostUSD-run.TotalCost) > 1e-9 {
		t.Fatalf("fleet cost %.6f must equal run cost %.6f", sum.CostUSD, run.TotalCost)
	}
	if sum.AvgLatencyMs <= 0 {
		t.Fatalf("gate latency must be measured, got %v", sum.AvgLatencyMs)
	}

	if len(d.Tasks) != 1 {
		t.Fatalf("want 1 task, got %d", len(d.Tasks))
	}
	task := d.Tasks[0]
	if task.TaskID != run.RunID || task.Status != "completed" || task.Verified || !task.HadRejection || !task.Recovered {
		t.Fatalf("task view: %+v", task)
	}
	var kinds []string
	var rejectReason string
	for _, e := range task.Timeline {
		kinds = append(kinds, e.Kind+":"+e.Verdict)
		if e.Verdict == "REJECT" {
			rejectReason = e.Reason
			if e.Provenance != controlplane.ProvenanceDerived || e.Executed {
				t.Fatalf("a REJECT must be DERIVED and not executed: %+v", e)
			}
		}
		if e.Kind == "proposal" && e.Provenance != controlplane.ProvenanceReported {
			t.Fatalf("an observation must stay REPORTED: %+v", e)
		}
	}
	want := "task_start:,proposal:,decision:REJECT,decision:ALLOW,task_end:"
	if got := strings.Join(kinds, ","); got != want {
		t.Fatalf("timeline\n got %s\nwant %s", got, want)
	}
	if rejectReason == "" {
		t.Fatal("the fleet view must carry WHY the action was rejected")
	}
}

func TestFleetAllowNeverReportedIsPublishedAsNotExecuted(t *testing.T) {
	addr := startPlane(t)
	s := newExtSession(sessionCmd{Task: "t", Supervision: "experimental", AgentID: "a-unrecorded"})
	if v := s.check(sessionCmd{Constraint: "rank", Scope: "x", Proposed: option("B"), Evidence: rankEvidenceRaw()}); v["verdict"] != "ALLOW" {
		t.Fatal(v)
	}
	st := fleetStats(t, s.finish(sessionCmd{Success: false}))
	if !st.Complete {
		t.Fatalf("%+v", st)
	}
	sum := agentDetail(t, addr, "a-unrecorded").Summary
	if sum.Allow != 1 || sum.Executed != 0 || sum.TasksFailed != 1 {
		t.Fatalf("authorization is not execution, and success=false is a failed task: %+v", sum)
	}
}

// An ALLOW first reported as not executed and later as executed must reach the fleet view once,
// as executed.
func TestFleetPublishesAllowOnceWhenItExecutes(t *testing.T) {
	addr := startPlane(t)
	s := newExtSession(sessionCmd{Task: "t", Supervision: "experimental", AgentID: "a-late"})
	v := s.check(sessionCmd{Constraint: "rank", Scope: "x", Proposed: option("B"), Evidence: rankEvidenceRaw()})
	id := v["decision_id"].(string)
	no := false
	if r := s.record(sessionCmd{Of: id, Executed: &no, Outcome: "waiting"}); r["error"] != nil {
		t.Fatal(r["error"])
	}
	b := option("B")
	if r := s.record(sessionCmd{Of: id, ExecutedAction: &b}); r["error"] != nil {
		t.Fatal(r["error"])
	}
	st := fleetStats(t, s.finish(sessionCmd{Success: true}))
	if !st.Complete || st.Sent != 3 {
		t.Fatalf("want task start + 1 decision + completion, got %+v", st)
	}
	if sum := agentDetail(t, addr, "a-late").Summary; sum.Decisions != 1 || sum.Executed != 1 {
		t.Fatalf("%+v", sum)
	}
}

func TestFleetAbandonsTaskWhenInputEndsWithoutFinish(t *testing.T) {
	addr := startPlane(t)
	s := newExtSession(sessionCmd{Task: "t", AgentID: "a-died"})
	if r := s.record(sessionCmd{Action: "tool_call", Tool: "search"}); r["error"] != nil {
		t.Fatal(r["error"])
	}
	s.abandon()
	sum := agentDetail(t, addr, "a-died").Summary
	if sum.TasksAbandoned != 1 || sum.TasksInProgress != 0 {
		t.Fatalf("a session that ends without finish is an abandoned task: %+v", sum)
	}
}

func TestFleetWithoutTokenStillSupervisesAndReportsTheGap(t *testing.T) {
	startPlane(t)
	t.Setenv(controlreport.EnvToken, "")
	s := newExtSession(sessionCmd{Task: "t", Supervision: "experimental", AgentID: "a-notoken"})
	if v := s.check(sessionCmd{Constraint: "rank", Scope: "x", Proposed: option("A"), Evidence: rankEvidenceRaw()}); v["verdict"] != "REJECT" {
		t.Fatalf("supervision must be unaffected by reporting configuration: %v", v)
	}
	st := fleetStats(t, s.finish(sessionCmd{Success: true}))
	if st.Complete || st.Dropped != 3 || !strings.Contains(st.Error, controlreport.EnvToken) {
		t.Fatalf("want the 3 authoritative records counted as dropped with the reason, got %+v", st)
	}
}

// The control plane being down must cost nothing on the supervision path and must not change a
// verdict or the run result.
func TestFleetDownDoesNotSlowOrChangeSupervision(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	t.Setenv(controlreport.EnvAddr, dead)
	t.Setenv(controlreport.EnvToken, fleetToken)

	s := newExtSession(sessionCmd{Task: "t", Supervision: "experimental", AgentID: "a-down"})
	start := time.Now()
	for i := 0; i < 50; i++ {
		v := s.check(sessionCmd{Constraint: "rank", Scope: "x", TransactionID: "txn-" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			Proposed: option("A"), Evidence: rankEvidenceRaw()})
		if v["verdict"] != "REJECT" {
			t.Fatalf("verdict changed with the control plane down: %v", v)
		}
	}
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Fatalf("50 checks took %v with the control plane down", el)
	}
	reply := s.finish(sessionCmd{Success: true})
	run := runResultOf(t, reply)
	if len(run.Decisions) != 50 {
		t.Fatalf("run result must be complete regardless of reporting: %d decisions", len(run.Decisions))
	}
	st := fleetStats(t, reply)
	if st.Complete || st.Sent != 0 || st.Dropped != 52 || st.Error == "" {
		t.Fatalf("want all 52 records counted as dropped, got %+v", st)
	}
}

func TestFleetStatsSerializeInFinishReply(t *testing.T) {
	startPlane(t)
	s := newExtSession(sessionCmd{Task: "t", AgentID: "a-json"})
	b, err := json.Marshal(s.finish(sessionCmd{Success: true}))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		ControlPlane struct {
			Enabled  bool `json:"enabled"`
			Sent     int  `json:"sent"`
			Complete bool `json:"complete"`
		} `json:"control_plane"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !out.ControlPlane.Enabled || !out.ControlPlane.Complete || out.ControlPlane.Sent != 2 {
		t.Fatalf("wire form: %s", b)
	}
}

func TestRunIDsDoNotCollide(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		id := newRunID()
		if seen[id] {
			t.Fatalf("duplicate run id %s", id)
		}
		seen[id] = true
	}
}
