# ARK live control plane (experimental)

The control plane is the fleet view: one local server that agent integrations report into, and a
set of commands that answer, per agent, what it is doing, what ARK allowed or rejected and why,
whether it recovered after a rejection, whether it finished its task, and what it cost.

**Status: experimental and unreleased.** The server (`ark serve`) is not part of the
`ark-agent-runtime` wheel; build it from this repository. The Python SDK reports into it from this
branch onward (see "Reporting from the Python SDK"); the wheels published on PyPI so far
(up to 0.1.0rc2) do not. The wire format and the database schema may change without a migration
path until this notice is removed.

It performs **no supervision**. ALLOW / REJECT decisions are made by the kernel (`pkg/supervise`,
`pkg/authz`). If this server is down, slow, or wrong, no verdict changes.

## Commands

```bash
ark serve                 # start the server (foreground)
ark status                # fleet totals
ark agents                # one row per agent: tasks, rejections, recoveries, completion, cost
ark agent "<name-or-id>"  # one agent's tasks with the full decision timeline
ark demo-session          # publish a small scripted session, to see the commands work
```

Try it in two terminals:

```bash
# terminal 1
export ARK_CONTROL_TOKEN=choose-a-secret
ark serve

# terminal 2
export ARK_CONTROL_TOKEN=choose-a-secret
ark demo-session          # leave running; Ctrl+C ends the session
ark agents
ark agent "Seat Booking Agent"
```

## Reporting from the Python SDK

Point the SDK at a running server with the same two variables and name the agent on the trace:

```bash
export ARK_CONTROL_ADDR=127.0.0.1:7420
export ARK_CONTROL_TOKEN=choose-a-secret
```

```python
from ark import ARK

ark = ARK(supervision="experimental")
with ark.trace("book the 2nd-cheapest direct flight",
               agent="booker-7", agent_name="Flight Booker") as run:
    verdict = run.check(...)        # unchanged
    ...
print(run.control_plane)            # {'enabled': True, 'sent': 5, 'dropped': 0, 'complete': True, ...}
```

Each trace becomes one task of that agent. What is published, and when:

| from the trace | published as | when |
|---|---|---|
| the trace opening | task start (task id = run id) | at start |
| `check()` that did not ALLOW | DERIVED decision, with the reason | immediately |
| `check()` that returned ALLOW | DERIVED decision, with executed yes/no | when `record(of=...)` reports execution, otherwise when the trace ends |
| `record()` with no `of=` | REPORTED event (`tool_call_observed` / `model_call_observed`) carrying model, tokens and cost | immediately |
| the trace ending | task completion: `completed` if `success=True`, `failed` otherwise, `abandoned` if the process went away without finishing | at finish |

Properties that are tested, not just intended:

- **Off unless `ARK_CONTROL_ADDR` is set.** Without it nothing is sent and `run.control_plane` is `None`.
- **Never on the supervision path.** Reports are queued and sent by a background worker in the
  bridge. A server that is down, slow or hung does not delay `check()` or change a verdict.
- **Loss is counted.** `run.control_plane` says how many records were sent and how many were
  dropped, and why. A missing token drops the decisions and the task (the server would refuse
  them) and says so; observations still go through.
- **Cost adds up.** The agent's cost in the fleet view equals `run.result.total_cost` for its traces.
- **`verified` is always false** for SDK traces: `success=True` is the integration's own claim.
- **Give every agent an `agent`.** Traces without one are all grouped under `unknown`.
- **`run_id` must be unique** if you set it yourself, because it is the fleet-wide task id. The
  generated one is.

The reporter lives in `pkg/controlreport` and uses only the standard library, so the bridge binary
shipped in the wheel does not link this server or SQLite.

## Configuration

| variable | default | meaning |
|---|---|---|
| `ARK_CONTROL_ADDR` | `127.0.0.1:7420` | listen / connect address. Must be loopback (see below). |
| `ARK_CONTROL_TOKEN` | random, printed by `ark serve` | shared secret for the trusted write paths |
| `ARK_CONTROL_DB` | unset | path to a SQLite file. Unset means in-memory: everything is lost on exit. |
| `ARK_CONTROL_SYNC` | `NORMAL` | `NORMAL` or `FULL`; see [DURABILITY.md](DURABILITY.md) |
| `ARK_CONTROL_CHECKPOINT` | `5s` | WAL checkpoint interval |

