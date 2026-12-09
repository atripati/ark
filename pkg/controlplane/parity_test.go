package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
)

// The in-memory and SQLite registries implement one contract. These tests run the same assertions
// against both, so a behaviour that only one backend has is a test failure rather than a surprise
// discovered when an operator turns durability on.

func eachRegistry(t *testing.T, fn func(t *testing.T, r Registry)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { fn(t, NewMemRegistry()) })
	t.Run("sqlite", func(t *testing.T) {
		r, _ := openTempDB(t)
		fn(t, r)
	})
}

func mustSession(t *testing.T, r Registry) string {
	t.Helper()
	s, err := r.RegisterSession("test", map[string]string{"env": "ci"})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return s.ID
}

func fullDecision(id string) DecisionEvent {
	return DecisionEvent{
		DecisionID: id, Verdict: VerdictReject, AgentID: "a1", DisplayName: "Refund Agent", TaskID: "t1",
		Tool: "refund", Constraint: "threshold", Scope: "cust-7", TransactionID: "txn-1",
		ProposedFP: "pfp", EvidenceFP: "efp", EvidenceProvider: "billing", EvidenceTrust: "TRUSTED_PROVIDER",
		Executed: false, AuthState: "", Reason: "over limit", CostUSD: 0.002, LatencyMs: 1.5, Retry: 1,
	}
}

func TestParity_IdenticalResendIsNoOp(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		ev := ReportedEvent{EventID: "e1", Kind: KindToolCallObserved, AgentID: "a1", Tool: "refund",
			Fields: map[string]string{"target": "billing"}}
		for i := 0; i < 2; i++ {
			if _, _, err := r.Ingest(sid, ev); err != nil {
				t.Fatalf("event send %d: %v", i, err)
			}
			if _, _, err := r.IngestDecision(sid, fullDecision("d1")); err != nil {
				t.Fatalf("decision send %d: %v", i, err)
			}
		}
		if snap := r.Snapshot(); snap.Events != 1 || snap.Decisions != 1 {
			t.Fatalf("events=%d decisions=%d after an identical resend, want 1 and 1", snap.Events, snap.Decisions)
		}
	})
}

// Every semantic field takes part in the conflict check. Before this, a re-sent decision that
// differed only in its evidence trust level or authorization state was accepted as a "duplicate"
// and the disagreement vanished.
func TestParity_ConflictingDecisionIsRejected(t *testing.T) {
	mutations := map[string]func(*DecisionEvent){
		"verdict":           func(d *DecisionEvent) { d.Verdict = VerdictAllow },
		"evidence_trust":    func(d *DecisionEvent) { d.EvidenceTrust = "AGENT_SUPPLIED" },
		"evidence_provider": func(d *DecisionEvent) { d.EvidenceProvider = "other" },
		"auth_state":        func(d *DecisionEvent) { d.AuthState = "CONSUMED" },
		"executed":          func(d *DecisionEvent) { d.Executed = true },
		"retry":             func(d *DecisionEvent) { d.Retry = 2 },
		"reason":            func(d *DecisionEvent) { d.Reason = "different" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			eachRegistry(t, func(t *testing.T, r Registry) {
				sid := mustSession(t, r)
				if _, ok, err := r.IngestDecision(sid, fullDecision("d1")); err != nil || !ok {
					t.Fatalf("first send: ok=%v err=%v", ok, err)
				}
				changed := fullDecision("d1")
				mutate(&changed)
				if _, _, err := r.IngestDecision(sid, changed); !errors.Is(err, ErrConflict) {
					t.Fatalf("resend with a different %s: err=%v, want ErrConflict", name, err)
				}
				if snap := r.Snapshot(); snap.Decisions != 1 || snap.Reject != 1 {
					t.Fatalf("decisions=%d reject=%d after a refused conflict, want the original only",
						snap.Decisions, snap.Reject)
				}
			})
		})
	}
}

