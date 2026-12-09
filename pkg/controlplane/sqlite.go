package controlplane

// SQLiteRegistry is the durable control-plane store: a pure-Go (modernc.org/sqlite, CGO-free) SQLite
// database in WAL mode. It implements the same Registry interface as MemRegistry, so the HTTP
// handlers, client, and CLI are unchanged. The storage dependency lives ONLY here, inside
// pkg/controlplane — never in the supervision kernel (pkg/supervise, pkg/authz) or the Python SDK.
//
// Guarantees (per the Brick #3 contract):
//   - Atomicity: each ingest writes its append-only record AND updates the agent aggregate in ONE
//     transaction (BEGIN … COMMIT), or nothing.
//   - Strict idempotency: a duplicate id with an identical payload is a no-op; a duplicate id with a
//     CONFLICTING payload is rejected (ErrConflict), never silently merged.
//   - Immutable evidence: events and decisions are append-only; no API path updates or deletes a
//     historical verdict. Task status transitions are each appended to task_transitions.
//   - Provenance: the server stamps REPORTED/DERIVED; DERIVED and task writes are token-gated at the
//     HTTP layer (unchanged). A verified completion cannot be forged because its endpoint is gated.
//   - Ordering: a single monotonic sequence (serialized by the write mutex) stamps every record, so
//     a per-agent/per-task timeline has a total order that survives restart.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion is the on-disk schema version (loud-fail on mismatch, like the authz store).
//
// Version history:
//
//	1 — prototype schema (never released).
//	2 — persists every field the ingest API accepts (event fields, evidence provider, retry,
//	    session labels) and scopes decision ids per session, matching events and MemRegistry.
const SchemaVersion = 2

// compile-time assurance the durable store satisfies the same seam as the in-memory one.
var _ Registry = (*SQLiteRegistry)(nil)

// ErrSchemaMismatch is returned when an existing database has an incompatible schema version.
var ErrSchemaMismatch = errors.New("controlplane: incompatible database schema version")

// SQLiteConfig tunes durability and checkpointing. See DURABILITY.md for the synchronous-mode
// tradeoffs; the defaults favor the experiment (speed + crash-consistency), FULL favors
// evidence-of-record (power-loss durability of the last commits).
type SQLiteConfig struct {
	Sync            string        // "NORMAL" (default) | "FULL"
	CheckpointEvery time.Duration // background PASSIVE checkpoint interval; <=0 disables the worker
	WALWarnFrames   int64         // warn when unreclaimed WAL frames persist above this (reader pinning)
}

// DefaultSQLiteConfig returns the experiment defaults.
func DefaultSQLiteConfig() SQLiteConfig {
	return SQLiteConfig{Sync: "NORMAL", CheckpointEvery: 5 * time.Second, WALWarnFrames: 10000}
}

// walMetrics accumulates checkpoint observability (requirement: WAL size, checkpoint duration,
// checkpointed vs remaining frames, busy/failures, and a persistent-growth alert).
type walMetrics struct {
	mu            sync.Mutex
	checkpoints   int64
	busy          int64
	failures      int64
	lastDuration  time.Duration
	lastWALFrames int64 // total frames in the WAL at the last checkpoint
	lastRemaining int64 // frames NOT reclaimed (e.g. pinned by a reader)
	maxWALFrames  int64
	prevRemaining int64
	growthStreak  int
	alert         bool
}

type SQLiteRegistry struct {
	db      *sql.DB
	path    string
	cfg     SQLiteConfig
	writeMu sync.Mutex // SQLite has one writer; serialize writes and the shared sequence
	seq     uint64     // monotonic global sequence, resumed from the DB on open
	now     func() time.Time

	stopCh   chan struct{}
	stopOnce sync.Once
	workerWg sync.WaitGroup
	wal      walMetrics
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS schema_meta (version INTEGER NOT NULL);

CREATE TABLE IF NOT EXISTS sessions (
  id TEXT PRIMARY KEY, source TEXT, labels TEXT, started_at INTEGER, last_seen INTEGER, ended_at INTEGER,
  active INTEGER
);

CREATE TABLE IF NOT EXISTS events (
  seq INTEGER NOT NULL, session_id TEXT, event_id TEXT, kind TEXT, agent_id TEXT, display_name TEXT,
  task_id TEXT, tool TEXT, transaction_id TEXT, reported_seq INTEGER, reported_at INTEGER,
  ingested_at INTEGER, fields TEXT, payload_hash TEXT,
  PRIMARY KEY (session_id, event_id)
);
CREATE INDEX IF NOT EXISTS idx_events_agent ON events(agent_id);
CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id);

