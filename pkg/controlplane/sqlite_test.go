package controlplane

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openTempDB(t *testing.T) (*SQLiteRegistry, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control.db")
	r, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r, path
}

// Behavioral parity with MemRegistry: the recovery story must produce the same metrics durably.
func TestSQLiteRecoveryStory(t *testing.T) {
	r, _ := openTempDB(t)
	s, _ := r.RegisterSession("x", nil)
	if err := r.StartTask(s.ID, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "Seat Agent", Description: "seat 12A"}); err != nil {
		t.Fatal(err)
	}
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictReject, AgentID: "a1", TaskID: "t1", Scope: "XYZ999", Executed: false, Reason: "over limit", CostUSD: 0.001, LatencyMs: 1.3})
	r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d2", Verdict: VerdictAllow, AgentID: "a1", TaskID: "t1", Scope: "ABC123", Executed: true, CostUSD: 0.002, LatencyMs: 9.8})
	if err := r.CompleteTask(s.ID, TaskComplete{TaskID: "t1", Outcome: TaskCompleted, Verified: true}); err != nil {
		t.Fatal(err)
	}
	d, ok := r.Agent("Seat Agent")
	if !ok {
		t.Fatal("agent not found by display name")
	}
	a := d.Summary
	if a.Reject != 1 || a.TasksFailed != 0 || a.TasksCompleted != 1 {
		t.Fatalf("blocked must not be failed: %+v", a)
	}
	if a.RecoveryEligible != 1 || a.Recoveries != 1 || a.RecoveryRate != 1.0 {
		t.Fatalf("recovery metrics: %+v", a)
	}
	if a.Executed != 1 {
		t.Fatalf("executed=%d want 1 (separate from allow)", a.Executed)
	}
	if len(d.Tasks) != 1 || !d.Tasks[0].Recovered || d.Tasks[0].Status != "completed" || !d.Tasks[0].Verified {
		t.Fatalf("task view: %+v", d.Tasks)
	}
	// timeline is ordered by the global seq: task_start, decision REJECT, decision ALLOW, task_end
	tl := d.Tasks[0].Timeline
	if len(tl) != 4 || tl[0].Kind != "task_start" || tl[1].Verdict != "REJECT" ||
		tl[2].Verdict != "ALLOW" || tl[3].Kind != "task_end" {
		t.Fatalf("timeline order wrong: %+v", tl)
	}
}

// Strict idempotency: same id + same payload = no-op; same id + different payload = ErrConflict.
func TestSQLiteStrictIdempotency(t *testing.T) {
	r, _ := openTempDB(t)
	s, _ := r.RegisterSession("x", nil)
	d := DecisionEvent{DecisionID: "d1", Verdict: VerdictAllow, AgentID: "a1", Scope: "ABC123", Executed: true}
	if _, ok, err := r.IngestDecision(s.ID, d); err != nil || !ok {
		t.Fatalf("first: ok=%v err=%v", ok, err)
	}
	// identical payload -> accepted=false, no error, no double count
	if _, ok, err := r.IngestDecision(s.ID, d); err != nil || ok {
		t.Fatalf("identical dup: ok=%v err=%v", ok, err)
	}
	// conflicting payload (same id, different verdict) -> rejected
	bad := d
	bad.Verdict = VerdictReject
	if _, _, err := r.IngestDecision(s.ID, bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting dup must be ErrConflict, got %v", err)
	}
	if snap := r.Snapshot(); snap.Decisions != 1 || snap.Allow != 1 {
		t.Fatalf("counts after idempotent+conflict: %+v", snap)
	}
	// same for events
	ev := ReportedEvent{EventID: "e1", Kind: KindToolCallObserved, AgentID: "a1", Tool: "update_seat"}
	r.Ingest(s.ID, ev)
	if _, ok, err := r.Ingest(s.ID, ev); err != nil || ok {
		t.Fatalf("event dup: ok=%v err=%v", ok, err)
	}
	ev2 := ev
	ev2.Tool = "cancel_trip"
	if _, _, err := r.Ingest(s.ID, ev2); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting event must be ErrConflict, got %v", err)
	}
}