func TestParity_ConflictingEventIsRejected(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		ev := ReportedEvent{EventID: "e1", Kind: KindHandoffObserved, AgentID: "a1",
			Fields: map[string]string{"target": "Seat Agent"}}
		if _, ok, err := r.Ingest(sid, ev); err != nil || !ok {
			t.Fatalf("first send: ok=%v err=%v", ok, err)
		}
		ev.Fields = map[string]string{"target": "Refund Agent"}
		if _, _, err := r.Ingest(sid, ev); !errors.Is(err, ErrConflict) {
			t.Fatalf("resend with different fields: err=%v, want ErrConflict", err)
		}
	})
}

func TestParity_ConflictingTaskStartIsRejected(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		first := TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "Seat Agent", Description: "seat 12A"}
		if err := r.StartTask(sid, first); err != nil {
			t.Fatalf("start: %v", err)
		}
		if err := r.StartTask(sid, first); err != nil {
			t.Fatalf("identical restart must be a no-op, got %v", err)
		}
		// Another agent claiming the same task id must not be silently folded into a1's task.
		other := TaskStart{TaskID: "t1", AgentID: "a2", DisplayName: "Refund Agent", Description: "refund"}
		if err := r.StartTask(sid, other); !errors.Is(err, ErrConflict) {
			t.Fatalf("task id reused by another agent: err=%v, want ErrConflict", err)
		}
		if snap := r.Snapshot(); snap.TasksTotal != 1 {
			t.Fatalf("tasks_total=%d, want 1", snap.TasksTotal)
		}
	})
}

// Decision ids are scoped to their session, like event ids. Two agent sessions that each number
// their decisions from "d1" must both be recorded.
func TestParity_DecisionIDsAreScopedPerSession(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		s1, s2 := mustSession(t, r), mustSession(t, r)
		d1 := fullDecision("d1")
		d2 := fullDecision("d1")
		d2.AgentID, d2.DisplayName, d2.Verdict = "a2", "Seat Agent", VerdictAllow
		if _, ok, err := r.IngestDecision(s1, d1); err != nil || !ok {
			t.Fatalf("session 1: ok=%v err=%v", ok, err)
		}
		if _, ok, err := r.IngestDecision(s2, d2); err != nil || !ok {
			t.Fatalf("session 2 reusing id d1: ok=%v err=%v, want accepted", ok, err)
		}
		if snap := r.Snapshot(); snap.Decisions != 2 || snap.Reject != 1 || snap.Allow != 1 {
			t.Fatalf("decisions=%d reject=%d allow=%d, want 2/1/1", snap.Decisions, snap.Reject, snap.Allow)
		}
	})
}

func TestParity_StoredDecisionCarriesEveryField(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		in := fullDecision("d1")
		got, ok, err := r.IngestDecision(sid, in)
		if err != nil || !ok {
			t.Fatalf("ingest: ok=%v err=%v", ok, err)
		}
		if got.EvidenceProvider != in.EvidenceProvider || got.Retry != in.Retry ||
			got.EvidenceTrust != in.EvidenceTrust || got.Constraint != in.Constraint ||
			got.TransactionID != in.TransactionID || got.ProposedFP != in.ProposedFP ||
			got.EvidenceFP != in.EvidenceFP || got.Provenance != ProvenanceDerived {
			t.Fatalf("stored decision lost fields: %+v", got)
		}
	})
}

