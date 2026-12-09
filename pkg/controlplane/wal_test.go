package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openCfgDB(t *testing.T, cfg SQLiteConfig) *SQLiteRegistry {
	t.Helper()
	r, err := OpenSQLiteRegistryConfig(filepath.Join(t.TempDir(), "control.db"), cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func writeDecisions(r *SQLiteRegistry, sid string, n int, prefix string) {
	for i := 0; i < n; i++ {
		r.IngestDecision(sid, DecisionEvent{DecisionID: fmt.Sprintf("%s-%d", prefix, i), Verdict: VerdictAllow, AgentID: "a1"})
	}
}

// Checkpointing reclaims the WAL when no reader is pinning it.
func TestWALCheckpointReclaims(t *testing.T) {
	r := openCfgDB(t, SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 0, WALWarnFrames: 10000}) // manual checkpoints
	s, _ := r.RegisterSession("x", nil)
	writeDecisions(r, s.ID, 500, "d")
	ws := r.Checkpoint()
	if ws.Checkpoints == 0 {
		t.Fatal("no checkpoint recorded")
	}
	if ws.LastRemaining != 0 {
		t.Fatalf("with no reader, checkpoint should reclaim all frames; remaining=%d", ws.LastRemaining)
	}
}

// The key failure mode: a long-lived reader pins the WAL so checkpoints cannot reclaim it; once the
// reader releases, the next checkpoint reclaims. This is what the growth alert is for.
func TestWALLongLivedReaderPinsWAL(t *testing.T) {
	r := openCfgDB(t, SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 0, WALWarnFrames: 1})
	s, _ := r.RegisterSession("x", nil)
	writeDecisions(r, s.ID, 50, "seed") // seed some frames
	r.Checkpoint()                      // reclaim the seed

	// open a long-lived read snapshot BEFORE the next writes (same db, separate connection)
	ctx := context.Background()
	reader, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var c int
	reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions`).Scan(&c) // establish the snapshot

	// writes after the snapshot cannot be reclaimed while the reader is open
	writeDecisions(r, s.ID, 300, "pin")
	pinned := r.Checkpoint()
	if pinned.LastRemaining == 0 {
		t.Fatalf("a long-lived reader must pin WAL frames; remaining=%d", pinned.LastRemaining)
	}

	// release the reader -> next checkpoint reclaims
	reader.Rollback()
	released := r.Checkpoint()
	if released.LastRemaining != 0 {
		t.Fatalf("after reader release, checkpoint should reclaim; remaining=%d", released.LastRemaining)
	}
	// data is intact throughout
	if snap := r.Snapshot(); snap.Decisions != 350 {
		t.Fatalf("decisions=%d want 350", snap.Decisions)
	}
}

func TestWALSyncModeConfigurable(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int
	}{{"NORMAL", 1}, {"FULL", 2}} {
		r := openCfgDB(t, SQLiteConfig{Sync: tc.mode, CheckpointEvery: 0})
		var sync int
		if err := r.db.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil {
			t.Fatal(err)
		}
		if sync != tc.want {
			t.Fatalf("sync=%s: PRAGMA synchronous=%d, want %d", tc.mode, sync, tc.want)
		}
		// writes work in both modes
		s, _ := r.RegisterSession("x", nil)
		if _, ok, err := r.IngestDecision(s.ID, DecisionEvent{DecisionID: "d1", Verdict: VerdictAllow, AgentID: "a"}); err != nil || !ok {
			t.Fatalf("%s write: ok=%v err=%v", tc.mode, ok, err)
		}
	}
}

// Concurrent writes with the background checkpoint worker running must stay correct.
func TestWALConcurrentWritesWithWorker(t *testing.T) {
	r := openCfgDB(t, SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 20 * time.Millisecond, WALWarnFrames: 100000})
	s, _ := r.RegisterSession("x", nil)
	const g, per = 16, 50
	var wg sync.WaitGroup
	for i := 0; i < g; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < per; j++ {
				r.IngestDecision(s.ID, DecisionEvent{DecisionID: fmt.Sprintf("g%d-%d", i, j), Verdict: VerdictAllow, AgentID: fmt.Sprintf("a%d", i)})
			}
		}(i)
	}
	wg.Wait()
	time.Sleep(60 * time.Millisecond) // let a couple of checkpoints run
	if snap := r.Snapshot(); snap.Decisions != g*per {
		t.Fatalf("decisions=%d want %d", snap.Decisions, g*per)
	}
	if ws := r.WALStats(); ws.Checkpoints == 0 {
		t.Fatal("background checkpoint worker did not run")
	}
}

// Safe shutdown must not hang or hard-fail even with an active reader holding the WAL (TRUNCATE
// returns busy -> fall back to PASSIVE -> close). The checkpoint worker is stopped before close.
func TestWALSafeShutdownWithActiveReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	r, err := OpenSQLiteRegistryConfig(path, SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r.RegisterSession("x", nil)
	writeDecisions(r, s.ID, 100, "d")
	// hold a reader open
	reader, _ := r.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	var c int
	reader.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM decisions`).Scan(&c)

	done := make(chan error, 1)
	go func() { done <- r.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close with active reader should be graceful, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close hung with an active reader")
	}
	reader.Rollback()

	// committed data survived the busy shutdown
	r2, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if snap := r2.Snapshot(); snap.Decisions != 100 {
		t.Fatalf("decisions after busy shutdown=%d want 100", snap.Decisions)
	}
}

// Crash recovery during checkpoint activity: writes committed while the worker is checkpointing
// survive an abrupt reopen (no clean Close).
func TestWALCrashDuringCheckpointActivity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.db")
	r1, err := OpenSQLiteRegistryConfig(path, SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r1.RegisterSession("x", nil)
	// write while the checkpoint worker is actively running
	for i := 0; i < 400; i++ {
		r1.IngestDecision(s.ID, DecisionEvent{DecisionID: fmt.Sprintf("d%d", i), Verdict: VerdictAllow, AgentID: "a1"})
	}
	// abrupt: do NOT close r1; open a new handle (recovers committed WAL frames)
	r2, err := OpenSQLiteRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if snap := r2.Snapshot(); snap.Decisions != 400 {
		t.Fatalf("committed-during-checkpoint writes lost: decisions=%d want 400", snap.Decisions)
	}
	r1.Close()
}