CREATE TABLE IF NOT EXISTS decisions (
  seq INTEGER NOT NULL, session_id TEXT, decision_id TEXT, verdict TEXT, agent_id TEXT,
  display_name TEXT, task_id TEXT, tool TEXT, constraint_name TEXT, scope TEXT, transaction_id TEXT,
  proposed_fp TEXT, evidence_fp TEXT, evidence_provider TEXT, evidence_trust TEXT, executed INTEGER,
  auth_state TEXT, reason TEXT, cost_usd REAL, latency_ms REAL, retry INTEGER, reported_at INTEGER,
  ingested_at INTEGER, payload_hash TEXT,
  PRIMARY KEY (session_id, decision_id)
);
CREATE INDEX IF NOT EXISTS idx_dec_agent ON decisions(agent_id);
CREATE INDEX IF NOT EXISTS idx_dec_task ON decisions(task_id);

CREATE TABLE IF NOT EXISTS tasks (
  task_id TEXT PRIMARY KEY, agent_id TEXT, display_name TEXT, description TEXT, status TEXT,
  verified INTEGER, started_at INTEGER, ended_at INTEGER, cost_usd REAL,
  had_rejection INTEGER, allow_executed_after INTEGER, payload_hash TEXT
);
CREATE INDEX IF NOT EXISTS idx_tasks_agent ON tasks(agent_id);

CREATE TABLE IF NOT EXISTS task_transitions (
  seq INTEGER NOT NULL, task_id TEXT, status TEXT, verified INTEGER, at INTEGER, detail TEXT
);
CREATE INDEX IF NOT EXISTS idx_tt_task ON task_transitions(task_id);

CREATE TABLE IF NOT EXISTS agents (
  agent_id TEXT PRIMARY KEY, display_name TEXT, first_seen INTEGER, last_seen INTEGER,
  decisions INTEGER, allow INTEGER, reject INTEGER, req_ev INTEGER, rec_exh INTEGER, executed INTEGER,
  cost_usd REAL, latency_sum REAL, latency_n INTEGER,
  tasks_total INTEGER, tasks_completed INTEGER, tasks_failed INTEGER, tasks_abandoned INTEGER,
  recovery_eligible INTEGER, recoveries INTEGER, completed_cost_usd REAL
);
`

// OpenSQLiteRegistry opens a WAL-mode store with the default config.
func OpenSQLiteRegistry(path string) (*SQLiteRegistry, error) {
	return OpenSQLiteRegistryConfig(path, DefaultSQLiteConfig())
}

// OpenSQLiteRegistryConfig opens (creating if needed) a WAL-mode SQLite store at path with the given
// durability/checkpoint config and ensures the schema. It fails loudly on an incompatible existing
// schema (never silently reinterpreted) and starts the background PASSIVE-checkpoint worker.
func OpenSQLiteRegistryConfig(path string, cfg SQLiteConfig) (*SQLiteRegistry, error) {
	sync := "NORMAL"
	if strings.EqualFold(cfg.Sync, "FULL") {
		sync = "FULL"
	}
	// With the background checkpoint worker on, disable SQLite's size-based auto-checkpoint so
	// checkpointing is fully controlled (time-based, PASSIVE, observable) and never fires inline on a
	// writer. With the worker off, keep an auto-checkpoint backstop so the WAL cannot grow unbounded.
	autock := 0
	if cfg.CheckpointEvery <= 0 {
		autock = 1000
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"+
		"&_pragma=synchronous(%s)&_pragma=foreign_keys(ON)&_pragma=wal_autocheckpoint(%d)",
		path, sync, autock)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// WAL allows concurrent readers with a single writer; a small pool plus busy_timeout plus the
	// Go-side write mutex keeps writes serialized and reads concurrent.
	db.SetMaxOpenConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if _, err := db.Exec(sqliteSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := ensureSchemaVersion(db); err != nil {
		db.Close()
		return nil, err
	}
	r := &SQLiteRegistry{db: db, path: path, cfg: cfg, now: time.Now, stopCh: make(chan struct{})}
	if err := r.resumeSeq(); err != nil {
		db.Close()
		return nil, err
	}
	if cfg.CheckpointEvery > 0 {
		r.workerWg.Add(1)
		go r.checkpointLoop()
	}
	return r, nil
}

func ensureSchemaVersion(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_meta`).Scan(&n); err != nil {
		return fmt.Errorf("read schema_meta: %w", err)
	}
	if n == 0 {
		_, err := db.Exec(`INSERT INTO schema_meta(version) VALUES(?)`, SchemaVersion)
		return err
	}
	var v int
	if err := db.QueryRow(`SELECT version FROM schema_meta LIMIT 1`).Scan(&v); err != nil {
		return err
	}
	if v != SchemaVersion {
		return fmt.Errorf("%w: store=%d build=%d", ErrSchemaMismatch, v, SchemaVersion)
	}
	return nil
}

