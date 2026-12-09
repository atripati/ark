package controlplane

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func ev(id string, k EventKind) ReportedEvent { return ReportedEvent{EventID: id, Kind: k} }

func TestRegisterActiveInSnapshot(t *testing.T) {
	r := NewMemRegistry()
	s, err := r.RegisterSession("agentco", map[string]string{"env": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID == "" || !s.Active {
		t.Fatalf("session should be active with an id: %+v", s)
	}
	if snap := r.Snapshot(); snap.ActiveSessions != 1 {
		t.Fatalf("active sessions = %d, want 1", snap.ActiveSessions)
	}
}

func TestSessionIDsAreUniqueAndNonSequential(t *testing.T) {
	r := NewMemRegistry()
	a, _ := r.RegisterSession("x", nil)
	b, _ := r.RegisterSession("x", nil)
	if a.ID == b.ID {
		t.Fatalf("session ids must be unique: %s == %s", a.ID, b.ID)
	}
	if a.ID == "sess-1" || a.ID == "sess-0" {
		t.Fatalf("session ids must not be predictable/incremental: %s", a.ID)
	}
}

func TestIngestUniqueCount(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	for i := 0; i < 5; i++ {
		if _, ok, err := r.Ingest(s.ID, ev(fmt.Sprintf("e%d", i), KindToolCallObserved)); err != nil || !ok {
			t.Fatalf("ingest %d: ok=%v err=%v", i, ok, err)
		}
	}
	if snap := r.Snapshot(); snap.Events != 5 {
		t.Fatalf("events = %d, want 5", snap.Events)
	}
}

func TestDuplicateEventIDNotDoubleCounted(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	if _, ok, _ := r.Ingest(s.ID, ev("dup", KindAgentObserved)); !ok {
		t.Fatal("first ingest should be accepted")
	}
	_, ok, err := r.Ingest(s.ID, ev("dup", KindAgentObserved))
	if err != nil {
		t.Fatalf("duplicate should not error: %v", err)
	}
	if ok {
		t.Fatal("duplicate must not be accepted")
	}
	if snap := r.Snapshot(); snap.Events != 1 {
		t.Fatalf("events = %d, want 1 (duplicate must not inflate)", snap.Events)
	}
}

func TestHeartbeatRefreshesLastSeen(t *testing.T) {
	r := NewMemRegistry()
	clk := time.Unix(1000, 0)
	r.now = func() time.Time { return clk }
	s, _ := r.RegisterSession("x", nil)
	clk = time.Unix(1050, 0)
	if err := r.Heartbeat(s.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := r.Get(s.ID)
	if got.LastSeenUnix != 1050 {
		t.Fatalf("last seen = %d, want 1050", got.LastSeenUnix)
	}
}

func TestEndSessionInactive(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	if err := r.EndSession(s.ID); err != nil {
		t.Fatal(err)
	}
	if snap := r.Snapshot(); snap.ActiveSessions != 0 {
		t.Fatalf("active = %d, want 0 after end", snap.ActiveSessions)
	}
	// idempotent end
	if err := r.EndSession(s.ID); err != nil {
		t.Fatalf("second end should be idempotent: %v", err)
	}
	// ingest into an ended session is refused
	if _, _, err := r.Ingest(s.ID, ev("e", KindAgentObserved)); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("ingest into ended session: got %v, want ErrSessionEnded", err)
	}
}

func TestExpireTTLKeepsCumulativeEvents(t *testing.T) {
	r := NewMemRegistry()
	clk := time.Unix(1000, 0)
	r.now = func() time.Time { return clk }
	s, _ := r.RegisterSession("x", nil)
	r.Ingest(s.ID, ev("e1", KindAgentObserved))
	r.Ingest(s.ID, ev("e2", KindAgentObserved))

	// Not yet past TTL.
	clk = time.Unix(1010, 0)
	if n := r.Expire(30 * time.Second); n != 0 {
		t.Fatalf("expired %d, want 0 before TTL", n)
	}
	// Past TTL with no heartbeat.
	clk = time.Unix(1100, 0)
	if n := r.Expire(30 * time.Second); n != 1 {
		t.Fatalf("expired %d, want 1 after TTL", n)
	}
	snap := r.Snapshot()
	if snap.ActiveSessions != 0 {
		t.Fatalf("active = %d, want 0 after expiry", snap.ActiveSessions)
	}
	if snap.Events != 2 {
		t.Fatalf("cumulative events = %d, want 2 (expiry must not reduce)", snap.Events)
	}
}

func TestIngestErrors(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	if _, _, err := r.Ingest("nope", ev("e", KindAgentObserved)); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unknown session: got %v", err)
	}
	if _, _, err := r.Ingest(s.ID, ReportedEvent{EventID: "", Kind: KindAgentObserved}); !errors.Is(err, ErrMissingEventID) {
		t.Fatalf("missing event id: got %v", err)
	}
	if _, _, err := r.Ingest(s.ID, ReportedEvent{EventID: "e", Kind: EventKind("ark_reject")}); !errors.Is(err, ErrInvalidKind) {
		t.Fatalf("invalid kind: got %v", err)
	}
}

func TestProvenanceStampedReported(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	stored, ok, err := r.Ingest(s.ID, ev("e", KindAgentObserved))
	if err != nil || !ok {
		t.Fatalf("ingest: ok=%v err=%v", ok, err)
	}
	if stored.Provenance != ProvenanceReported {
		t.Fatalf("provenance = %q, want REPORTED (external events can never be DERIVED)", stored.Provenance)
	}
}

func TestIngestSequenceMonotonicAndTimestampsDistinct(t *testing.T) {
	r := NewMemRegistry()
	clk := time.Unix(2000, 0)
	r.now = func() time.Time { return clk }
	s, _ := r.RegisterSession("x", nil)

	e1, _, _ := r.Ingest(s.ID, ReportedEvent{EventID: "e1", Kind: KindAgentObserved,
		ReportedSequence: 999, ReportedAtUnix: 111})
	clk = time.Unix(2001, 0)
	e2, _, _ := r.Ingest(s.ID, ReportedEvent{EventID: "e2", Kind: KindAgentObserved,
		ReportedSequence: 1, ReportedAtUnix: 222})

	// Server-assigned ingest sequence is the ordering truth, independent of the client's hint.
	if !(e2.IngestSequence > e1.IngestSequence) {
		t.Fatalf("ingest sequence must be monotonic: %d then %d", e1.IngestSequence, e2.IngestSequence)
	}
	if e1.ReportedSequence != 999 || e2.ReportedSequence != 1 {
		t.Fatalf("reported sequence must be retained verbatim: %d, %d", e1.ReportedSequence, e2.ReportedSequence)
	}
	// Reported timestamp is retained as metadata; ingest timestamp is the server clock — distinct.
	if e1.ReportedAtUnix != 111 || e1.IngestedAtUnix != 2000 {
		t.Fatalf("e1 timestamps: reported=%d ingested=%d, want 111/2000", e1.ReportedAtUnix, e1.IngestedAtUnix)
	}
	if e2.ReportedAtUnix != 222 || e2.IngestedAtUnix != 2001 {
		t.Fatalf("e2 timestamps: reported=%d ingested=%d, want 222/2001", e2.ReportedAtUnix, e2.IngestedAtUnix)
	}
}

func TestConcurrentIngestExactCount(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	const goroutines, per = 16, 50
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				r.Ingest(s.ID, ev(fmt.Sprintf("g%d-e%d", g, i), KindToolCallObserved))
			}
		}(g)
	}
	wg.Wait()
	if snap := r.Snapshot(); snap.Events != goroutines*per {
		t.Fatalf("events = %d, want %d under concurrency", snap.Events, goroutines*per)
	}
}

func TestConcurrentDuplicatesConvergeToOne(t *testing.T) {
	r := NewMemRegistry()
	s, _ := r.RegisterSession("x", nil)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Ingest(s.ID, ev("same-id", KindAgentObserved))
		}()
	}
	wg.Wait()
	if snap := r.Snapshot(); snap.Events != 1 {
		t.Fatalf("events = %d, want exactly 1 (concurrent same event_id)", snap.Events)
	}
}