// Restart: write, close (graceful), reopen -> identical reconstructed histories and metrics.
func TestSQLiteGracefulRestartConsistency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	r1, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r1.RegisterSession("x", nil)
	r1.StartTask(s.ID, TaskStart{TaskID: "t1", AgentID: "a1", DisplayName: "A", Description: "do"})
	r1.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictReject, AgentID: "a1", TaskID: "t1"})
	r1.IngestDecision(s.ID, DecisionEvent{DecisionID: "d2", Verdict: VerdictAllow, AgentID: "a1", TaskID: "t1", Executed: true, CostUSD: 0.5})
	r1.CompleteTask(s.ID, TaskComplete{TaskID: "t1", Outcome: TaskCompleted, Verified: true})
	before := r1.Snapshot()
	if err := r1.Close(); err != nil {
		t.Fatal(err)
	}

	r2, err := OpenSQLiteRegistry(path) // restart
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	after := r2.Snapshot()
	if before != after {
		t.Fatalf("snapshot changed across restart:\n before=%+v\n after =%+v", before, after)
	}
	d, ok := r2.Agent("a1")
	if !ok || d.Summary.Recoveries != 1 || d.Summary.TasksCompleted != 1 || len(d.Tasks) != 1 {
		t.Fatalf("agent history not reconstructed after restart: %+v", d.Summary)
	}
	// the sequence counter resumed: a new decision gets a higher ingest seq than before.
	st, _, _ := r2.IngestDecision(s.ID, DecisionEvent{DecisionID: "d3", Verdict: VerdictAllow, AgentID: "a1", TaskID: "t1"})
	if st.IngestSequence <= 3 {
		t.Fatalf("ingest seq did not resume after restart: %d", st.IngestSequence)
	}
}

// Abrupt termination: committed writes survive even without a clean Close (WAL recovery on reopen).
func TestSQLiteAbruptReopenSeesCommitted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	r1, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r1.RegisterSession("x", nil)
	for i := 0; i < 20; i++ {
		r1.IngestDecision(s.ID, DecisionEvent{DecisionID: fmt.Sprintf("d%d", i), Verdict: VerdictAllow, AgentID: "a1"})
	}
	// simulate a crash: do NOT Close r1. Open a second registry on the same file.
	r2, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if snap := r2.Snapshot(); snap.Decisions != 20 {
		t.Fatalf("committed writes lost on abrupt reopen: decisions=%d want 20", snap.Decisions)
	}
	r1.Close()
}

func TestSQLiteConcurrentIngestExactCounts(t *testing.T) {
	r, _ := openTempDB(t)
	s, _ := r.RegisterSession("x", nil)
	const g, per = 25, 40
	var wg sync.WaitGroup
	for i := 0; i < g; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < per; j++ {
				r.IngestDecision(s.ID, DecisionEvent{DecisionID: fmt.Sprintf("g%d-d%d", i, j), Verdict: VerdictAllow, AgentID: fmt.Sprintf("a%d", i)})
			}
		}(i)
	}
	wg.Wait()
	snap := r.Snapshot()
	if snap.Decisions != g*per || snap.Allow != g*per {
		t.Fatalf("decisions=%d allow=%d, want %d under concurrency", snap.Decisions, snap.Allow, g*per)
	}
	if snap.Agents != g {
		t.Fatalf("agents=%d, want %d", snap.Agents, g)
	}
}