// resumeSeq restores the monotonic sequence as max(seq) across tables, so ordering continues
// consistently after a restart.
func (r *SQLiteRegistry) resumeSeq() error {
	var m sql.NullInt64
	err := r.db.QueryRow(`SELECT MAX(s) FROM (
		SELECT COALESCE(MAX(seq),0) s FROM events
		UNION ALL SELECT COALESCE(MAX(seq),0) FROM decisions
		UNION ALL SELECT COALESCE(MAX(seq),0) FROM task_transitions)`).Scan(&m)
	if err != nil {
		return fmt.Errorf("resume seq: %w", err)
	}
	if m.Valid {
		r.seq = uint64(m.Int64)
	}
	return nil
}

// Close performs a SAFE shutdown: it stops the checkpoint worker FIRST (so no checkpoint races the
// close), then attempts a final TRUNCATE checkpoint to fold the WAL back into the main file, handling
// a busy result gracefully (active readers) by falling back to PASSIVE, then closes the database.
func (r *SQLiteRegistry) Close() error {
	r.stopOnce.Do(func() { close(r.stopCh) })
	r.workerWg.Wait() // worker is stopped before we touch the db for shutdown

	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	var busy, logf, ck int
	if err := r.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logf, &ck); err != nil || busy == 1 {
		// readers still active -> TRUNCATE can't complete; fall back to PASSIVE and close anyway.
		// Committed data is safe in the WAL regardless; the next open recovers it.
		_, _ = r.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	}
	return r.db.Close()
}

// checkpointLoop runs a time-based PASSIVE checkpoint. PASSIVE never blocks writers (it reclaims what
// it can and returns), so sustained agent writes are not stalled by checkpointing.
func (r *SQLiteRegistry) checkpointLoop() {
	defer r.workerWg.Done()
	t := time.NewTicker(r.cfg.CheckpointEvery)
	defer t.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-t.C:
			r.checkpointOnce()
		}
	}
}