func TestParity_TimelineNamesTheActor(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		if err := r.StartTask(sid, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "Refund Agent", Description: "refund"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := r.Ingest(sid, ReportedEvent{EventID: "e1", Kind: KindToolCallObserved, AgentID: "a1",
			DisplayName: "Refund Agent", TaskID: "t1", Tool: "refund"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := r.IngestDecision(sid, fullDecision("d1")); err != nil {
			t.Fatal(err)
		}
		d, ok := r.Agent("a1")
		if !ok || len(d.Tasks) != 1 {
			t.Fatalf("agent detail: ok=%v tasks=%d", ok, len(d.Tasks))
		}
		seen := map[string]bool{}
		for _, e := range d.Tasks[0].Timeline {
			if e.Kind == "proposal" || e.Kind == "decision" {
				seen[e.Kind] = true
				if e.Actor != "Refund Agent" {
					t.Errorf("%s entry has actor %q, want the agent's display name", e.Kind, e.Actor)
				}
			}
		}
		if !seen["proposal"] || !seen["decision"] {
			t.Fatalf("timeline missing entries: %v", seen)
		}
	})
}

// ---- durability: what the API accepts must be what the database holds ----

func TestSQLitePersistsEveryAcceptedField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	r, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r.RegisterSession("agentco", map[string]string{"env": "prod", "team": "payments"})
	if _, _, err := r.Ingest(s.ID, ReportedEvent{EventID: "e1", Kind: KindHandoffObserved, AgentID: "a1",
		Fields: map[string]string{"target": "Seat Agent"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.IngestDecision(s.ID, fullDecision("d1")); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	// Read it back from a fresh handle, as an auditor would after a restart.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var labels, fields, provider string
	var retry int
	if err := db.QueryRow(`SELECT labels FROM sessions WHERE id=?`, s.ID).Scan(&labels); err != nil {
		t.Fatal(err)
	}
	if got := unmarshalStringMap(labels); got["env"] != "prod" || got["team"] != "payments" {
		t.Errorf("session labels not persisted: %q", labels)
	}
	if err := db.QueryRow(`SELECT fields FROM events WHERE event_id='e1'`).Scan(&fields); err != nil {
		t.Fatal(err)
	}
	if got := unmarshalStringMap(fields); got["target"] != "Seat Agent" {
		t.Errorf("event fields not persisted: %q", fields)
	}
	if err := db.QueryRow(`SELECT evidence_provider, retry FROM decisions WHERE decision_id='d1'`).Scan(&provider, &retry); err != nil {
		t.Fatal(err)
	}
	if provider != "billing" || retry != 1 {
		t.Errorf("decision provider/retry not persisted: provider=%q retry=%d", provider, retry)
	}
}

// A conflict must still be detected after a restart: the hash lives in the database, not in memory.
func TestSQLiteConflictDetectedAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	r, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r.RegisterSession("x", nil)
	if _, _, err := r.IngestDecision(s.ID, fullDecision("d1")); err != nil {
		t.Fatal(err)
	}
	r.Close()

	r2, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	changed := fullDecision("d1")
	changed.EvidenceTrust = "AGENT_SUPPLIED"
	if _, _, err := r2.IngestDecision(s.ID, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict after restart: err=%v, want ErrConflict", err)
	}
}

// A database written by an older schema must be refused, never reinterpreted.
func TestSQLiteRefusesOlderSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_meta (version INTEGER NOT NULL); INSERT INTO schema_meta VALUES (1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if _, err := OpenSQLiteRegistry(path); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("opening a v1 database: err=%v, want ErrSchemaMismatch", err)
	}
}

// ---- HTTP ----

func TestHTTPConflictingDecisionIs409(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	url := ts.URL + "/v1/sessions/" + sid + "/decisions"
	auth := "Bearer " + srv.ControlToken()

	if code := postRawAuth(t, url, `{"decisions":[{"decision_id":"d1","verdict":"REJECT"}]}`, auth); code != http.StatusOK {
		t.Fatalf("first send: code=%d, want 200", code)
	}
	if code := postRawAuth(t, url, `{"decisions":[{"decision_id":"d1","verdict":"ALLOW"}]}`, auth); code != http.StatusConflict {
		t.Fatalf("same id, different verdict: code=%d, want 409", code)
	}
	if st := srv.status(); st.Decisions != 1 || st.Reject != 1 || st.Allow != 0 {
		t.Fatalf("decisions=%d reject=%d allow=%d: the conflicting ALLOW must not be counted",
			st.Decisions, st.Reject, st.Allow)
	}
}

func TestHTTPConflictingEventIs409(t *testing.T) {
	_, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	url := ts.URL + "/v1/sessions/" + sid + "/events"
	if code := postRaw(t, url, `{"events":[{"event_id":"e1","kind":"tool_call_observed","tool":"refund"}]}`); code != http.StatusOK {
		t.Fatalf("first send: code=%d, want 200", code)
	}
	if code := postRaw(t, url, `{"events":[{"event_id":"e1","kind":"tool_call_observed","tool":"delete"}]}`); code != http.StatusConflict {
		t.Fatalf("same id, different tool: code=%d, want 409", code)
	}
}

// ---- network exposure ----

func TestValidateLoopbackAddr(t *testing.T) {
	allowed := []string{"127.0.0.1:7420", "localhost:7420", "[::1]:7420", "127.0.0.2:9000"}
	for _, a := range allowed {
		if err := ValidateLoopbackAddr(a); err != nil {
			t.Errorf("%q should be allowed, got %v", a, err)
		}
	}
	refused := []string{"0.0.0.0:7420", ":7420", "[::]:7420", "192.168.1.10:7420", "10.0.0.5:7420", "example.com:7420"}
	for _, a := range refused {
		if err := ValidateLoopbackAddr(a); !errors.Is(err, ErrNotLoopback) {
			t.Errorf("%q must be refused with ErrNotLoopback, got %v", a, err)
		}
	}
	if err := ValidateLoopbackAddr("no-port"); err == nil {
		t.Error("an address without a port must be rejected")
	}
}

func TestServeRefusesNonLoopback(t *testing.T) {
	if err := NewServer("test").Serve("0.0.0.0:0"); !errors.Is(err, ErrNotLoopback) {
		t.Fatalf("Serve on 0.0.0.0: err=%v, want ErrNotLoopback", err)
	}
}

// Spend reported when a task ends (cost not attached to any decision, typically model calls) is
// real spend: it must reach the agent and fleet totals on both backends, whatever the outcome.
func TestParity_CompletionCostCountsTowardAgentAndFleet(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		for _, tc := range []struct {
			task    string
			outcome TaskOutcome
		}{{"t-ok", TaskCompleted}, {"t-bad", TaskFailed}} {
			if err := r.StartTask(sid, TaskStart{TaskID: tc.task, AgentID: "a1", DisplayName: "A"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := r.IngestDecision(sid, DecisionEvent{DecisionID: "d-" + tc.task, Verdict: VerdictAllow,
				AgentID: "a1", DisplayName: "A", TaskID: tc.task, Executed: true, CostUSD: 0.25}); err != nil {
				t.Fatal(err)
			}
			if err := r.CompleteTask(sid, TaskComplete{TaskID: tc.task, Outcome: tc.outcome, CostUSD: 1.0}); err != nil {
				t.Fatal(err)
			}
			// finalizing twice must not count the spend twice
			if err := r.CompleteTask(sid, TaskComplete{TaskID: tc.task, Outcome: tc.outcome, CostUSD: 1.0}); err != nil {
				t.Fatal(err)
			}
		}
		d, ok := r.Agent("a1")
		if !ok {
			t.Fatal("agent missing")
		}
		if got := d.Summary.CostUSD; got < 2.4999 || got > 2.5001 {
			t.Fatalf("agent cost = %v, want 2.5 (two tasks, each 0.25 decision + 1.0 at completion)", got)
		}
		if got := d.Summary.CompletedCostUSD; got < 1.2499 || got > 1.2501 {
			t.Fatalf("completed-task cost = %v, want 1.25 (the failed task is excluded)", got)
		}
		if got := r.Snapshot().CostUSD; got < 2.4999 || got > 2.5001 {
			t.Fatalf("fleet cost = %v, want 2.5", got)
		}
	})
}

func TestParity_ModelCallObservationIsAccepted(t *testing.T) {
	eachRegistry(t, func(t *testing.T, r Registry) {
		sid := mustSession(t, r)
		ev := ReportedEvent{EventID: "e1", Kind: KindModelCallObserved, AgentID: "a1",
			Fields: map[string]string{"model": "m", "input_tokens": "10"}}
		st, fresh, err := r.Ingest(sid, ev)
		if err != nil || !fresh {
			t.Fatalf("model_call_observed must be a valid observation: fresh=%v err=%v", fresh, err)
		}
		if st.Provenance != ProvenanceReported || st.Fields["model"] != "m" {
			t.Fatalf("stored event: %+v", st)
		}
	})
}