// Benchmark: sustained ingestion from 100 concurrent simulated agents + concurrent readers.
// Reports throughput, p50/p95/p99 write latency, DB size, and WAL pages. Also asserts correctness.
func TestSQLiteBenchmark100Agents(t *testing.T) {
	if testing.Short() {
		t.Skip("skip benchmark in -short")
	}
	path := filepath.Join(t.TempDir(), "control.db")
	r, err := OpenSQLiteRegistryConfig(path, SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 200 * time.Millisecond, WALWarnFrames: 50000})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const agents, tasksPer = 100, 10 // 1000 tasks, 2000 decisions, 1000 events

	// track peak WAL during the run to show the background checkpointer keeps it bounded
	var maxWAL int64
	var wmu sync.Mutex
	stopWAL := make(chan struct{})
	go func() {
		tk := time.NewTicker(50 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopWAL:
				return
			case <-tk.C:
				if f := r.WALStats().LastWALFrames; f > maxWAL {
					wmu.Lock()
					maxWAL = f
					wmu.Unlock()
				}
			}
		}
	}()

	// a long-lived session per the benchmark; keep readers hammering concurrently.
	s, _ := r.RegisterSession("bench", nil)
	stop := make(chan struct{})
	var reads int64
	for i := 0; i < 4; i++ {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					r.Agents()
					r.Snapshot()
					atomic.AddInt64(&reads, 1)
				}
			}
		}()
	}

	var mu sync.Mutex
	lat := make([]float64, 0, agents*tasksPer*4)
	rec := func(d time.Duration) { mu.Lock(); lat = append(lat, float64(d.Microseconds())/1000.0); mu.Unlock() }

	start := time.Now()
	var wg sync.WaitGroup
	for ai := 0; ai < agents; ai++ {
		wg.Add(1)
		go func(ai int) {
			defer wg.Done()
			agentID := fmt.Sprintf("agent-%03d", ai)
			for ti := 0; ti < tasksPer; ti++ {
				taskID := fmt.Sprintf("%s-t%d", agentID, ti)
				t0 := time.Now()
				r.StartTask(s.ID, TaskStart{TaskID: taskID, AgentID: agentID, DisplayName: "Agent " + agentID, Description: "task"})
				rec(time.Since(t0))
				t0 = time.Now()
				r.Ingest(s.ID, ReportedEvent{EventID: taskID + "-e", Kind: KindToolCallObserved, AgentID: agentID, TaskID: taskID, Tool: "act"})
				rec(time.Since(t0))
				t0 = time.Now()
				r.IngestDecision(s.ID, DecisionEvent{DecisionID: taskID + "-d1", Verdict: VerdictReject, AgentID: agentID, TaskID: taskID, Executed: false, CostUSD: 0.001, LatencyMs: 1.2})
				rec(time.Since(t0))
				t0 = time.Now()
				r.IngestDecision(s.ID, DecisionEvent{DecisionID: taskID + "-d2", Verdict: VerdictAllow, AgentID: agentID, TaskID: taskID, Executed: true, CostUSD: 0.002, LatencyMs: 8.0})
				rec(time.Since(t0))
				t0 = time.Now()
				r.CompleteTask(s.ID, TaskComplete{TaskID: taskID, Outcome: TaskCompleted, Verified: true})
				rec(time.Since(t0))
			}
		}(ai)
	}
	wg.Wait()
	elapsed := time.Since(start)
	close(stop)

	// correctness under full concurrency
	snap := r.Snapshot()
	wantTasks := uint64(agents * tasksPer)
	if snap.TasksTotal != wantTasks || snap.TasksCompleted != wantTasks || snap.Recoveries != wantTasks {
		t.Fatalf("benchmark correctness: tasks=%d completed=%d recoveries=%d want %d each",
			snap.TasksTotal, snap.TasksCompleted, snap.Recoveries, wantTasks)
	}
	if snap.Decisions != 2*wantTasks || snap.Agents != agents {
		t.Fatalf("benchmark correctness: decisions=%d agents=%d", snap.Decisions, snap.Agents)
	}

	sort.Float64s(lat)
	pct := func(p float64) float64 {
		if len(lat) == 0 {
			return 0
		}
		return lat[int(float64(len(lat)-1)*p)]
	}
	writes := len(lat)
	close(stopWAL)
	time.Sleep(50 * time.Millisecond) // let readers quiesce, then a checkpoint can reclaim
	quiet := r.Checkpoint()           // reclaim once no reader pins the WAL
	pc, _, dbBytes := r.Stats(context.Background())
	ws := r.WALStats()
	wmu.Lock()
	peak := maxWAL
	wmu.Unlock()
	t.Logf("BENCHMARK: %d agents x %d tasks | %d writes in %s = %.0f writes/sec | reads=%d",
		agents, tasksPer, writes, elapsed.Round(time.Millisecond), float64(writes)/elapsed.Seconds(), atomic.LoadInt64(&reads))
	t.Logf("WRITE LATENCY ms: p50=%.3f p95=%.3f p99=%.3f max=%.3f (non-blocking: p95/p99 unaffected by checkpointing)", pct(0.50), pct(0.95), pct(0.99), lat[len(lat)-1])
	t.Logf("CHECKPOINTS: count=%d busy=%d failures=%d last_dur=%.2fms growth_alert=%v", ws.Checkpoints, ws.Busy, ws.Failures, ws.LastDurationMs, ws.GrowthAlert)
	t.Logf("WAL: peak_frames_during_burst=%d (constant concurrent readers pin it), reclaimed_after_quiesce_remaining=%d", peak, quiet.LastRemaining)
	t.Logf("DB: pages=%d size=%.1f KiB (path %s)", pc, float64(dbBytes)/1024.0, path)
}