func (r *SQLiteRegistry) checkpointOnce() {
	start := time.Now()
	var busy, logFrames, ckpted int
	err := r.db.QueryRow(`PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &logFrames, &ckpted)
	dur := time.Since(start)

	r.wal.mu.Lock()
	defer r.wal.mu.Unlock()
	r.wal.checkpoints++
	r.wal.lastDuration = dur
	if err != nil {
		r.wal.failures++
		return
	}
	if busy == 1 {
		r.wal.busy++
	}
	remaining := int64(logFrames - ckpted)
	r.wal.lastWALFrames = int64(logFrames)
	r.wal.lastRemaining = remaining
	if int64(logFrames) > r.wal.maxWALFrames {
		r.wal.maxWALFrames = int64(logFrames)
	}
	// Persistent-growth alert: unreclaimed frames keep rising above the threshold across cycles —
	// the classic signature of a long-lived reader pinning the WAL.
	if remaining > r.wal.prevRemaining && remaining > r.cfg.WALWarnFrames {
		r.wal.growthStreak++
	} else {
		r.wal.growthStreak = 0
	}
	r.wal.prevRemaining = remaining
	if r.wal.growthStreak >= 3 && !r.wal.alert {
		r.wal.alert = true
		fmt.Fprintf(os.Stderr, "[ark controlplane] WARNING: WAL growth persists (%d frames unreclaimed, %.0f KiB) "+
			"— a long-lived reader may be pinning the WAL; checkpoints cannot reclaim it\n",
			remaining, float64(r.walFileBytes())/1024.0)
	}
	if remaining <= r.cfg.WALWarnFrames {
		r.wal.alert = false
	}
}

// WALStats is a snapshot of checkpoint observability for monitoring and the benchmark.
type WALStats struct {
	Checkpoints    int64   `json:"checkpoints"`
	Busy           int64   `json:"busy"`
	Failures       int64   `json:"failures"`
	LastDurationMs float64 `json:"last_duration_ms"`
	LastWALFrames  int64   `json:"last_wal_frames"`
	LastRemaining  int64   `json:"last_remaining_frames"`
	MaxWALFrames   int64   `json:"max_wal_frames"`
	WALFileBytes   int64   `json:"wal_file_bytes"`
	GrowthAlert    bool    `json:"growth_alert"`
}

func (r *SQLiteRegistry) WALStats() WALStats {
	r.wal.mu.Lock()
	defer r.wal.mu.Unlock()
	return WALStats{
		Checkpoints: r.wal.checkpoints, Busy: r.wal.busy, Failures: r.wal.failures,
		LastDurationMs: float64(r.wal.lastDuration.Microseconds()) / 1000.0,
		LastWALFrames:  r.wal.lastWALFrames, LastRemaining: r.wal.lastRemaining,
		MaxWALFrames: r.wal.maxWALFrames, WALFileBytes: r.walFileBytes(), GrowthAlert: r.wal.alert,
	}
}

// walFileBytes returns the current size of the -wal sidecar (0 if absent).
func (r *SQLiteRegistry) walFileBytes() int64 {
	fi, err := os.Stat(r.path + "-wal")
	if err != nil {
		return 0
	}
	return fi.Size()
}

// Checkpoint runs one PASSIVE checkpoint on demand (used by tests/ops) and returns the stats.
func (r *SQLiteRegistry) Checkpoint() WALStats {
	r.checkpointOnce()
	return r.WALStats()
}

// marshalStringMap encodes a string map for storage. A nil or empty map is stored as "" so an
// absent map and an empty one read back identically (both nil).
func marshalStringMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m) // map keys are emitted sorted, so the encoding is deterministic
	if err != nil {
		return ""
	}
	return string(b)
}

func unmarshalStringMap(s string) map[string]string {
	if s == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil
	}
	return m
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- session lifecycle ----

func (r *SQLiteRegistry) RegisterSession(source string, labels map[string]string) (Session, error) {
	now := r.now().Unix()
	s := Session{ID: newSessionID(), Source: source, Labels: labels, StartedAtUnix: now, LastSeenUnix: now, Active: true}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	_, err := r.db.Exec(`INSERT INTO sessions(id,source,labels,started_at,last_seen,ended_at,active) VALUES(?,?,?,?,?,0,1)`,
		s.ID, source, marshalStringMap(labels), now, now)
	if err != nil {
		return Session{}, fmt.Errorf("register session: %w", err)
	}
	return s, nil
}

func (r *SQLiteRegistry) sessionActive(id string) (bool, bool, error) { // (exists, active, err)
	var active int
	err := r.db.QueryRow(`SELECT active FROM sessions WHERE id=?`, id).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, active == 1, nil
}

func (r *SQLiteRegistry) Heartbeat(id string) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	exists, active, err := r.sessionActive(id)
	if err != nil {
		return err
	}
	if !exists {
		return ErrSessionNotFound
	}
	if !active {
		return ErrSessionEnded
	}
	_, err = r.db.Exec(`UPDATE sessions SET last_seen=? WHERE id=?`, r.now().Unix(), id)
	return err
}

func (r *SQLiteRegistry) EndSession(id string) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	exists, _, err := r.sessionActive(id)
	if err != nil {
		return err
	}
	if !exists {
		return ErrSessionNotFound
	}
	_, err = r.db.Exec(`UPDATE sessions SET active=0, ended_at=? WHERE id=? AND active=1`, r.now().Unix(), id)
	return err
}

func (r *SQLiteRegistry) touchSession(tx *sql.Tx, id string, now int64) error {
	_, err := tx.Exec(`UPDATE sessions SET last_seen=? WHERE id=?`, now, id)
	return err
}

// upsertAgent gets-or-creates an agent row and refreshes its display name + last_seen (within tx).
func (r *SQLiteRegistry) upsertAgent(tx *sql.Tx, agentID, displayName string, now int64) error {
	_, err := tx.Exec(`INSERT INTO agents(agent_id,display_name,first_seen,last_seen,
		decisions,allow,reject,req_ev,rec_exh,executed,cost_usd,latency_sum,latency_n,
		tasks_total,tasks_completed,tasks_failed,tasks_abandoned,recovery_eligible,recoveries,completed_cost_usd)
		VALUES(?,?,?,?,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0)
		ON CONFLICT(agent_id) DO UPDATE SET last_seen=excluded.last_seen,
		display_name=CASE WHEN excluded.display_name!='' THEN excluded.display_name ELSE agents.display_name END`,
		agentID, displayName, now, now)
	return err
}

// ---- event ingestion (REPORTED) ----

func (r *SQLiteRegistry) Ingest(id string, ev ReportedEvent) (StoredEvent, bool, error) {
	if ev.EventID == "" {
		return StoredEvent{}, false, ErrMissingEventID
	}
	if !validKind(ev.Kind) {
		return StoredEvent{}, false, ErrInvalidKind
	}
	agentID := agentKey(ev.AgentID, ev.DisplayName)
	hash := eventPayloadHash(agentID, ev)

	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	exists, active, err := r.sessionActive(id)
	if err != nil {
		return StoredEvent{}, false, err
	}
	if !exists {
		return StoredEvent{}, false, ErrSessionNotFound
	}
	if !active {
		return StoredEvent{}, false, ErrSessionEnded
	}
	// strict idempotency: duplicate id, same payload -> no-op; different payload -> conflict.
	var prevHash string
	err = r.db.QueryRow(`SELECT payload_hash FROM events WHERE session_id=? AND event_id=?`, id, ev.EventID).Scan(&prevHash)
	if err == nil {
		if prevHash != hash {
			return StoredEvent{}, false, ErrConflict
		}
		return StoredEvent{}, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return StoredEvent{}, false, err
	}

	tx, err := r.db.Begin()
	if err != nil {
		return StoredEvent{}, false, err
	}
	defer tx.Rollback()
	now := r.now().Unix()
	r.seq++
	seq := r.seq
	if _, err := tx.Exec(`INSERT INTO events(seq,session_id,event_id,kind,agent_id,display_name,task_id,tool,
		transaction_id,reported_seq,reported_at,ingested_at,fields,payload_hash) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		seq, id, ev.EventID, string(ev.Kind), agentID, ev.DisplayName, ev.TaskID, ev.Tool,
		ev.TransactionID, ev.ReportedSequence, ev.ReportedAtUnix, now, marshalStringMap(ev.Fields), hash); err != nil {
		r.seq-- // roll back the in-memory counter too
		return StoredEvent{}, false, err
	}
	if err := r.upsertAgent(tx, agentID, ev.DisplayName, now); err != nil {
		r.seq--
		return StoredEvent{}, false, err
	}
	if err := r.touchSession(tx, id, now); err != nil {
		r.seq--
		return StoredEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		r.seq--
		return StoredEvent{}, false, err
	}
	return StoredEvent{SessionID: id, EventID: ev.EventID, Kind: ev.Kind, AgentID: agentID,
		DisplayName: ev.DisplayName, TaskID: ev.TaskID, Tool: ev.Tool, TransactionID: ev.TransactionID,
		ReportedSequence: ev.ReportedSequence, IngestSequence: seq,
		ReportedAtUnix: ev.ReportedAtUnix, IngestedAtUnix: now, Provenance: ProvenanceReported,
		Fields: ev.Fields}, true, nil
}