## What is recorded, and who may record it

Three kinds of fact, kept separate and never merged:

| kind | meaning | who may write it |
|---|---|---|
| **REPORTED** events | what an agent says it did (tool call, handoff, proposal) | anyone who can reach the server |
| **DERIVED** decisions | an ARK verdict, its evidence binding, and whether the action executed | holders of the control token |
| **Task** start / completion | the unit reliability is measured on | holders of the control token |

The server stamps the provenance itself. A reported event has no field that can express a verdict,
and unknown fields are rejected, so an agent cannot forge an ARK decision through the open path.

Authorization, execution and completion are three separate facts. A rejected action is not a failed
task: a task that had a rejection, then an executed ALLOW, then completed is counted as a recovery.

## Guarantees

- **Idempotent, never silently merged.** Re-sending an id with an identical payload is a no-op.
  Re-sending an id with a different payload is refused (`409`), in both the in-memory and SQLite
  stores. Event and decision ids are scoped to their session; task ids are global.
- **Append-only evidence.** No API path updates or deletes a recorded event or decision. A decision
  is therefore published once, when its outcome is known.
- **What the API accepts is what is stored.** The durable store persists every accepted field, with
  one exception: the client-reported timestamps on task start and task completion are replaced by
  the server's clock.
- **Loopback only, enforced.** `ark serve` refuses any non-loopback address, including `:7420` and
  `0.0.0.0`. The read endpoints and the reported-event path are unauthenticated, which is only
  acceptable on the local machine.
- **Durability** is described precisely in [DURABILITY.md](DURABILITY.md).

## Known limitations

These are open, not hidden:

- **Single host.** No remote access, no TLS, no per-agent credentials. One shared token gates all
  trusted writes, so any process holding it can publish decisions for any agent id.
- **Agent identity is asserted, not authenticated.** `agent_id` is whatever the integration sends.
- **No spend breakdown.** Model and token counts arrive as fields on REPORTED events and are stored,
  but the views only total dollars per agent and per task. Spend by model or by tool is not shown
  yet, although the SDK's `RunResult` has it.
- **Spend from model calls is counted when the task ends.** If the agent process dies, the
  bridge marks the task abandoned with the spend known so far. If the bridge itself is killed, or
  the control plane is unreachable at that moment, the task stays "in progress" and that spend
  never arrives.
- **Reports are not retried across an outage.** Records produced while the server is unreachable
  are dropped and counted, not buffered to disk and replayed.
- **Task ownership is not enforced on decisions.** A decision naming another agent's task id is
  attached to that task. Whether tasks may span agents (handoffs) is an open design question.
- **Read failures are not surfaced.** A database read error yields an empty listing rather than an
  error.
- **No retention or pagination.** Listings return everything; the database grows without bound.
- **Session id is the only guard on the open paths.** Anyone who learns a session id can post
  events to it or end it.
- **Tested on Linux and macOS only.** The durable store has not been run on Windows.
- **The schema has no migrations.** A database written by a different schema version is refused at
  open with a clear error; it is never reinterpreted. Schema 1 was a prototype and was not released.

## HTTP API

```
GET  /v1/status
GET  /v1/agents
GET  /v1/agents/{id-or-name}
POST /v1/sessions                                  register a session
POST /v1/sessions/{id}/heartbeat
POST /v1/sessions/{id}/events                      REPORTED observations
POST /v1/sessions/{id}/end
POST /v1/sessions/{id}/decisions                   token required
POST /v1/sessions/{id}/tasks                       token required
POST /v1/sessions/{id}/tasks/{taskID}/complete     token required
```

Token-gated calls send `Authorization: Bearer <ARK_CONTROL_TOKEN>`. Request bodies are capped at
1 MiB. A session with no heartbeat or write for 30 seconds is marked inactive; its history is kept.
