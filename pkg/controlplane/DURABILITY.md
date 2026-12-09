# ARK control-plane storage — durability & WAL operations

The live control plane persists observations, ARK verdicts, and task outcomes in an embedded
**SQLite** database (pure-Go `modernc.org/sqlite`, `CGO_ENABLED=0`) in **WAL mode**. This document
states exactly what is and is not guaranteed. It is deliberately honest: durable storage reduces
risk, it does not make evidence immune to every hardware or filesystem failure.

Scope: this applies **only to the control plane** (`pkg/controlplane`). ARK's supervision kernel
(`pkg/supervise`, `pkg/authz`) and the Python SDK take no storage dependency.

## What is guaranteed

- **Atomicity.** Each ingest writes its append-only record (event / decision / task transition) *and*
  updates the agent aggregate in a single transaction. It commits together or not at all. The
  in-memory sequence counter is rolled back with a failed transaction.
- **Crash consistency.** After an application crash or abrupt process termination, re-opening the
  database recovers all *committed* transactions from the WAL; a partially-written (uncommitted)
  transaction is rolled back. The database is never left half-applied or corrupt. (Tested:
  graceful-restart, abrupt-reopen, and crash-during-checkpoint recovery.)
- **Immutable evidence.** Events and decisions are append-only; no API path updates or deletes a
  historical verdict. Every task status change is appended to `task_transitions`.
- **Strict idempotency.** A duplicate id with an identical payload is a no-op; a duplicate id with a
  *conflicting* payload is rejected (`ErrConflict`) — never silently merged.

## synchronous modes — the real tradeoff

Set via `ARK_CONTROL_SYNC` (default `NORMAL`):

| mode | fsync behaviour (WAL) | survives app crash | survives **power loss / OS crash** | cost |
|---|---|---|---|---|
| `NORMAL` (default) | WAL is fsync'd at **checkpoint**, not on every commit | **yes** | **the most recent commits may be lost** (those not yet fsync'd), but the DB stays consistent | fast |
| `FULL` | WAL is fsync'd on **every commit** | yes | **yes** — committed transactions survive power loss | slower (an fsync per commit) |

Guidance:
- **`NORMAL`** for the reliability *experiment* (speed, and a mid-run power loss only risks the last
  few writes, not integrity).
- **`FULL`** for *evidence-of-record* that must survive a power loss or OS crash — e.g. an audit a
  partner or auditor relies on.

**Honest limit:** even `FULL` is only as durable as the hardware and filesystem honoring `fsync`.
A disk with a lying write cache, a networked filesystem with weak `fsync`/locking semantics, or
filesystem-level corruption can still lose or damage data. ARK issues the syncs; it cannot guarantee
the storage layer obeys them. (This mirrors the authz store's documented fsync assumption.) Run the
durable store on a **local** disk; it is not supported on NFS/SMB.

## Checkpointing (WAL → main database file)

A single **background worker** runs `PRAGMA wal_checkpoint(PASSIVE)` on an interval
(`ARK_CONTROL_CHECKPOINT`, default `5s`). PASSIVE is chosen deliberately: it **never blocks active
agent writes** — it reclaims what it can and returns. `TRUNCATE` (which can wait) is used only at a
clean shutdown.

**Observability** (via `WALStats()` and logged at shutdown): checkpoint count, busy results,
failures, last duration, last/peak WAL frames, unreclaimed (remaining) frames, and a persistent-
growth **alert**.

**Known behaviour — readers pin the WAL.** A WAL checkpoint can only reclaim frames older than the
oldest *open read snapshot*. Under **sustained concurrent reads** (e.g. a dashboard polling plus many
`ark agents` calls), there is almost always an in-flight reader, so PASSIVE checkpoints reclaim little
and the **WAL grows during the burst**; it is reclaimed once reads quiesce and folded back on
shutdown. A **long-lived** reader that never closes its transaction will pin the WAL indefinitely —
the growth alert fires when unreclaimed frames persist above `WALWarnFrames`. Mitigations if WAL size
matters under constant reads: keep read transactions short, lower read concurrency, or schedule a
brief `RESTART`/`TRUNCATE` checkpoint during a read-quiet window. (Measured: checkpointing is
non-blocking — p95/p99 write latency is unchanged with the worker on — but peak WAL under 100 writers
+ 4 constant readers stayed high until reads paused.)

## Safe shutdown

`Close()` (and `ark serve` on SIGINT/SIGTERM) **stops the checkpoint worker first**, then attempts a
final `TRUNCATE` checkpoint to fold the WAL into the main file. If readers are still active the
TRUNCATE returns *busy* (within `busy_timeout`); the store falls back to a PASSIVE checkpoint and
closes anyway — committed data is safe in the WAL and recovered on the next open. Shutdown therefore
never hangs; with a stuck long-lived reader it waits at most `busy_timeout` (5s) before closing.

## Configuration

| env var | default | meaning |
|---|---|---|
| `ARK_CONTROL_DB` | unset (in-memory) | path to the durable SQLite file; unset = in-memory (lost on exit) |
| `ARK_CONTROL_SYNC` | `NORMAL` | `NORMAL` or `FULL` (see the table above) |
| `ARK_CONTROL_CHECKPOINT` | `5s` | background PASSIVE checkpoint interval (Go duration) |

Inspect the database directly anytime, read-only, with the `sqlite3` CLI:
`sqlite3 <path> "SELECT agent_id, tasks_completed, recoveries FROM agents;"`.