// ---- decision ingestion (DERIVED) ----

func (r *SQLiteRegistry) IngestDecision(id string, d DecisionEvent) (StoredDecision, bool, error) {
	if d.DecisionID == "" {
		return StoredDecision{}, false, ErrMissingDecisionID
	}
	if !validVerdict(d.Verdict) {
		return StoredDecision{}, false, ErrInvalidVerdict
	}
	agentID := agentKey(d.AgentID, d.DisplayName)
	hash := decisionPayloadHash(agentID, d)

	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	exists, active, err := r.sessionActive(id)
	if err != nil {
		return StoredDecision{}, false, err
	}
	if !exists {
		return StoredDecision{}, false, ErrSessionNotFound
	}
	if !active {
		return StoredDecision{}, false, ErrSessionEnded
	}
	var prevHash string
	err = r.db.QueryRow(`SELECT payload_hash FROM decisions WHERE session_id=? AND decision_id=?`, id, d.DecisionID).Scan(&prevHash)
	if err == nil {
		if prevHash != hash {
			return StoredDecision{}, false, ErrConflict
		}
		return StoredDecision{}, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return StoredDecision{}, false, err
	}

	tx, err := r.db.Begin()
	if err != nil {
		return StoredDecision{}, false, err
	}
	defer tx.Rollback()
	now := r.now().Unix()
	r.seq++
	seq := r.seq
	if _, err := tx.Exec(`INSERT INTO decisions(seq,session_id,decision_id,verdict,agent_id,display_name,task_id,
		tool,constraint_name,scope,transaction_id,proposed_fp,evidence_fp,evidence_provider,evidence_trust,
		executed,auth_state,reason,cost_usd,latency_ms,retry,reported_at,ingested_at,payload_hash)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		seq, id, d.DecisionID, string(d.Verdict), agentID, d.DisplayName, d.TaskID, d.Tool, d.Constraint,
		d.Scope, d.TransactionID, d.ProposedFP, d.EvidenceFP, d.EvidenceProvider, d.EvidenceTrust,
		boolToInt(d.Executed), d.AuthState, d.Reason, d.CostUSD, d.LatencyMs, d.Retry, d.ReportedAtUnix,
		now, hash); err != nil {
		r.seq--
		return StoredDecision{}, false, err
	}
	if err := r.upsertAgent(tx, agentID, d.DisplayName, now); err != nil {
		r.seq--
		return StoredDecision{}, false, err
	}
	// update agent verdict aggregates
	col := map[Verdict]string{VerdictAllow: "allow", VerdictReject: "reject",
		VerdictRequireEvidence: "req_ev", VerdictRecoveryExhausted: "rec_exh"}[d.Verdict]
	if _, err := tx.Exec(fmt.Sprintf(`UPDATE agents SET decisions=decisions+1, %s=%s+1,
		executed=executed+?, cost_usd=cost_usd+?, latency_sum=latency_sum+?, latency_n=latency_n+?
		WHERE agent_id=?`, col, col),
		boolToInt(d.Executed), d.CostUSD, d.LatencyMs, boolToInt(d.LatencyMs > 0), agentID); err != nil {
		r.seq--
		return StoredDecision{}, false, err
	}
	// per-task recovery flags (a blocked action is not a failed task)
	if d.TaskID != "" {
		if d.Verdict != VerdictAllow {
			if _, err := tx.Exec(`UPDATE tasks SET had_rejection=1, cost_usd=cost_usd+? WHERE task_id=?`, d.CostUSD, d.TaskID); err != nil {
				r.seq--
				return StoredDecision{}, false, err
			}
		} else {
			if _, err := tx.Exec(`UPDATE tasks SET allow_executed_after=CASE WHEN had_rejection=1 AND ?=1 THEN 1 ELSE allow_executed_after END,
				cost_usd=cost_usd+? WHERE task_id=?`, boolToInt(d.Executed), d.CostUSD, d.TaskID); err != nil {
				r.seq--
				return StoredDecision{}, false, err
			}
		}
	}
	if err := r.touchSession(tx, id, now); err != nil {
		r.seq--
		return StoredDecision{}, false, err
	}
	if err := tx.Commit(); err != nil {
		r.seq--
		return StoredDecision{}, false, err
	}
	return StoredDecision{SessionID: id, DecisionID: d.DecisionID, Verdict: d.Verdict, AgentID: agentID,
		DisplayName: d.DisplayName, TaskID: d.TaskID, Tool: d.Tool, Constraint: d.Constraint, Scope: d.Scope,
		TransactionID: d.TransactionID, ProposedFP: d.ProposedFP, EvidenceFP: d.EvidenceFP,
		EvidenceProvider: d.EvidenceProvider, EvidenceTrust: d.EvidenceTrust, Executed: d.Executed,
		AuthState: d.AuthState, Reason: d.Reason, CostUSD: d.CostUSD, LatencyMs: d.LatencyMs, Retry: d.Retry,
		IngestSequence: seq, ReportedAtUnix: d.ReportedAtUnix, IngestedAtUnix: now,
		Provenance: ProvenanceDerived}, true, nil
}

// ---- task lifecycle (durable, every transition preserved) ----

func (r *SQLiteRegistry) StartTask(sessionID string, ts TaskStart) error {
	if ts.TaskID == "" {
		return ErrMissingTaskID
	}
	agentID := agentKey(ts.AgentID, ts.DisplayName)
	hash := taskPayloadHash(agentID, ts)
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	exists, active, err := r.sessionActive(sessionID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrSessionNotFound
	}
	if !active {
		return ErrSessionEnded
	}
	var prevHash string
	err = r.db.QueryRow(`SELECT payload_hash FROM tasks WHERE task_id=?`, ts.TaskID).Scan(&prevHash)
	if err == nil {
		if prevHash != hash {
			return ErrConflict
		}
		return nil // idempotent start
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := r.now().Unix()
	r.seq++
	seq := r.seq
	if _, err := tx.Exec(`INSERT INTO tasks(task_id,agent_id,display_name,description,status,verified,
		started_at,ended_at,cost_usd,had_rejection,allow_executed_after,payload_hash)
		VALUES(?,?,?,?,?,0,?,0,0,0,0,?)`,
		ts.TaskID, agentID, ts.DisplayName, ts.Description, string(TaskInProgress), now, hash); err != nil {
		r.seq--
		return err
	}
	if _, err := tx.Exec(`INSERT INTO task_transitions(seq,task_id,status,verified,at,detail) VALUES(?,?,?,0,?,?)`,
		seq, ts.TaskID, string(TaskInProgress), now, ts.Description); err != nil {
		r.seq--
		return err
	}
	if err := r.upsertAgent(tx, agentID, ts.DisplayName, now); err != nil {
		r.seq--
		return err
	}
	if _, err := tx.Exec(`UPDATE agents SET tasks_total=tasks_total+1 WHERE agent_id=?`, agentID); err != nil {
		r.seq--
		return err
	}
	if err := r.touchSession(tx, sessionID, now); err != nil {
		r.seq--
		return err
	}
	if err := tx.Commit(); err != nil {
		r.seq--
		return err
	}
	return nil
}

func (r *SQLiteRegistry) CompleteTask(sessionID string, c TaskComplete) error {
	if c.TaskID == "" {
		return ErrMissingTaskID
	}
	if !validOutcome(c.Outcome) {
		return ErrInvalidOutcome
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	exists, _, err := r.sessionActive(sessionID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrSessionNotFound
	}
	var agentID, status string
	var hadRej, allowAfter int
	var taskCost float64
	err = r.db.QueryRow(`SELECT agent_id,status,had_rejection,allow_executed_after,cost_usd FROM tasks WHERE task_id=?`,
		c.TaskID).Scan(&agentID, &status, &hadRej, &allowAfter, &taskCost)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTaskNotFound
	}
	if err != nil {
		return err
	}
	if status != string(TaskInProgress) {
		return nil // idempotent: already finalized
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := r.now().Unix()
	r.seq++
	seq := r.seq
	totalCost := taskCost + c.CostUSD
	if _, err := tx.Exec(`UPDATE tasks SET status=?, verified=?, ended_at=?, cost_usd=? WHERE task_id=?`,
		string(c.Outcome), boolToInt(c.Verified), now, totalCost, c.TaskID); err != nil {
		r.seq--
		return err
	}
	if _, err := tx.Exec(`INSERT INTO task_transitions(seq,task_id,status,verified,at,detail) VALUES(?,?,?,?,?,?)`,
		seq, c.TaskID, string(c.Outcome), boolToInt(c.Verified), now, string(c.Outcome)); err != nil {
		r.seq--
		return err
	}
	// recovery eligibility and success are task-level, orthogonal to per-action blocks.
	if _, err := tx.Exec(`UPDATE agents SET cost_usd=cost_usd+? WHERE agent_id=?`, c.CostUSD, agentID); err != nil {
		r.seq--
		return err
	}
	if hadRej == 1 {
		if _, err := tx.Exec(`UPDATE agents SET recovery_eligible=recovery_eligible+1 WHERE agent_id=?`, agentID); err != nil {
			r.seq--
			return err
		}
	}
	switch c.Outcome {
	case TaskCompleted:
		if _, err := tx.Exec(`UPDATE agents SET tasks_completed=tasks_completed+1, completed_cost_usd=completed_cost_usd+? WHERE agent_id=?`,
			totalCost, agentID); err != nil {
			r.seq--
			return err
		}
		if hadRej == 1 && allowAfter == 1 {
			if _, err := tx.Exec(`UPDATE agents SET recoveries=recoveries+1 WHERE agent_id=?`, agentID); err != nil {
				r.seq--
				return err
			}
		}
	case TaskFailed:
		_, err = tx.Exec(`UPDATE agents SET tasks_failed=tasks_failed+1 WHERE agent_id=?`, agentID)
	case TaskAbandoned:
		_, err = tx.Exec(`UPDATE agents SET tasks_abandoned=tasks_abandoned+1 WHERE agent_id=?`, agentID)
	}
	if err != nil {
		r.seq--
		return err
	}
	if err := r.touchSession(tx, sessionID, now); err != nil {
		r.seq--
		return err
	}
	if err := tx.Commit(); err != nil {
		r.seq--
		return err
	}
	return nil
}

// ---- reads ----

func (r *SQLiteRegistry) Snapshot() StatusSnapshot {
	var s StatusSnapshot
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE active=1`).Scan(&s.ActiveSessions)
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM agents`).Scan(&s.Agents)
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&s.Events)
	_ = r.db.QueryRow(`SELECT
		COALESCE(SUM(decisions),0),COALESCE(SUM(allow),0),COALESCE(SUM(reject),0),COALESCE(SUM(req_ev),0),
		COALESCE(SUM(rec_exh),0),COALESCE(SUM(executed),0),COALESCE(SUM(tasks_total),0),
		COALESCE(SUM(tasks_completed),0),COALESCE(SUM(recoveries),0),COALESCE(SUM(cost_usd),0)
		FROM agents`).Scan(&s.Decisions, &s.Allow, &s.Reject, &s.RequireEvidence, &s.RecoveryExhausted,
		&s.Executed, &s.TasksTotal, &s.TasksCompleted, &s.Recoveries, &s.CostUSD)
	s.Blocked = s.Reject + s.RequireEvidence + s.RecoveryExhausted
	return s
}

func (r *SQLiteRegistry) scanAgent(scan func(dest ...any) error) (agentState, error) {
	var a agentState
	err := scan(&a.id, &a.displayName, &a.firstSeen, &a.lastSeen, &a.decisions, &a.allow, &a.reject,
		&a.reqEv, &a.recExh, &a.executed, &a.costUSD, &a.latencySumMs, &a.latencyN,
		&a.tasksTotal, &a.tasksCompleted, &a.tasksFailed, &a.tasksAbandoned,
		&a.recoveryEligible, &a.recoveries, &a.completedCostUSD)
	return a, err
}

const agentCols = `agent_id,display_name,first_seen,last_seen,decisions,allow,reject,req_ev,rec_exh,executed,
	cost_usd,latency_sum,latency_n,tasks_total,tasks_completed,tasks_failed,tasks_abandoned,
	recovery_eligible,recoveries,completed_cost_usd`

func (r *SQLiteRegistry) Agents() []AgentSummary {
	rows, err := r.db.Query(`SELECT ` + agentCols + ` FROM agents ORDER BY agent_id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []AgentSummary
	for rows.Next() {
		a, err := r.scanAgent(rows.Scan)
		if err != nil {
			continue
		}
		out = append(out, a.summary(r.agentActive(a.lastSeen)))
	}
	return out
}

