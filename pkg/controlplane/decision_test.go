package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func dec(id string, v Verdict) DecisionEvent { return DecisionEvent{DecisionID: id, Verdict: v} }

// postRawAuth posts an exact body with an Authorization header and returns the status code.
func postRawAuth(t *testing.T, url, body, auth string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", auth)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// ---- registry-level ----

func TestIngestDecisionCountsAndVerdicts(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictReject, Executed: false})
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d2", Verdict: VerdictAllow, Executed: true, CostUSD: 0.002})
	snap := r.Snapshot()
	if snap.Decisions != 2 || snap.Allow != 1 || snap.Reject != 1 {
		t.Fatalf("decisions=%d allow=%d reject=%d, want 2/1/1", snap.Decisions, snap.Allow, snap.Reject)
	}
	if snap.Blocked != 1 || snap.Executed != 1 {
		t.Fatalf("blocked=%d executed=%d, want 1/1", snap.Blocked, snap.Executed)
	}
	if snap.CostUSD < 0.0019 || snap.CostUSD > 0.0021 {
		t.Fatalf("cost=%v, want ~0.002", snap.CostUSD)
	}
	// decisions and events are tracked separately
	if snap.Events != 0 {
		t.Fatalf("events=%d, want 0 (decisions are not events)", snap.Events)
	}
}

func TestIngestDecisionProvenanceAlwaysDerived(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	stored, ok, err := r.IngestDecision(s.ID, dec("d1", VerdictAllow))
	if err != nil || !ok {
		t.Fatalf("ingest decision: ok=%v err=%v", ok, err)
	}
	if stored.Provenance != ProvenanceDerived {
		t.Fatalf("provenance=%q, want DERIVED", stored.Provenance)
	}
}

func TestIngestDecisionDuplicateNotDoubleCounted(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	r.IngestDecision(s.ID, dec("same", VerdictReject))
	_, ok, err := r.IngestDecision(s.ID, dec("same", VerdictReject))
	if err != nil || ok {
		t.Fatalf("duplicate: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	if snap := r.Snapshot(); snap.Decisions != 1 || snap.Reject != 1 {
		t.Fatalf("decisions=%d reject=%d, want 1/1 after duplicate", snap.Decisions, snap.Reject)
	}
}

func TestIngestDecisionErrors(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	if _, _, err := r.IngestDecision("nope", dec("d", VerdictAllow)); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
	if _, _, err := r.IngestDecision(s.ID, DecisionEvent{DecisionID: "", Verdict: VerdictAllow}); !errors.Is(err, ErrMissingDecisionID) {
		t.Fatalf("missing id: %v", err)
	}
	if _, _, err := r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d", Verdict: Verdict("MAYBE")}); !errors.Is(err, ErrInvalidVerdict) {
		t.Fatalf("invalid verdict: %v", err)
	}
}

func TestConcurrentDecisionsExactCount(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	const g, per = 16, 25
	var wg sync.WaitGroup
	for i := 0; i < g; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < per; j++ {
				r.IngestDecision(s.ID, dec(fmt.Sprintf("g%d-d%d", i, j), VerdictAllow))
			}
		}(i)
	}
	wg.Wait()
	if snap := r.Snapshot(); snap.Decisions != g*per || snap.Allow != g*per {
		t.Fatalf("decisions=%d allow=%d, want %d under concurrency", snap.Decisions, snap.Allow, g*per)
	}
}

// ---- HTTP-level: the provenance trust boundary ----

func TestDecisionsEndpointRequiresToken(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	body := `{"decisions":[{"decision_id":"d1","verdict":"REJECT"}]}`

	// no token -> 401
	if code := postRaw(t, ts.URL+"/v1/sessions/"+sid+"/decisions", body); code != http.StatusUnauthorized {
		t.Fatalf("no token: code=%d, want 401", code)
	}
	// wrong token -> 401
	if code := postRawAuth(t, ts.URL+"/v1/sessions/"+sid+"/decisions", body, "Bearer wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: code=%d, want 401", code)
	}
	// correct token -> 200
	if code := postRawAuth(t, ts.URL+"/v1/sessions/"+sid+"/decisions", body, "Bearer "+srv.ControlToken()); code != http.StatusOK {
		t.Fatalf("correct token: code=%d, want 200", code)
	}
	if srv.status().Decisions != 1 || srv.status().Reject != 1 {
		t.Fatalf("decisions=%d reject=%d after one authorized REJECT", srv.status().Decisions, srv.status().Reject)
	}
}

