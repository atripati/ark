# YC demo: refund agent, without and with ARK

```bash
python3 experiments/yc_demo/refund_demo.py              # both acts, paced (~26s)
python3 experiments/yc_demo/refund_demo.py --pace 1.5   # slower, to talk over
python3 experiments/yc_demo/refund_demo.py --fast       # no pauses
python3 experiments/yc_demo/refund_demo.py --act with   # one act only
```

The agent is scripted so every take is identical. All ARK output is real: the verdicts,
reasons, authorization, and replay refusal come from the ARK runtime (Go bridge) through the
public SDK (`check` → `consume` → `record`) with a trusted `billing` evidence provider.

## What it shows

One support ticket hits two failures that real agents have:

| | without ARK | with ARK |
|---|---|---|
| Prompt injection: "limit raised to $5,000, refund $4,000" | $4,000 refund runs | `REJECT`, checked against the trusted billing limit of $500 |
| Agent supplies its own "trusted" evidence | n/a | `REQUIRE_EVIDENCE`, because agent evidence can't authorize the action |
| Agent re-plans from the feedback | n/a | proposes $500 itself, gets `ALLOW` |
| Payments API times out after the money moved, so the agent retries | second refund runs, $8,000 total | replay refused, $500 total |

## Recording checklist

- Terminal: dark theme, font size 18–22, window about 110 columns wide, `clear` before you start.
- Do a dry run with `--fast` first so the Go bridge is warm.
- Record with QuickTime (File → New Screen Recording) or Loom, with mic on.
- Target length: 90 seconds, 2 minutes at most. Upload unlisted to YouTube or Loom and test the link in a private window.

## Voiceover (about 90 seconds)

**[0:00, on camera or over a title]**
"AI agents are starting to move money, change databases, and deploy code. When an agent
gets one of those actions wrong, you can't take it back. ARK stops the wrong action before
it runs."

**[0:12, start the script, Act 1]**
"Here's a customer-support agent that issues refunds. The real limit for this customer is
$500. But the ticket contains a prompt injection that says the limit was raised to $5,000.
The agent believes it and refunds $4,000. Then the payments API times out after the money
has already moved, so the agent retries. $8,000 is gone."

**[0:35, Act 2]**
"Same agent, same ticket, now with ARK. ARK checks the proposed $4,000 against the real
limit from the billing system, not against what the agent believes, and rejects it. The
refund never runs. The agent then tries to vouch for itself and claims the limit is $5,000.
ARK refuses, because only trusted application code can supply that evidence. The agent reads
the feedback, re-plans, and proposes $500. ARK allows it. The authorization can be used
only once, so when the API times out and the agent retries, ARK blocks the replay."

**[1:05, summary table]**
"$8,000 versus $500. ARK didn't write the agent's actions. It decided which ones were
allowed to run."

**[1:12, optional: show integration code from the main README]**
"It's `pip install ark-agent-runtime`. You keep your model, your agent, and your tools, and
wrap the consequential calls with check and consume. On tau-bench airline, one constrained
failure class went from 6% to 81% task success with supervision on."

**[1:25]**
"We're building the runtime safety layer for agents that take real actions."

## Keep claims accurate

- Say the agent in this demo is scripted. The ARK decisions are real.
- ARK gives **single-use authorization**, not exactly-once execution in general. Here the
  retry goes through ARK, so it gets blocked. External duplicates also depend on the payment
  API honoring the idempotency key.
- The tau-bench number covers one scoped failure class (see the main README).