func (r *SQLiteRegistry) Agent(ref string) (AgentDetail, bool) {
	a, ok := r.resolveAgentRow(ref)
	if !ok {
		return AgentDetail{}, false
	}
	d := AgentDetail{Summary: a.summary(r.agentActive(a.lastSeen))}
	// tasks for this agent in start order
	rows, err := r.db.Query(`SELECT task_id,description,status,verified,started_at,ended_at,cost_usd,
		had_rejection,allow_executed_after FROM tasks WHERE agent_id=? ORDER BY started_at,task_id`, a.id)
	if err != nil {
		return d, true
	}
	defer rows.Close()
	for rows.Next() {
		var tv TaskView
		var verified, hadRej, allowAfter int
		if err := rows.Scan(&tv.TaskID, &tv.Description, &tv.Status, &verified, &tv.StartedAtUnix,
			&tv.EndedAtUnix, &tv.CostUSD, &hadRej, &allowAfter); err != nil {
			continue
		}
		tv.Verified = verified == 1
		tv.HadRejection = hadRej == 1
		tv.Recovered = hadRej == 1 && allowAfter == 1
		tv.Timeline = r.taskTimeline(tv.TaskID)
		d.Tasks = append(d.Tasks, tv)
	}
	return d, true
}

func (r *SQLiteRegistry) resolveAgentRow(ref string) (agentState, bool) {
	q := `SELECT ` + agentCols + ` FROM agents WHERE agent_id=? OR agent_id=? OR lower(display_name)=lower(?) LIMIT 1`
	a, err := r.scanAgent(r.db.QueryRow(q, ref, "name:"+ref, ref).Scan)
	if err != nil {
		return agentState{}, false
	}
	return a, true
}

