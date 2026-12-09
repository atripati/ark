# ARK live control plane (experimental)

The control plane is the fleet view: one local server that agent integrations report into, and a
set of commands that answer, per agent, what it is doing, what ARK allowed or rejected and why,
whether it recovered after a rejection, whether it finished its task, and what it cost.

**Status: experimental and unreleased.** It is not part of the `ark-agent-runtime` wheel, and the
Python SDK does not report into it yet. Today the only publisher is `ark demo-session` and code
that uses the Go `Client` in this package directly. The wire format and the database schema may
change without a migration path until this notice is removed.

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
- **No model or token data.** Cost is the dollar figure attached to a decision or a task
  completion. Spend by model or by tool is not available here yet, although the SDK's `RunResult`
  has it.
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