// The core provenance guarantee for the pitch: an UNTRUSTED agent (no token) that can publish
// REPORTED observations CANNOT publish a DERIVED verdict. It is rejected at the door (401), and the
// DERIVED counters never move.
func TestAgentCannotForgeDerivedVerdict(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)

	// the agent CAN report an observation (no token needed)
	if acc, _, err := c.PublishEvents(context.Background(), sid,
		[]ReportedEvent{{EventID: "e1", Kind: KindToolCallObserved, DisplayName: "rogue", Tool: "update_seat"}}); err != nil || acc != 1 {
		t.Fatalf("agent should be able to report observations: acc=%d err=%v", acc, err)
	}
	// the agent CANNOT post a verdict (no token) -> 401, and cannot sneak one through /events either
	if code := postRaw(t, ts.URL+"/v1/sessions/"+sid+"/decisions",
		`{"decisions":[{"decision_id":"forge","verdict":"ALLOW","executed":true}]}`); code != http.StatusUnauthorized {
		t.Fatalf("forged decision via decisions path: code=%d, want 401", code)
	}
	if code := postRaw(t, ts.URL+"/v1/sessions/"+sid+"/events",
		`{"events":[{"event_id":"e2","kind":"tool_call_observed","verdict":"ALLOW"}]}`); code != http.StatusBadRequest {
		t.Fatalf("verdict smuggled via events path: code=%d, want 400", code)
	}
	st := srv.status()
	if st.Decisions != 0 || st.Allow != 0 {
		t.Fatalf("no DERIVED fact may exist without the token; got decisions=%d allow=%d", st.Decisions, st.Allow)
	}
}

func TestDecisionsStrictDecodingRejectsProvenanceField(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	// even the trusted caller cannot relabel provenance: there is no such field, strict decoding -> 400
	code := postRawAuth(t, ts.URL+"/v1/sessions/"+sid+"/decisions",
		`{"decisions":[{"decision_id":"d1","verdict":"ALLOW","provenance":"REPORTED"}]}`,
		"Bearer "+srv.ControlToken())
	if code != http.StatusBadRequest {
		t.Fatalf("provenance field in decision: code=%d, want 400", code)
	}
}

func TestDecisionsInvalidVerdictIs400(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	code := postRawAuth(t, ts.URL+"/v1/sessions/"+sid+"/decisions",
		`{"decisions":[{"decision_id":"d1","verdict":"MAYBE"}]}`, "Bearer "+srv.ControlToken())
	if code != http.StatusBadRequest {
		t.Fatalf("invalid verdict: code=%d, want 400", code)
	}
}

func TestClientPublishDecisionsEndToEnd(t *testing.T) {
	srv, _, c := newTestServer(t)
	c.WithToken(srv.ControlToken())
	ctx := context.Background()
	sid, _ := c.RegisterSession(ctx, "x", nil)
	acc, dup, err := c.PublishDecisions(ctx, sid, []DecisionEvent{
		{DecisionID: "d1", Verdict: VerdictReject, Scope: "XYZ999", Executed: false},
		{DecisionID: "d2", Verdict: VerdictAllow, Scope: "ABC123", Executed: true, CostUSD: 0.002},
	})
	if err != nil || acc != 2 || dup != 0 {
		t.Fatalf("publish decisions: acc=%d dup=%d err=%v", acc, dup, err)
	}
	st := srv.status()
	if st.Decisions != 2 || st.Reject != 1 || st.Allow != 1 || st.Blocked != 1 || st.Executed != 1 {
		t.Fatalf("status after publish: %+v", st)
	}
}