// taskTimeline merges this task's proposals (events), decisions, and transitions into one ordered
// history by the global seq.
func (r *SQLiteRegistry) taskTimeline(taskID string) []TimelineEntry {
	var tl []TimelineEntry
	if rows, err := r.db.Query(`SELECT seq,kind,tool,ingested_at,display_name FROM events WHERE task_id=?`, taskID); err == nil {
		for rows.Next() {
			var e TimelineEntry
			var kind string
			rows.Scan(&e.Seq, &kind, &e.Tool, &e.AtUnix, &e.Actor)
			e.Kind, e.Provenance, e.Detail = "proposal", ProvenanceReported, kind
			tl = append(tl, e)
		}
		rows.Close()
	}
	if rows, err := r.db.Query(`SELECT seq,verdict,tool,scope,reason,evidence_fp,executed,cost_usd,latency_ms,ingested_at,
		display_name FROM decisions WHERE task_id=?`, taskID); err == nil {
		for rows.Next() {
			var e TimelineEntry
			var exec int
			rows.Scan(&e.Seq, &e.Verdict, &e.Tool, &e.Scope, &e.Reason, &e.EvidenceFP, &exec, &e.CostUSD, &e.LatencyMs,
				&e.AtUnix, &e.Actor)
			e.Kind, e.Provenance, e.Executed = "decision", ProvenanceDerived, exec == 1
			tl = append(tl, e)
		}
		rows.Close()
	}
	if rows, err := r.db.Query(`SELECT seq,status,verified,at,detail FROM task_transitions WHERE task_id=?`, taskID); err == nil {
		for rows.Next() {
			var e TimelineEntry
			var verified int
			var status string
			rows.Scan(&e.Seq, &status, &verified, &e.AtUnix, &e.Detail)
			if status == string(TaskInProgress) {
				e.Kind = "task_start"
			} else {
				e.Kind = "task_end"
			}
			e.Verified = verified == 1
			tl = append(tl, e)
		}
		rows.Close()
	}
	// order by the global sequence
	for i := 1; i < len(tl); i++ {
		for j := i; j > 0 && tl[j-1].Seq > tl[j].Seq; j-- {
			tl[j-1], tl[j] = tl[j], tl[j-1]
		}
	}
	return tl
}

func (r *SQLiteRegistry) Expire(ttl time.Duration) int {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	cutoff := r.now().Add(-ttl).Unix()
	res, err := r.db.Exec(`UPDATE sessions SET active=0, ended_at=? WHERE active=1 AND last_seen<?`, r.now().Unix(), cutoff)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

func (r *SQLiteRegistry) agentActive(lastSeen int64) bool {
	return r.now().Unix()-lastSeen <= int64(DefaultSessionTTL/time.Second)
}

// Stats reports WAL/database operational facts for the benchmark + monitoring.
func (r *SQLiteRegistry) Stats(ctx context.Context) (pageCount, walPages int64, dbBytes int64) {
	var pc, ps, wal int64
	_ = r.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pc)
	_ = r.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&ps)
	_ = r.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).Scan(new(int), &wal, new(int))
	return pc, wal, pc * ps
}
